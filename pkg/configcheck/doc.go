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

// Package configcheck validates scheduler configuration out of band. The caller starts its own binary again as a
// child process, sends it the configuration, and reads back a verdict. The child runs core's
// configs.ParseAndValidateConfig unchanged, under limits on memory, CPU time and files. The package works on Linux
// only; on other systems the child reports that it is not supported.
//
// In this package the caller is runner (runner.go, runner_linux.go): its check method runs one child and the
// function judge picks the outcome. The child is runChild and applyLimits (child_linux.go); planCap (capplan.go)
// plans the memory cap.
//
// # Why a child process
//
// Checking a configuration costs memory and CPU time, and the memory grows with the configuration. Run in a child,
// the check gets its own limits, set by the operating system, and the child pays the cost. The calling process only
// holds the request, the verdict and at most 8 KiB of the child's stderr. A new child is started for every check.
//
// # How the two processes talk
//
// A binary that runs checks must call RunChildIfRequested first in main (the tests call it first in TestMain); the
// caller starts that binary again with the argument --yunikorn-config-check-child. RunChildIfRequested looks only at
// that argument; in any other process it returns at once. The tests start their own test binary.
//
// What passes between the two:
//
//   - argument: --yunikorn-config-check-child, caller to child.
//   - environment: caller to child, replaced and not inherited. It holds GOMAXPROCS=1 and
//     YUNIKORN_CONFIG_CHECK_BUDGET_MIB, the memory budget in MiB.
//   - stdin: caller to child, the request. The caller closes it after writing.
//   - fd 3: child to caller, the verdict. The child closes it after writing.
//   - stderr: child to caller, the child's own error line and any Go runtime output. The caller keeps the first
//     8 KiB.
//   - stdout: not used.
//   - exit status: 0 after the verdict is written; 3 when a step fails (the budget value, the limits, reading stdin,
//     decoding the request, or encoding or writing the verdict); 2 when the Go runtime stops the child, for
//     example when memory runs out.
//
// Both messages are defined in internal/wirepb/wire.proto. The generated code, wire.pb.go, is committed and sits
// under internal, so no code outside pkg/configcheck can import it.
//
// The request has two fields:
//
//   - field 1, mode: MODE_CONFIG (1) asks for a configuration check; any other value is refused.
//   - field 2, body: the configuration.
//
// The child sets its limits first and then reads stdin to the end, so reading and parsing count against the limits.
// A decode error, an unknown field or a mode other than MODE_CONFIG ends it with exit status 3.
//
// The verdict has five fields:
//
//   - field 1, status: STATUS_ACCEPTED (1) or STATUS_REJECTED (2).
//   - field 2, message: core's message, made valid UTF-8 and cut to at most 4 KiB.
//   - field 3, submitted_checksum: on accept, the checksum from core's parsed configuration, when it is 64 bytes.
//   - field 4, fallback_cap: set when the child used the fallback memory cap, described under Limits.
//   - field 5, request_sha256: the SHA-256 of the request the child read.
//
// The caller uses a verdict only when all of these hold: no error occurred setting up the pipes, writing the
// request, reading the verdict, closing the pipes, starting the child or waiting for it; the child exited with
// status 0; the verdict fits in 8 KiB; it decodes with a valid status and a 32-byte hash; it encodes back to the
// same bytes; and its hash matches the request the caller sent.
//
// The hash has the highest field number on purpose. The Go protobuf encoder writes fields in number order, so the
// hash comes last and a verdict that was cut off fails to decode. Fields 1 to 4 are taken, so adding a field means
// giving the hash a higher number. TestUnmarshalVerdictTruncated fails if the hash stops being last, as long as
// fullVerdict sets every field.
//
// wire.pb.go is rebuilt from the .proto file by make generate. The target downloads protoc 36.0 and builds
// protoc-gen-go at the protobuf version in go.mod, both under tools. No other target runs it.
//
// # Limits
//
// The caller passes the memory budget to the child in the environment. The runner takes the budget when it is
// created; the tests use defaultBudgetMiB, 144 MiB. The child accepts 32 to 4096 MiB and ends with exit status 3 for
// any other value. The child sets all of its limits before it reads any input.
//
// The address-space limit (RLIMIT_AS) is set so that the heap has exactly the budget to grow into. The Go heap
// reserves address space one 64 MiB arena at a time, so at start the room left in the arena in use is unknown. The
// child finds out in three steps:
//
//   - It allocates 1 MiB filler buffers, never written, so they use address space but no resident memory, until
//     one filler makes the process's address space (VmSize in /proc/self/status) jump by at least 32 MiB. That means
//     a new arena has opened. It gives up after 256 fillers.
//   - It adds fillers until the new arena has budget mod 64 MiB left. The fillers stay referenced, so the heap
//     cannot reuse their space.
//   - It sets the limit to the current address space, plus budget divided by 64 whole arenas, plus 8 MiB for the
//     runtime's own memory.
//
// The Go memory limit is set to the runtime's total memory after the last filler plus half the budget.
//
// The child uses a fallback cap when no new arena opens within the 256 fillers, or when a second one opens during the
// top-up. The address-space limit is then the current address space plus the budget less one arena (nothing extra for a
// budget under 64 MiB), and the Go memory limit is the runtime's total plus half of that. Because the room left in the
// arena in use stays unknown, the check may get less room than the budget. The child sets fallback_cap in the verdict,
// and the caller logs a warning that the child used the fallback, with the budget.
//
// Every operating-system limit is set with its soft value equal to its hard value. The ones besides RLIMIT_AS are:
//
//   - CPU time: 10 s (RLIMIT_CPU).
//   - core file size: 0 (RLIMIT_CORE).
//   - file size: 0, so no file can be written (RLIMIT_FSIZE).
//   - open files: 0, so no new file descriptor can be opened (RLIMIT_NOFILE). Like every limit, it is set after
//     the child's last read of /proc, which needs a file descriptor.
//
// # Outcomes
//
// One check runs at a time in a process. A second caller waits up to 2 s for the slot, then gets the error
// "configuration check is busy". Every other way a check can end is an outcome in the result, which also carries the
// child's peak resident memory; that figure is at least the caller's own peak when it started the child. The result
// never carries the child's stderr or the configuration.
//
// The caller allows a child 5 s. At that deadline it sends SIGKILL to the child's process group. The child also gets
// SIGKILL if the thread that started it ends; the caller keeps its goroutine on that thread until the child has been
// waited for. Once the child has exited or the deadline has fired, the caller waits at most 1 s for the stderr copy,
// and then at most 1 s more for the verdict read.
//
// The outcome is the first of these that matches:
//
//   - time limit exceeded: the caller killed the child at the deadline.
//   - killed: any other signal ended the child.
//   - memory budget exceeded: the child exited with a non-zero status and the kept stderr has a Go runtime line
//     saying that memory could not be allocated or that a new OS thread could not be created.
//   - accepted or rejected: the caller can use the verdict. A rejection carries core's message.
//   - failed: anything else, including a request that cannot be encoded.
//
// The caller logs a warning for a failed outcome: with the error alone when the request cannot be encoded, and
// otherwise with the exit status, whether a signal ended the child, the error and the kept stderr (up to 8 KiB). It
// also logs a warning when the child used the fallback cap. The other outcomes are not logged by this package.
//
// # Testing
//
// The tests run the real child. TestMain calls RunChildIfRequested first, so the test binary is its own child, and
// it also serves as the stand-in programs the runner tests start in its place.
//
// TestCheckFile checks every .yaml or .yml file in a directory, or one file, and logs each outcome, time and child
// peak memory. A directory is read for regular files only, so symlinks are skipped. The test is skipped unless the
// -file flag is given; the flag takes a file or directory, absolute or relative to pkg/configcheck:
//
//	go test -v ./pkg/configcheck -run TestCheckFile -args -file=<absolute path of a file or directory>
//
// On other systems the test skips, and its message gives a docker run command for it.
//
// TestCheckGenerated checks two generated documents: a 10,000-key mapping, which must end as memory budget
// exceeded, and a small valid configuration, which must be accepted.
//
// TestCheckFile, TestCheckGenerated, TestChildMemoryCap and the memory case of TestRunnerRealChild skip under the
// race detector: there a capped child fails in the race runtime on a large input, before the outcome the test
// asserts. So make test runs the package a second time without -race.
//
// FuzzUnmarshalVerdict feeds arbitrary bytes to the verdict decoder and checks that whatever it accepts encodes back
// to the same bytes and has a valid status, message, checksum and hash. go test runs its seed inputs; go test -fuzz
// runs it for longer.
//
// After a change to wire.proto, run make generate and commit the new wire.pb.go; make test does not regenerate it.
package configcheck
