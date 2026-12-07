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
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func init() {
	testModes["--test-limits-probe"] = limitsProbe
	testModes["--test-child-sleep"] = modeSleep
	testModes["--test-child-fork-sleep"] = func(args []string) int {
		if err := forkSleeper(args[0]); err != nil {
			return 1
		}
		time.Sleep(time.Minute)
		return 0
	}
	testModes["--test-child-fork-exit"] = func(args []string) int {
		if err := forkSleeper(args[0]); err != nil {
			return 1
		}
		return 0
	}
	testModes["--test-child-sigkill"] = func([]string) int {
		if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
			return 1
		}
		time.Sleep(time.Minute)
		return 0
	}
	testModes["--test-child-exit3"] = func([]string) int {
		fmt.Fprintln(os.Stderr, "configuration check: read: stderr-text")
		return exitChildFailed
	}
	testModes["--test-child-no-verdict"] = func([]string) int {
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			return 1
		}
		return 0
	}
	testModes["--test-child-flood"] = func([]string) int {
		flood := make([]byte, 1<<20)
		if _, err := os.NewFile(verdictFD, "verdict").Write(flood); err != nil {
			return 1
		}
		if _, err := os.Stderr.Write(flood); err != nil {
			return 1
		}
		return 0
	}
	testModes["--test-child-env"] = func([]string) int {
		fmt.Fprint(os.Stderr, strings.Join(os.Environ(), "\n"))
		return 0
	}
	testModes["--test-child-close-stdin"] = func([]string) int {
		if err := os.Stdin.Close(); err != nil {
			return 1
		}
		time.Sleep(200 * time.Millisecond)
		return 0
	}
	testModes["--test-parent"] = func(args []string) int {
		exe, err := os.Executable()
		if err != nil {
			return 1
		}
		r := newRunner(exe, []string{"--test-child-sleep", filepath.Join(args[0], "pid")}, defaultBudgetMiB)
		r.deadline = time.Minute
		r.run(nil)
		return 0
	}
}

func modeSleep(args []string) int {
	root, err := os.OpenRoot(filepath.Dir(args[0]))
	if err != nil {
		return 1
	}
	name := filepath.Base(args[0])
	if err = root.WriteFile(name+".tmp", []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return 1
	}
	if err = root.Rename(name+".tmp", name); err != nil {
		return 1
	}
	time.Sleep(time.Minute)
	return 0
}

// forkSleeper starts a sleeping child that shares this process's stderr and verdict pipe.
func forkSleeper(pidfile string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "--test-child-sleep", pidfile) //nolint:gosec // the test's own binary
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{os.NewFile(verdictFD, "verdict")}
	return cmd.Start()
}

func limitsProbe([]string) int {
	if _, err := applyLimits(defaultBudgetMiB); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitChildFailed
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	for name, res := range map[string]int{
		"RLIMIT_AS": syscall.RLIMIT_AS, "RLIMIT_CPU": syscall.RLIMIT_CPU, "RLIMIT_CORE": syscall.RLIMIT_CORE,
		"RLIMIT_FSIZE": syscall.RLIMIT_FSIZE, "RLIMIT_NOFILE": syscall.RLIMIT_NOFILE,
	} {
		var l syscall.Rlimit
		if err := syscall.Getrlimit(res, &l); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return exitChildFailed
		}
		fmt.Printf("%s %d %d\n", name, l.Cur, l.Max)
	}
	fmt.Printf("MEMLIMIT %d\n", debug.SetMemoryLimit(-1))
	fmt.Printf("MEMTOTAL %d\n", m.Sys-m.HeapReleased)
	return 0
}
