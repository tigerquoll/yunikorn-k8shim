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
	"errors"
	"testing"

	"gotest.tools/v3/assert"
)

func TestParseBudgetMiB(t *testing.T) {
	for in, want := range map[string]int{"32": 32, "144": 144, "4096": 4096} {
		t.Run(in, func(t *testing.T) {
			got, err := parseBudgetMiB(in)
			assert.NilError(t, err)
			assert.Equal(t, got, want)
		})
	}
	for _, in := range []string{"", "31", "4097", "abc", "1.5", "-144", " 144"} {
		t.Run("bad "+in, func(t *testing.T) {
			_, err := parseBudgetMiB(in)
			assert.Assert(t, err != nil)
		})
	}
}

func TestCapArithmetic(t *testing.T) {
	for budget, want := range map[int]int{32: 31, 64: 63, 127: 0, 144: 47} {
		assert.Equal(t, topUpBuffers(budget), want, "top-up for %d", budget)
	}
	for budget, want := range map[int]uint64{32: 8, 64: 72, 144: 136, 4096: 4104} {
		assert.Equal(t, exactASMiB(budget), want, "exact RLIMIT_AS for %d", budget)
	}
	assert.Equal(t, exactMemMiB(144), int64(72))
	for budget, want := range map[int]uint64{144: 80, 64: 0, 32: 0} {
		assert.Equal(t, fallbackASMiB(budget), want, "fallback RLIMIT_AS for %d", budget)
	}
	assert.Equal(t, fallbackMemMiB(144), int64(40))
	assert.Equal(t, fallbackMemMiB(64), int64(0))
	assert.Equal(t, fallbackMemMiB(32), int64(0))
}

// fakeVM models VmSize: it drifts 512 KiB per buffer and grows by a 64 MiB arena at each buffer count in steps.
type fakeVM struct {
	steps   []int
	failAt  int
	added   int
	drift   uint64
	lastKiB uint64
}

func (f *fakeVM) addBuffer() {
	f.added++
	f.drift += 512
}

func (f *fakeVM) vmSizeKiB() (uint64, error) {
	if f.failAt >= 0 && f.added == f.failAt {
		return 0, errors.New("read failed")
	}
	size := 100000 + f.drift
	for _, s := range f.steps {
		if f.added >= s {
			size += 64 << 10
		}
	}
	f.lastKiB = size
	return size, nil
}

func TestPlanCap(t *testing.T) {
	tests := []struct {
		name    string
		steps   []int
		failAt  int
		added   int
		asMiB   uint64
		memMiB  int64
		fall    bool
		wantErr bool
	}{
		{name: "step at 10", steps: []int{10}, failAt: -1, added: 57, asMiB: 136, memMiB: 57 + 72},
		{name: "no step", failAt: -1, added: 256, asMiB: 80, memMiB: 256 + 40, fall: true},
		{name: "step during top-up", steps: []int{10, 20}, failAt: -1, added: 20, asMiB: 80, memMiB: 20 + 40, fall: true},
		{name: "read error", steps: []int{10}, failAt: 3, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeVM{steps: tt.steps, failAt: tt.failAt}
			plan, err := planCap(144, f.addBuffer, f.vmSizeKiB, func() int64 { return int64(f.added)*mib + 7*mib })
			if tt.wantErr {
				assert.Assert(t, err != nil)
				assert.Equal(t, plan, capPlan{})
				return
			}
			assert.NilError(t, err)
			assert.Equal(t, f.added, tt.added)
			assert.Equal(t, plan, capPlan{
				asLimit:  f.lastKiB<<10 + tt.asMiB*mib,
				memLimit: (tt.memMiB + 7) * mib,
				fallback: tt.fall,
			})
		})
	}
}
