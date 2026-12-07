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
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

var newlineIndent = regexp.MustCompile(`\n[ \t]*`)

func checkOne(t *testing.T, r *runner, name string, body []byte) checkResult {
	t.Helper()
	res, took := timedCheck(t, r, body)
	what := "accepted"
	switch res.outcome {
	case outcomeAccepted:
	case outcomeRejected:
		what = "rejected: " + newlineIndent.ReplaceAllString(strings.TrimSpace(res.message), "; ")
	default:
		what = res.message
	}
	t.Logf("%s: %.1f KiB, %s, %s, child peak %d MiB (budget %d MiB)",
		name, float64(len(body))/1024, what, took.Round(time.Millisecond), res.childPeakKiB/1024, defaultBudgetMiB)
	return res
}

func selfPeakKiB(t *testing.T) int64 {
	t.Helper()
	var ru syscall.Rusage
	assert.NilError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &ru))
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	t.Logf("test process: peak %d MiB, heap in use %d MiB", ru.Maxrss/1024, m.HeapInuse/mib)
	return int64(ru.Maxrss)
}

func TestCheckFile(t *testing.T) {
	skipUnderRace(t)
	if checkFile == "" {
		t.Skip("give a file or directory: go test ./pkg/configcheck -run TestCheckFile -args -file=<path>")
	}
	checkPath(t, testRunner(t, checkDeadline, childArg), checkFile)
	selfPeakKiB(t)
}

func TestCheckGenerated(t *testing.T) {
	skipUnderRace(t)
	r := testRunner(t, checkDeadline, childArg)
	bad := checkOne(t, r, "generated: 10,000-key mapping", keyMapping(10000))
	assert.Equal(t, bad.outcome, outcomeMemory)
	assert.Assert(t, bad.childPeakKiB >= 64*1024 && bad.childPeakKiB <= 2*defaultBudgetMiB*1024,
		"child peak %d KiB", bad.childPeakKiB)
	good := checkOne(t, r, "generated: 10 flat queues", flatQueues(10))
	assert.Equal(t, good.outcome, outcomeAccepted)
	assert.Assert(t, good.childPeakKiB < bad.childPeakKiB/2, "peaks %d and %d KiB", good.childPeakKiB, bad.childPeakKiB)
	assert.Assert(t, selfPeakKiB(t) < defaultBudgetMiB*1024)
}

func checkPath(t *testing.T, r *runner, path string) {
	t.Helper()
	files := []string{path}
	info, err := os.Stat(path)
	assert.NilError(t, err)
	if info.IsDir() {
		files = nil
		entries, err := os.ReadDir(path)
		assert.NilError(t, err)
		for _, e := range entries {
			if ext := filepath.Ext(e.Name()); e.Type().IsRegular() && (ext == ".yaml" || ext == ".yml") {
				files = append(files, filepath.Join(path, e.Name()))
			}
		}
		assert.Assert(t, len(files) > 0, "no .yaml or .yml files in %s", path)
	}
	for _, f := range files {
		body, err := os.ReadFile(f) //nolint:gosec // the path is given by the person running the test
		if err != nil {
			t.Errorf("cannot read %s: %v", f, err)
			continue
		}
		if res := checkOne(t, r, f, body); res.outcome == outcomeFailed {
			t.Errorf("%s: %s", f, res.message)
		}
	}
}
