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
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"

	"github.com/apache/yunikorn-k8shim/pkg/configcheck/internal/wirepb"
)

func TestJudge(t *testing.T) {
	sent := sha256.Sum256([]byte("sent"))
	other := sha256.Sum256([]byte("other"))
	sum := strings.Repeat("ab12", 16)
	accepted := mustMarshalVerdict(t, &wirepb.Verdict{Status: wirepb.Status_STATUS_ACCEPTED, RequestSha256: sent[:]})
	withSum := mustMarshalVerdict(t, &wirepb.Verdict{Status: wirepb.Status_STATUS_ACCEPTED, SubmittedChecksum: []byte(sum), FallbackCap: true, RequestSha256: sent[:]})
	rejected := mustMarshalVerdict(t, &wirepb.Verdict{Status: wirepb.Status_STATUS_REJECTED, Message: "bad queue", RequestSha256: sent[:]})
	wrongHash := mustMarshalVerdict(t, &wirepb.Verdict{Status: wirepb.Status_STATUS_ACCEPTED, RequestSha256: other[:]})

	rep := func(v []byte, stderr string, exit int) runReport {
		return runReport{verdict: headBuffer{buf: v}, stderr: headBuffer{buf: []byte(stderr)}, exitCode: exit}
	}
	killedByParent := rep(accepted, "", -1)
	killedByParent.signaled, killedByParent.killedByParent = true, true
	signaled := rep(accepted, "", -1)
	signaled.signaled = true
	dropped := rep(accepted, "", 0)
	dropped.verdict.dropped = 1
	withErr := rep(withSum, "", 0)
	withErr.err = errors.New("boom")

	failures := []struct {
		name string
		rep  runReport
		want outcome
		msg  string
	}{
		{"killed by parent", killedByParent, outcomeTimeLimit, msgTimeLimit},
		{"signaled", signaled, outcomeKilled, msgKilled},
		{"fatal out of memory", rep(nil, "fatal error: runtime: out of memory\n", 2), outcomeMemory, msgMemory},
		{"thread", rep(nil, "runtime: failed to create new OS thread (have 2 already)\n", 2), outcomeMemory, msgMemory},
		{"cannot allocate", rep(nil, "x\nruntime: mmap: cannot allocate memory\n", 2), outcomeMemory, msgMemory},
		{"child limits", rep(nil, "configuration check: limits: cannot allocate memory\n", 3), outcomeFailed, msgFailed},
		{"other hash", rep(wrongHash, "", 0), outcomeFailed, msgFailed},
		{"dropped", dropped, outcomeFailed, msgFailed},
		{"no verdict", rep(nil, "", 0), outcomeFailed, msgFailed},
		{"err set", withErr, outcomeFailed, msgFailed},
	}
	for _, tt := range failures {
		t.Run(tt.name, func(t *testing.T) {
			res := judge(tt.rep, sent)
			assert.Equal(t, res, checkResult{outcome: tt.want, message: tt.msg})
		})
	}

	t.Run("accepted", func(t *testing.T) {
		res := judge(rep(accepted, "fatal error: out of memory\n", 0), sent)
		assert.Equal(t, res, checkResult{outcome: outcomeAccepted})
	})
	t.Run("accepted carries checksum and fallback", func(t *testing.T) {
		res := judge(rep(withSum, "", 0), sent)
		assert.Equal(t, res, checkResult{outcome: outcomeAccepted, submittedChecksum: sum, fallbackCap: true})
	})
	t.Run("rejected", func(t *testing.T) {
		res := judge(rep(rejected, "", 0), sent)
		assert.Equal(t, res, checkResult{outcome: outcomeRejected, message: "bad queue"})
	})
}

func TestHeadBuffer(t *testing.T) {
	var h headBuffer
	var want []byte
	for i, n := range []int{5000, 5000, 20000} {
		p := make([]byte, n)
		for j := range p {
			p[j] = byte((i*31 + j) % 256)
		}
		want = append(want, p...)
		got, err := h.Write(p)
		assert.NilError(t, err)
		assert.Equal(t, got, n)
	}
	assert.Equal(t, len(h.buf), 8192)
	assert.DeepEqual(t, h.buf, want[:8192])
	assert.Equal(t, h.dropped, int64(21808))
}

func TestNewRunnerDefaults(t *testing.T) {
	r := newRunner("/bin/true", []string{"x"}, defaultBudgetMiB)
	assert.Equal(t, r.deadline, 5*time.Second)
	assert.Equal(t, r.path, "/bin/true")
	assert.DeepEqual(t, r.args, []string{"x"})
	assert.Equal(t, r.budget, 144)
}
