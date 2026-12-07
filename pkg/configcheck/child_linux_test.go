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
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"

	"github.com/apache/yunikorn-core/pkg/common/configs"
	"github.com/apache/yunikorn-k8shim/pkg/configcheck/internal/wirepb"
)

type childResult struct {
	verdict, stdout, stderr []byte
	exit                    int
}

type readResult struct {
	b   []byte
	err error
}

type testChild struct {
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	stdout       bytes.Buffer
	stderr       bytes.Buffer
	verdictR     *os.File
	verdictBytes chan readResult
}

// startChild uses a pipe for every stream: under RLIMIT_FSIZE 0 a write to a regular file fails.
func startChild(t *testing.T, arg string, extraEnv ...string) *testChild {
	t.Helper()
	c := &testChild{verdictBytes: make(chan readResult, 1)}
	exe, err := os.Executable()
	assert.NilError(t, err)
	c.cmd = exec.Command(exe, arg) //nolint:gosec
	c.cmd.Env = append([]string{"GOMAXPROCS=1"}, extraEnv...)
	c.cmd.Stdout, c.cmd.Stderr = &c.stdout, &c.stderr
	c.stdin, err = c.cmd.StdinPipe()
	assert.NilError(t, err)
	r, w, err := os.Pipe()
	assert.NilError(t, err)
	c.verdictR = r
	c.cmd.ExtraFiles = []*os.File{w}
	assert.NilError(t, c.cmd.Start())
	assert.NilError(t, w.Close())
	go func() {
		b, err := io.ReadAll(r)
		c.verdictBytes <- readResult{b, err}
	}()
	return c
}

func (c *testChild) finish(t *testing.T) childResult {
	t.Helper()
	res := childResult{}
	err := c.cmd.Wait()
	var ee *exec.ExitError
	if err != nil {
		assert.Assert(t, errors.As(err, &ee), "wait: %v", err)
		res.exit = ee.ExitCode()
	}
	rr := <-c.verdictBytes
	assert.NilError(t, rr.err)
	res.verdict = rr.b
	assert.NilError(t, c.verdictR.Close())
	res.stdout, res.stderr = c.stdout.Bytes(), c.stderr.Bytes()
	return res
}

func spawn(t *testing.T, arg string, stdin []byte, extraEnv ...string) childResult {
	t.Helper()
	c := startChild(t, arg, extraEnv...)
	// A child killed by its cap closes the pipe early, so the write may fail.
	if _, err := c.stdin.Write(stdin); err != nil {
		t.Logf("stdin write: %v", err)
	}
	assert.NilError(t, c.stdin.Close())
	return c.finish(t)
}

func budgetOf(mibs int) string { return budgetEnv + "=" + strconv.Itoa(mibs) }

func requestOf(t *testing.T, body []byte) []byte {
	t.Helper()
	return mustMarshalRequest(t, &wirepb.Request{Mode: wirepb.Mode_MODE_CONFIG, Body: body})
}

func TestChildAccepts(t *testing.T) {
	sum := strings.Repeat("ab12", 16)
	req := requestOf(t, []byte("partitions:\n  - name: default\n    queues:\n      - name: root\nchecksum: "+sum+"\n"))
	res := spawn(t, childArg, req, budgetOf(defaultBudgetMiB))
	assert.Equal(t, res.exit, 0, "stderr: %s", res.stderr)
	v, err := unmarshalVerdict(res.verdict)
	assert.NilError(t, err)
	assert.Equal(t, v.GetStatus(), wirepb.Status_STATUS_ACCEPTED, v.GetMessage())
	assert.Equal(t, string(v.GetSubmittedChecksum()), sum)
	wantHash := sha256.Sum256(req)
	assert.Assert(t, bytes.Equal(v.GetRequestSha256(), wantHash[:]))
	assert.Equal(t, v.GetFallbackCap(), false)
	assert.Equal(t, len(res.stdout), 0)
	assert.Equal(t, len(withoutCoverWarning(res.stderr)), 0)
}

func TestChildRejects(t *testing.T) {
	body := []byte("partitions:\n  - name: default\n    unknownfield: 1\n")
	_, perr := configs.ParseAndValidateConfig(body)
	assert.Assert(t, perr != nil)
	res := spawn(t, childArg, requestOf(t, body), budgetOf(defaultBudgetMiB))
	assert.Equal(t, res.exit, 0, "stderr: %s", res.stderr)
	v, err := unmarshalVerdict(res.verdict)
	assert.NilError(t, err)
	assert.Equal(t, v.GetStatus(), wirepb.Status_STATUS_REJECTED)
	assert.Equal(t, v.GetMessage(), perr.Error())
	assert.Equal(t, len(res.stdout), 0)
	assert.Equal(t, len(withoutCoverWarning(res.stderr)), 0)
}

func TestChildMemoryCap(t *testing.T) {
	skipUnderRace(t)
	req := requestOf(t, flatQueues(80000))
	t.Run("budget 32", func(t *testing.T) {
		res := spawn(t, childArg, req, budgetOf(32))
		assert.Equal(t, res.exit, 2, "stderr: %.300s", res.stderr)
		assert.Equal(t, len(res.verdict), 0)
		assert.Assert(t, outOfMemory(res.stderr), "stderr: %.300s", res.stderr)
	})
	t.Run("budget 256", func(t *testing.T) {
		res := spawn(t, childArg, req, budgetOf(256))
		assert.Equal(t, res.exit, 0, "stderr: %.300s", res.stderr)
		v, err := unmarshalVerdict(res.verdict)
		assert.NilError(t, err)
		assert.Equal(t, v.GetStatus(), wirepb.Status_STATUS_ACCEPTED, v.GetMessage())
	})
}

func TestChildLimits(t *testing.T) {
	res := spawn(t, "--test-limits-probe", nil)
	assert.Equal(t, res.exit, 0, "stderr: %s", res.stderr)
	got := map[string][2]uint64{}
	var memLimit, memTotal int64
	for _, line := range strings.Split(strings.TrimSpace(string(res.stdout)), "\n") {
		f := strings.Fields(line)
		if f[0] == "MEMLIMIT" || f[0] == "MEMTOTAL" {
			n, err := strconv.ParseInt(f[1], 10, 64)
			assert.NilError(t, err)
			if f[0] == "MEMLIMIT" {
				memLimit = n
			} else {
				memTotal = n
			}
			continue
		}
		soft, err := strconv.ParseUint(f[1], 10, 64)
		assert.NilError(t, err)
		hard, err := strconv.ParseUint(f[2], 10, 64)
		assert.NilError(t, err)
		got[f[0]] = [2]uint64{soft, hard}
	}
	as := got["RLIMIT_AS"]
	assert.Equal(t, as[0], as[1])
	assert.Assert(t, as[0] != ^uint64(0))
	assert.Equal(t, got["RLIMIT_CPU"], [2]uint64{10, 10})
	for _, name := range []string{"RLIMIT_CORE", "RLIMIT_FSIZE", "RLIMIT_NOFILE"} {
		assert.Equal(t, got[name], [2]uint64{0, 0}, name)
	}
	headroom := memLimit - memTotal
	assert.Assert(t, headroom >= 70*mib && headroom <= 76*mib, "MEMLIMIT %d MEMTOTAL %d", memLimit, memTotal)
}

func TestChildLimitsBeforeRead(t *testing.T) {
	c := startChild(t, childArg, budgetOf(defaultBudgetMiB))
	limits := fmt.Sprintf("/proc/%d/limits", c.cmd.Process.Pid)
	deadline := time.Now().Add(3 * time.Second)
	for !noFilesLimited(limits) {
		if time.Now().After(deadline) {
			if err := c.cmd.Process.Kill(); err != nil {
				t.Log(err)
			}
			t.Fatal("child did not apply RLIMIT_NOFILE before reading stdin")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, err := c.stdin.Write(requestOf(t, []byte("partitions:\n  - name: default\n    queues:\n      - name: root\n")))
	assert.NilError(t, err)
	assert.NilError(t, c.stdin.Close())
	res := c.finish(t)
	assert.Equal(t, res.exit, 0, "stderr: %s", res.stderr)
	v, err := unmarshalVerdict(res.verdict)
	assert.NilError(t, err)
	assert.Equal(t, v.GetStatus(), wirepb.Status_STATUS_ACCEPTED, v.GetMessage())
}

func noFilesLimited(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) >= 5 && strings.HasPrefix(line, "Max open files") {
			return f[3] == "0" && f[4] == "0"
		}
	}
	return false
}

func TestChildFailures(t *testing.T) {
	tests := []struct {
		name  string
		step  string
		stdin []byte
		env   []string
	}{
		{"no budget", "budget", nil, nil},
		{"budget 31", "budget", nil, []string{budgetEnv + "=31"}},
		{"bad request", "decode", []byte{0xff}, []string{budgetOf(defaultBudgetMiB)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := spawn(t, childArg, tt.stdin, tt.env...)
			assert.Equal(t, res.exit, exitChildFailed)
			assert.Equal(t, len(res.verdict), 0)
			line := strings.TrimSuffix(string(withoutCoverWarning(res.stderr)), "\n")
			assert.Assert(t, !strings.Contains(line, "\n"), "stderr: %q", res.stderr)
			assert.Assert(t, strings.HasPrefix(line, "configuration check: "+tt.step+":"), "stderr: %q", res.stderr)
		})
	}
}
