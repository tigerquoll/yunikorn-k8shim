//go:build linux

/*
 Licensed to the Apache Software Foundation (ASF) under one
 or more contributor license agreements.  See the NOTICE file
 distributed with this work for additional information
 regarding copyright ownership.  The ASF licenses this file
 to you under the Apache License, Version 2.0 (the
 "License"); you may not use this file except in compliance
 with the License.  You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
*/

package configcheck

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/apache/yunikorn-k8shim/pkg/configcheck/internal/wirepb"
	"github.com/apache/yunikorn-k8shim/pkg/log"
)

const (
	slotWait  = 2 * time.Second
	waitDelay = time.Second
)

var (
	// checkSlot lets one child run per process.
	checkSlot = make(chan struct{}, 1)
	errBusy   = errors.New("configuration check is busy")
	errCutOff = errors.New("verdict read cut off")
)

// check runs the child on req. The error is only errBusy; every way the child can end is in the result.
func (r *runner) check(req *wirepb.Request) (checkResult, error) {
	timer := time.NewTimer(slotWait)
	defer timer.Stop()
	select {
	case checkSlot <- struct{}{}:
	case <-timer.C:
		return checkResult{}, errBusy
	}
	defer func() { <-checkSlot }()

	in, err := proto.Marshal(req)
	if err != nil {
		log.Log(log.ShimConfig).Warn("configuration check request encoding failed", zap.Error(err))
		return failure(runReport{}, outcomeFailed, msgFailed), nil
	}
	rep := r.run(in)
	res := judge(rep, sha256.Sum256(in))
	if res.outcome == outcomeFailed {
		log.Log(log.ShimConfig).Warn("configuration check child failed",
			zap.Int("exitCode", rep.exitCode), zap.Bool("signaled", rep.signaled),
			zap.Error(rep.err), zap.ByteString("stderr", rep.stderr.buf))
	}
	if res.fallbackCap {
		log.Log(log.ShimConfig).Warn("configuration check child used the fallback", zap.Int("budgetMiB", r.budget))
	}
	return res, nil
}

// run starts the child, sends it in and collects its verdict and stderr. It returns within
// deadline + 2*waitDelay + 1s, and only after every goroutine it started has ended.
func (r *runner) run(in []byte) runReport {
	rep := runReport{exitCode: -1}
	verdictR, verdictW, err := os.Pipe()
	if err != nil {
		rep.err = err
		return rep
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.deadline)
	defer cancel()
	var killSent atomic.Bool
	cmd := exec.CommandContext(ctx, r.path, r.args...) //nolint:gosec // the path is the caller's own binary
	cmd.Env = []string{"GOMAXPROCS=1", budgetEnv + "=" + strconv.Itoa(r.budget)}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.ExtraFiles = []*os.File{verdictW}
	cmd.Stderr = &rep.stderr
	cmd.WaitDelay = waitDelay
	cmd.Cancel = func() error {
		kerr := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(kerr, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		if kerr == nil {
			killSent.Store(true)
		}
		return kerr
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		rep.err = cmp.Or(err, verdictW.Close(), verdictR.Close())
		return rep
	}

	// Pdeathsig fires when the thread that started the child ends.
	runtime.LockOSThread()
	startErr := cmd.Start()
	closeErr := verdictW.Close()
	if startErr != nil {
		runtime.UnlockOSThread()
		rep.err = cmp.Or(startErr, closeErr, verdictR.Close())
		return rep
	}

	var wg sync.WaitGroup
	var writeErr, readErr error
	wg.Go(func() {
		_, werr := stdin.Write(in)
		writeErr = cmp.Or(werr, stdin.Close())
	})
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, readErr = io.Copy(&rep.verdict, verdictR)
	}()

	waitErr := cmd.Wait()
	runtime.UnlockOSThread()
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		waitErr = nil
	}
	var cutErr error
	select {
	case <-readDone:
	case <-time.After(waitDelay):
		cutErr = errCutOff
	}
	closeErr = cmp.Or(closeErr, verdictR.Close())
	<-readDone
	wg.Wait()

	if ps := cmd.ProcessState; ps != nil {
		rep.exitCode = ps.ExitCode()
		if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			rep.signaled = true
			rep.killedByParent = killSent.Load() && ws.Signal() == syscall.SIGKILL
		}
		if ru, ok := ps.SysUsage().(*syscall.Rusage); ok {
			rep.childPeakKiB = int64(ru.Maxrss)
		}
	}
	rep.err = cmp.Or(writeErr, closeErr, waitErr, cutErr, readErr)
	return rep
}
