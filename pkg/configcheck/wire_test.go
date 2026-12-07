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
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"gotest.tools/v3/assert"

	"github.com/apache/yunikorn-k8shim/pkg/configcheck/internal/wirepb"
)

var (
	testHash     = bytes.Repeat([]byte{7}, sha256.Size)
	testChecksum = strings.Repeat("c", checksumBytes)
	hashField    = (&wirepb.Verdict{}).ProtoReflect().Descriptor().Fields().ByName("request_sha256").Number()
)

func mustMarshalVerdict(t testing.TB, v *wirepb.Verdict) []byte {
	t.Helper()
	b, err := marshalVerdict(v)
	assert.NilError(t, err)
	return b
}

func mustMarshalRequest(t testing.TB, r *wirepb.Request) []byte {
	t.Helper()
	b, err := proto.Marshal(r)
	assert.NilError(t, err)
	return b
}

func varintField(b []byte, num protowire.Number, v uint64) []byte {
	b = protowire.AppendTag(b, num, protowire.VarintType)
	return protowire.AppendVarint(b, v)
}

func bytesField(b []byte, num protowire.Number, v []byte) []byte {
	b = protowire.AppendTag(b, num, protowire.BytesType)
	return protowire.AppendBytes(b, v)
}

func fullVerdict() *wirepb.Verdict {
	return &wirepb.Verdict{
		Status:            wirepb.Status_STATUS_REJECTED,
		Message:           "bad configuration",
		SubmittedChecksum: []byte(testChecksum),
		FallbackCap:       true,
		RequestSha256:     testHash,
	}
}

func minimalVerdict() *wirepb.Verdict {
	return &wirepb.Verdict{Status: wirepb.Status_STATUS_ACCEPTED, RequestSha256: testHash}
}

func verdictRoundTripCases() map[string]*wirepb.Verdict {
	return map[string]*wirepb.Verdict{
		"accepted with only status and hash": minimalVerdict(),
		"rejected with every field":          fullVerdict(),
	}
}

func verdictRejectInputs() map[string][]byte {
	return map[string][]byte{
		"empty input":                 nil,
		"status absent":               bytesField(nil, hashField, testHash),
		"status 0 explicit":           bytesField(varintField(nil, 1, 0), hashField, testHash),
		"status 3":                    bytesField(varintField(nil, 1, 3), hashField, testHash),
		"hash absent":                 varintField(nil, 1, 1),
		"hash 31 bytes":               bytesField(varintField(nil, 1, 1), hashField, testHash[:31]),
		"hash 33 bytes":               bytesField(varintField(nil, 1, 1), hashField, append(bytes.Clone(testHash), 0)),
		"message 4097 bytes":          bytesField(bytesField(varintField(nil, 1, 1), 2, bytes.Repeat([]byte("a"), 4097)), hashField, testHash),
		"message invalid UTF-8":       bytesField(bytesField(varintField(nil, 1, 1), 2, []byte("\xff")), hashField, testHash),
		"message present and empty":   bytesField(bytesField(varintField(nil, 1, 1), 2, nil), hashField, testHash),
		"checksum 63 bytes":           bytesField(bytesField(varintField(nil, 1, 1), 3, []byte(testChecksum[:63])), hashField, testHash),
		"checksum present and empty":  bytesField(bytesField(varintField(nil, 1, 1), 3, nil), hashField, testHash),
		"fallback 2":                  bytesField(varintField(varintField(nil, 1, 1), 4, 2), hashField, testHash),
		"fallback 0 explicit":         bytesField(varintField(varintField(nil, 1, 1), 4, 0), hashField, testHash),
		"unknown field before hash":   bytesField(varintField(varintField(nil, 1, 1), hashField+1, 1), hashField, testHash),
		"unknown field after hash":    varintField(bytesField(varintField(nil, 1, 1), hashField, testHash), hashField+1, 1),
		"status twice":                bytesField(varintField(varintField(nil, 1, 1), 1, 1), hashField, testHash),
		"hash before status":          varintField(bytesField(nil, hashField, testHash), 1, 1),
		"status with bytes wire type": bytesField(bytesField(nil, 1, []byte{1}), hashField, testHash),
		"status non-minimal varint": bytesField(append(
			protowire.AppendTag(nil, 1, protowire.VarintType), 0x81, 0x00), hashField, testHash),
		"extra byte after hash": append(bytesField(varintField(nil, 1, 1), hashField, testHash), 0),
	}
}

func TestVerdictRoundTrip(t *testing.T) {
	for name, v := range verdictRoundTripCases() {
		t.Run(name, func(t *testing.T) {
			got, err := unmarshalVerdict(mustMarshalVerdict(t, v))
			assert.NilError(t, err)
			assert.DeepEqual(t, got, v, protocmp.Transform())
		})
	}
}

func TestMarshalVerdictMessageAndChecksum(t *testing.T) {
	tests := []struct {
		name     string
		message  string
		checksum string
		wantMsg  string
		wantSum  string
	}{
		{"3-byte runes cut on a rune boundary", strings.Repeat("\u20ac", 2000), "", strings.Repeat("\u20ac", 1365), ""},
		{"4096 bytes unchanged", strings.Repeat("a", 4096), "", strings.Repeat("a", 4096), ""},
		{"invalid byte replaced before the cut", strings.Repeat("a", 4095) + "\xff", "", strings.Repeat("a", 4095), ""},
		{"invalid byte in the middle", "a\xffb", "", "a\ufffdb", ""},
		{"checksum 63 bytes dropped", "", testChecksum[:63], "", ""},
		{"checksum 65 bytes dropped", "", testChecksum + "c", "", ""},
		{"checksum 64 bytes kept", "", testChecksum, "", testChecksum},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := minimalVerdict()
			v.Message, v.SubmittedChecksum = tt.message, []byte(tt.checksum)
			got, err := unmarshalVerdict(mustMarshalVerdict(t, v))
			assert.NilError(t, err)
			assert.Equal(t, got.GetMessage(), tt.wantMsg)
			assert.Equal(t, string(got.GetSubmittedChecksum()), tt.wantSum)
		})
	}
}

func TestUnmarshalVerdictRejects(t *testing.T) {
	for name, in := range verdictRejectInputs() {
		t.Run(name, func(t *testing.T) {
			_, err := unmarshalVerdict(in)
			assert.Assert(t, err != nil)
		})
	}
}

func TestUnmarshalVerdictHandBuilt(t *testing.T) {
	v, err := unmarshalVerdict(bytesField(varintField(nil, 1, 1), hashField, testHash))
	assert.NilError(t, err)
	assert.Equal(t, v.GetStatus(), wirepb.Status_STATUS_ACCEPTED)
	assert.Assert(t, bytes.Equal(v.GetRequestSha256(), testHash))
}

func TestUnmarshalVerdictTruncated(t *testing.T) {
	for name, v := range map[string]*wirepb.Verdict{"full": fullVerdict(), "minimal": minimalVerdict()} {
		full := mustMarshalVerdict(t, v)
		for i := 0; i < len(full); i++ {
			_, err := unmarshalVerdict(full[:i])
			assert.Assert(t, err != nil, "%s verdict cut to %d of %d bytes decoded", name, i, len(full))
		}
	}
}

func TestRequestRoundTrip(t *testing.T) {
	for name, r := range map[string]*wirepb.Request{
		"config with body":       {Mode: wirepb.Mode_MODE_CONFIG, Body: []byte("queues: []")},
		"config with empty body": {Mode: wirepb.Mode_MODE_CONFIG},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := unmarshalRequest(mustMarshalRequest(t, r))
			assert.NilError(t, err)
			assert.Equal(t, got.GetMode(), r.GetMode())
			assert.Assert(t, bytes.Equal(got.GetBody(), r.GetBody()))
		})
	}
}

func TestUnmarshalRequestRejects(t *testing.T) {
	configMode := varintField(nil, 1, 1)
	for name, in := range map[string][]byte{
		"empty input":           nil,
		"mode absent":           bytesField(nil, 2, []byte("x")),
		"mode 0 explicit":       bytesField(varintField(nil, 1, 0), 2, []byte("x")),
		"unsupported mode":      bytesField(varintField(nil, 1, 2), 2, []byte("x")),
		"unknown varint field":  varintField(bytes.Clone(configMode), 3, 1),
		"unknown bytes field":   bytesField(bytes.Clone(configMode), 4, []byte("x")),
		"body with varint type": varintField(bytes.Clone(configMode), 2, 1),
		"body length past end": append(
			protowire.AppendVarint(protowire.AppendTag(bytes.Clone(configMode), 2, protowire.BytesType), 10), "abc"...),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := unmarshalRequest(in)
			assert.Assert(t, err != nil)
		})
	}
}

func FuzzUnmarshalVerdict(f *testing.F) {
	for _, v := range verdictRoundTripCases() {
		f.Add(mustMarshalVerdict(f, v))
	}
	for _, in := range verdictRejectInputs() {
		f.Add(in)
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		v, err := unmarshalVerdict(in)
		if err != nil {
			return
		}
		assert.Assert(t, bytes.Equal(mustMarshalVerdict(t, v), in))
		assert.Assert(t, v.GetStatus() == wirepb.Status_STATUS_ACCEPTED || v.GetStatus() == wirepb.Status_STATUS_REJECTED)
		assert.Assert(t, utf8.ValidString(v.GetMessage()) && len(v.GetMessage()) <= maxMessageBytes)
		assert.Assert(t, len(v.GetSubmittedChecksum()) == 0 || len(v.GetSubmittedChecksum()) == checksumBytes)
		assert.Assert(t, len(v.GetRequestSha256()) == sha256.Size)
	})
}
