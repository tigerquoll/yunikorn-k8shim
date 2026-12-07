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

// Package configcheck validates scheduler configuration out of band. The caller (runner) starts its own binary
// again as a child with memory, CPU-time and file limits, sends it the configuration, and reads back a verdict
// (wire). Linux only; on other systems the child reports that it is not supported.
package configcheck

import "os"

const (
	childArg        = "--yunikorn-config-check-child"
	budgetEnv       = "YUNIKORN_CONFIG_CHECK_BUDGET_MIB"
	verdictFD       = 3 // the caller's first extra file
	exitChildFailed = 3
)

// RunChildIfRequested runs the configuration check child and exits when the process was started as one.
// It must be the first call in main, before flags, logging or any client.
func RunChildIfRequested() {
	if len(os.Args) > 1 && os.Args[1] == childArg {
		os.Exit(runChild())
	}
}
