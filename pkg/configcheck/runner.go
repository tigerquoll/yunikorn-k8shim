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
	"strings"
	"time"

	"github.com/apache/yunikorn-k8shim/pkg/configcheck/internal/wirepb"
)

type outcome int

const (
	outcomeAccepted outcome = iota
	outcomeRejected
	outcomeMemory
	outcomeTimeLimit
	outcomeKilled
	outcomeFailed
)

const (
	msgMemory    = "configuration check exceeded its memory budget"
	msgTimeLimit = "configuration check exceeded its time limit"
	msgKilled    = "configuration check was killed from outside"
	msgFailed    = "configuration check failed"
)

const (
	maxOutputBytes   = 8 << 10
	checkDeadline    = 5 * time.Second
	defaultBudgetMiB = 144
)

// checkResult never carries the child's stderr or the input.
type checkResult struct {
	outcome           outcome
	message           string
	submittedChecksum string
	fallbackCap       bool
	// At least the caller's own peak at spawn: Go starts the child with vfork,
	// which shares the caller's memory until exec.
	childPeakKiB int64
}

// headBuffer keeps the first maxOutputBytes bytes and counts the rest, so a copy into it never stops early.
type headBuffer struct {
	buf     []byte
	dropped int64
}

func (h *headBuffer) Write(p []byte) (int, error) {
	n := min(len(p), max(maxOutputBytes-len(h.buf), 0))
	h.buf = append(h.buf, p[:n]...)
	h.dropped += int64(len(p) - n)
	return len(p), nil
}

type runReport struct {
	verdict        headBuffer
	stderr         headBuffer
	exitCode       int
	signaled       bool
	killedByParent bool
	childPeakKiB   int64
	err            error
}

type runner struct {
	path     string
	args     []string
	budget   int
	deadline time.Duration
}

func newRunner(path string, args []string, budget int) *runner {
	return &runner{path: path, args: args, budget: budget, deadline: checkDeadline}
}

func failure(rep runReport, o outcome, msg string) checkResult {
	return checkResult{outcome: o, message: msg, childPeakKiB: rep.childPeakKiB}
}

// judge turns what the child did into one result. The first rule that matches wins.
func judge(rep runReport, sent [sha256.Size]byte) checkResult {
	switch {
	case rep.killedByParent:
		return failure(rep, outcomeTimeLimit, msgTimeLimit)
	case rep.signaled:
		return failure(rep, outcomeKilled, msgKilled)
	case rep.exitCode != 0 && rep.exitCode != -1 && outOfMemory(rep.stderr.buf):
		return failure(rep, outcomeMemory, msgMemory)
	}
	if rep.exitCode == 0 && rep.err == nil && rep.verdict.dropped == 0 {
		v, err := unmarshalVerdict(rep.verdict.buf)
		if err == nil && bytes.Equal(v.GetRequestSha256(), sent[:]) {
			res := checkResult{outcome: outcomeAccepted, submittedChecksum: string(v.GetSubmittedChecksum()), fallbackCap: v.GetFallbackCap(), childPeakKiB: rep.childPeakKiB}
			if v.GetStatus() == wirepb.Status_STATUS_REJECTED {
				res.outcome, res.message = outcomeRejected, v.GetMessage()
			}
			return res
		}
	}
	return failure(rep, outcomeFailed, msgFailed)
}

func outOfMemory(stderr []byte) bool {
	for _, line := range strings.Split(string(stderr), "\n") {
		if !strings.HasPrefix(line, "runtime:") && !strings.HasPrefix(line, "fatal error:") {
			continue
		}
		for _, s := range []string{"out of memory", "cannot allocate memory", "failed to create new OS thread"} {
			if strings.Contains(line, s) {
				return true
			}
		}
	}
	return false
}
