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
	"bufio"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"

	"go.uber.org/zap"

	"github.com/apache/yunikorn-core/pkg/common/configs"
	corelog "github.com/apache/yunikorn-core/pkg/log"
	"github.com/apache/yunikorn-k8shim/pkg/configcheck/internal/wirepb"
)

// filler is never written, so it uses address space but no resident memory; it stays reachable so the heap
// cannot reuse its space under the cap.
var filler [][]byte

func runChild() int {
	// core logs a failed parse; keep it off stderr, which the caller reads
	corelog.InitializeLogger(zap.NewNop(), &zap.Config{Level: zap.NewAtomicLevelAt(zap.InfoLevel)})
	budget, err := parseBudgetMiB(os.Getenv(budgetEnv))
	if err != nil {
		return childFailed("budget", err)
	}
	// The limits come first so that the read buffer and the parse count against the cap.
	fallbackCap, err := applyLimits(budget)
	if err != nil {
		return childFailed("limits", err)
	}
	in, err := io.ReadAll(os.Stdin)
	if err != nil {
		return childFailed("read", err)
	}
	sum := sha256.Sum256(in)
	req, err := unmarshalRequest(in)
	if err != nil {
		return childFailed("decode", err)
	}
	v := &wirepb.Verdict{RequestSha256: sum[:], FallbackCap: fallbackCap}
	parsed, perr := configs.ParseAndValidateConfig(req.GetBody())
	if perr != nil {
		v.Status, v.Message = wirepb.Status_STATUS_REJECTED, perr.Error()
	} else {
		v.Status, v.SubmittedChecksum = wirepb.Status_STATUS_ACCEPTED, []byte(parsed.Checksum)
	}
	b, err := marshalVerdict(v)
	if err != nil {
		return childFailed("encode", err)
	}
	out := os.NewFile(verdictFD, "verdict")
	_, err = out.Write(b)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return childFailed("write", err)
	}
	return 0
}

func childFailed(step string, err error) int {
	fmt.Fprintf(os.Stderr, "configuration check: %s: %v\n", step, err)
	return exitChildFailed
}

func applyLimits(budget int) (bool, error) {
	filler = make([][]byte, 0, maxFillers)
	runtime.GC()
	plan, err := planCap(budget, func() { filler = append(filler, make([]byte, mib)) }, vmSizeKiB, goMemBytes)
	if err != nil {
		return false, err
	}
	// RLIMIT_NOFILE comes last: reading /proc needs a file descriptor.
	limits := []struct {
		resource int
		value    uint64
	}{
		{syscall.RLIMIT_AS, plan.asLimit},
		{syscall.RLIMIT_CPU, 10},
		{syscall.RLIMIT_CORE, 0},
		{syscall.RLIMIT_FSIZE, 0},
		{syscall.RLIMIT_NOFILE, 0},
	}
	debug.SetMemoryLimit(plan.memLimit)
	for _, l := range limits {
		if err = syscall.Setrlimit(l.resource, &syscall.Rlimit{Cur: l.value, Max: l.value}); err != nil {
			return false, err
		}
	}
	return plan.fallback, nil
}

// goMemBytes is what debug.SetMemoryLimit counts: Sys less the memory returned to the OS.
func goMemBytes() int64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(min(m.Sys-m.HeapReleased, math.MaxInt64))
}

func vmSizeKiB() (uint64, error) {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), "VmSize:"); ok {
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				break
			}
			return strconv.ParseUint(fields[0], 10, 64)
		}
	}
	if err = sc.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New("VmSize not found in /proc/self/status")
}
