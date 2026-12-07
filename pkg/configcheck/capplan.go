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
	"strconv"
)

const (
	minBudgetMiB = 32
	maxBudgetMiB = 4096

	mib          = 1 << 20
	arenaMiB     = 64 // the Go heap reserves address space one arena at a time: 64 MiB on 64-bit Linux
	maxFillers   = 256
	arenaStepKiB = 32 << 10 // a rise in VmSize of at least this much means a new arena was reserved
	marginMiB    = 8        // address space left for the runtime's own memory beyond the heap
)

func parseBudgetMiB(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, err
	}
	if n < minBudgetMiB || n > maxBudgetMiB {
		return 0, fmt.Errorf("budget %d MiB outside %d to %d", n, minBudgetMiB, maxBudgetMiB)
	}
	return n, nil
}

// topUpBuffers is the number of fillers after the step that leaves budget%64 MiB free in the opened arena.
func topUpBuffers(budget int) int {
	return arenaMiB - 1 - budget%arenaMiB
}

func exactASMiB(budget int) uint64 {
	return uint64(max(budget/arenaMiB, 0))*arenaMiB + marginMiB
}

func exactMemMiB(budget int) int64 {
	return int64(budget / 2)
}

func fallbackASMiB(budget int) uint64 {
	return uint64(max(budget-arenaMiB, 0))
}

func fallbackMemMiB(budget int) int64 {
	return int64(max(budget-arenaMiB, 0) / 2)
}

type capPlan struct {
	asLimit  uint64
	memLimit int64 // the runtime's own total after the last filler plus the headroom
	fallback bool
}

// planCap makes the heap room under the address-space limit exactly budget MiB. The heap reserves address space
// one arena at a time, so the room left in the current arena is unknown: planCap adds fillers until a new arena
// opens, then tops it up. An arena that does not open, or opens again during the top-up, gives the fallback.
func planCap(budget int, addBuffer func(), vmSizeKiB func() (uint64, error), goMemBytes func() int64) (capPlan, error) {
	added := 0
	add := func() (uint64, error) {
		addBuffer()
		added++
		return vmSizeKiB()
	}
	fallback := func(vmKiB uint64) capPlan {
		return capPlan{
			asLimit:  vmKiB<<10 + fallbackASMiB(budget)*mib,
			memLimit: goMemBytes() + fallbackMemMiB(budget)*mib,
			fallback: true,
		}
	}
	prev, err := vmSizeKiB()
	if err != nil {
		return capPlan{}, err
	}
	var opened uint64
	for opened == 0 {
		if added >= maxFillers {
			return fallback(prev), nil
		}
		cur, err := add()
		if err != nil {
			return capPlan{}, err
		}
		if cur >= prev+arenaStepKiB {
			opened = cur
		}
		prev = cur
	}
	for range topUpBuffers(budget) {
		cur, err := add()
		if err != nil {
			return capPlan{}, err
		}
		if cur >= opened+arenaStepKiB {
			return fallback(cur), nil
		}
		prev = cur
	}
	return capPlan{
		asLimit:  prev<<10 + exactASMiB(budget)*mib,
		memLimit: goMemBytes() + exactMemMiB(budget)*mib,
	}, nil
}
