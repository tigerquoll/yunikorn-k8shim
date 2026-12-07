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
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"gotest.tools/v3/assert"

	"github.com/apache/yunikorn-k8shim/pkg/configcheck/internal/wirepb"
)

func testRunner(t *testing.T, deadline time.Duration, args ...string) *runner {
	t.Helper()
	exe, err := os.Executable()
	assert.NilError(t, err)
	r := newRunner(exe, args, defaultBudgetMiB)
	r.deadline = deadline
	return r
}

func pidfileOf(t *testing.T) string {
	t.Helper()
	pf := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() {
		if b, err := os.ReadFile(pf); err == nil {
			if pid, err := strconv.Atoi(string(b)); err == nil {
				if err = syscall.Kill(pid, syscall.SIGKILL); err != nil {
					t.Logf("kill %d: %v", pid, err)
				}
			}
		}
	})
	return pf
}

func waitPid(t *testing.T, pidfile string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidfile); err == nil {
			pid, err := strconv.Atoi(string(b))
			assert.NilError(t, err)
			return pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no pidfile %s", pidfile)
	return 0
}

// gone reports a process that is absent or a zombie; the test binary can be process 1 in a container.
func gone(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	s := string(b)
	i := strings.LastIndex(s, ") ")
	return i >= 0 && len(s) > i+2 && s[i+2] == 'Z'
}

func assertGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if gone(pid) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("process %d still running", pid)
}

func timedCheck(t *testing.T, r *runner, body []byte) (checkResult, time.Duration) {
	t.Helper()
	start := time.Now()
	res, err := r.check(&wirepb.Request{Mode: wirepb.Mode_MODE_CONFIG, Body: body})
	assert.NilError(t, err)
	return res, time.Since(start)
}

func keyMapping(n int) []byte {
	props := strings.TrimSuffix(strings.Repeat("a: 1,", n), ",")
	return []byte("partitions: [{name: default, queues: [{name: root, properties: {" + props + "}}]}]\n")
}

// A test binary built with -cover prints this line to stderr on exit when GOCOVERDIR is unset.
func withoutCoverWarning(b []byte) []byte {
	return bytes.TrimSuffix(b, []byte("warning: GOCOVERDIR not set, no coverage data emitted\n"))
}

func flatQueues(n int) []byte {
	var b strings.Builder
	b.WriteString("partitions: [{name: default, queues: [{name: root, queues: [")
	for i := range n {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, "{name: q%d}", i)
	}
	b.WriteString("]}]}]\n")
	return []byte(b.String())
}

func withoutPeak(t *testing.T, res checkResult) checkResult {
	t.Helper()
	assert.Assert(t, res.childPeakKiB > 0)
	res.childPeakKiB = 0
	return res
}

func TestRunnerRealChild(t *testing.T) {
	t.Run("accepted", func(t *testing.T) {
		res, _ := timedCheck(t, testRunner(t, checkDeadline, childArg), flatQueues(10))
		assert.Equal(t, withoutPeak(t, res), checkResult{outcome: outcomeAccepted})
	})
	t.Run("rejected", func(t *testing.T) {
		res, _ := timedCheck(t, testRunner(t, checkDeadline, childArg), []byte("{{{{ not yaml"))
		assert.Equal(t, res.outcome, outcomeRejected)
		assert.Assert(t, res.message != "")
	})
	t.Run("memory", func(t *testing.T) {
		skipUnderRace(t)
		r := testRunner(t, checkDeadline, childArg)
		r.budget = 32
		res, _ := timedCheck(t, r, flatQueues(80000))
		assert.Equal(t, withoutPeak(t, res), checkResult{outcome: outcomeMemory, message: msgMemory})
	})
}

func TestRunnerFailures(t *testing.T) {
	t.Run("time limit", func(t *testing.T) {
		pf := pidfileOf(t)
		res, took := timedCheck(t, testRunner(t, 500*time.Millisecond, "--test-child-sleep", pf), nil)
		assert.Equal(t, withoutPeak(t, res), checkResult{outcome: outcomeTimeLimit, message: msgTimeLimit})
		assert.Assert(t, took < 2500*time.Millisecond, "took %s", took)
	})
	t.Run("killed from outside", func(t *testing.T) {
		res, _ := timedCheck(t, testRunner(t, checkDeadline, "--test-child-sigkill"), nil)
		assert.Equal(t, withoutPeak(t, res), checkResult{outcome: outcomeKilled, message: msgKilled})
	})
	t.Run("stderr stays out of the result", func(t *testing.T) {
		res, _ := timedCheck(t, testRunner(t, checkDeadline, "--test-child-exit3"), nil)
		assert.Equal(t, withoutPeak(t, res), checkResult{outcome: outcomeFailed, message: msgFailed})
	})
	t.Run("no verdict", func(t *testing.T) {
		res, took := timedCheck(t, testRunner(t, checkDeadline, "--test-child-no-verdict"), nil)
		assert.Equal(t, res.outcome, outcomeFailed)
		assert.Assert(t, took < 2500*time.Millisecond, "took %s", took)
	})
	t.Run("missing binary", func(t *testing.T) {
		r := testRunner(t, checkDeadline)
		r.path = filepath.Join(t.TempDir(), "absent")
		res, took := timedCheck(t, r, nil)
		assert.Equal(t, res.outcome, outcomeFailed)
		assert.Assert(t, took < time.Second, "took %s", took)
	})
}

func TestRunnerOutput(t *testing.T) {
	t.Run("flood", func(t *testing.T) {
		start := time.Now()
		rep := testRunner(t, checkDeadline, "--test-child-flood").run(nil)
		assert.Assert(t, time.Since(start) < 2500*time.Millisecond, "took %s", time.Since(start))
		assert.Equal(t, len(rep.stderr.buf), maxOutputBytes)
		assert.Assert(t, rep.stderr.dropped > 0)
		assert.Equal(t, len(rep.verdict.buf), maxOutputBytes)
		assert.Assert(t, rep.verdict.dropped > 0)
		assert.Equal(t, judge(rep, [sha256.Size]byte{}).outcome, outcomeFailed)
	})
	t.Run("environment", func(t *testing.T) {
		rep := testRunner(t, checkDeadline, "--test-child-env").run(nil)
		assert.NilError(t, rep.err)
		lines := strings.Split(string(withoutCoverWarning(rep.stderr.buf)), "\n")
		sort.Strings(lines)
		assert.DeepEqual(t, lines, []string{"GOMAXPROCS=1", "YUNIKORN_CONFIG_CHECK_BUDGET_MIB=144"})
	})
	t.Run("stdin closed early", func(t *testing.T) {
		rep := testRunner(t, checkDeadline, "--test-child-close-stdin").run(make([]byte, 1<<20))
		assert.Assert(t, rep.err != nil)
	})
}

func TestRunnerProcessGroup(t *testing.T) {
	t.Run("deadline kills the group", func(t *testing.T) {
		pf := pidfileOf(t)
		res, took := timedCheck(t, testRunner(t, time.Second, "--test-child-fork-sleep", pf), nil)
		assert.Equal(t, res.outcome, outcomeTimeLimit)
		assert.Assert(t, took < 3*time.Second, "took %s", took)
		assertGone(t, waitPid(t, pf))
	})
	t.Run("pipes held after exit", func(t *testing.T) {
		pf := pidfileOf(t)
		res, took := timedCheck(t, testRunner(t, checkDeadline, "--test-child-fork-exit", pf), nil)
		assert.Equal(t, res.outcome, outcomeFailed)
		assert.Assert(t, took < 5*time.Second, "took %s", took)
	})
}

func TestRunnerParentDeath(t *testing.T) {
	exe, err := os.Executable()
	assert.NilError(t, err)
	pf := pidfileOf(t)
	parent := exec.Command(exe, "--test-parent", filepath.Dir(pf)) //nolint:gosec // the test's own binary
	assert.NilError(t, parent.Start())
	pid := waitPid(t, pf)
	assert.NilError(t, parent.Process.Kill())
	assert.ErrorContains(t, parent.Wait(), "killed")
	assertGone(t, pid)
}

func TestCheckSlot(t *testing.T) {
	r := testRunner(t, checkDeadline, "--test-child-no-verdict")
	req := &wirepb.Request{Mode: wirepb.Mode_MODE_CONFIG}
	checkSlot <- struct{}{}
	t.Run("busy", func(t *testing.T) {
		start := time.Now()
		_, err := r.check(req)
		took := time.Since(start)
		assert.Equal(t, err, errBusy)
		assert.Assert(t, took >= 1900*time.Millisecond && took <= 3*time.Second, "took %s", took)
	})
	go func() {
		time.Sleep(500 * time.Millisecond)
		<-checkSlot
	}()
	t.Run("released while waiting", func(t *testing.T) {
		_, err := r.check(req)
		assert.NilError(t, err)
	})
	t.Run("again", func(t *testing.T) {
		_, err := r.check(req)
		assert.NilError(t, err)
	})
}
