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
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/apache/yunikorn-k8shim/pkg/configcheck/internal/wirepb"
)

const (
	maxMessageBytes = 4096
	checksumBytes   = 64
)

func unmarshalRequest(b []byte) (*wirepb.Request, error) {
	m := &wirepb.Request{}
	if err := proto.Unmarshal(b, m); err != nil {
		return nil, err
	}
	if len(m.ProtoReflect().GetUnknown()) > 0 {
		return nil, errors.New("unexpected request field")
	}
	if m.GetMode() != wirepb.Mode_MODE_CONFIG {
		return nil, errors.New("unsupported request mode")
	}
	return m, nil
}

func marshalVerdict(v *wirepb.Verdict) ([]byte, error) {
	m := &wirepb.Verdict{
		Status:        v.GetStatus(),
		Message:       cleanMessage(v.GetMessage()),
		FallbackCap:   v.GetFallbackCap(),
		RequestSha256: v.GetRequestSha256(),
	}
	if len(v.GetSubmittedChecksum()) == checksumBytes {
		m.SubmittedChecksum = v.GetSubmittedChecksum()
	}
	return proto.Marshal(m)
}

// cleanMessage replaces invalid UTF-8, then cuts to the size limit on a rune boundary.
func cleanMessage(m string) string {
	m = strings.ToValidUTF8(m, "\uFFFD")
	if len(m) <= maxMessageBytes {
		return m
	}
	n := maxMessageBytes
	for n > 0 && !utf8.RuneStart(m[n]) {
		n--
	}
	return m[:n]
}

// unmarshalVerdict accepts exactly the bytes marshalVerdict writes for the verdict it returns.
func unmarshalVerdict(b []byte) (*wirepb.Verdict, error) {
	v := &wirepb.Verdict{}
	if err := proto.Unmarshal(b, v); err != nil {
		return nil, err
	}
	if v.GetStatus() != wirepb.Status_STATUS_ACCEPTED && v.GetStatus() != wirepb.Status_STATUS_REJECTED {
		return nil, errors.New("invalid verdict status")
	}
	if len(v.GetRequestSha256()) != sha256.Size {
		return nil, errors.New("verdict request hash has the wrong length")
	}
	canonical, err := marshalVerdict(v)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, b) {
		return nil, errors.New("verdict is not in canonical form")
	}
	return v, nil
}
