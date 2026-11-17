// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package dispatcher

import (
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/agent-result-v1.json")
	require.NoError(t, err)
	return b
}

func TestParseResultFixture(t *testing.T) {
	r, err := ParseResult(fixture(t), "sha256:0123456789abcdef")
	require.NoError(t, err)
	assert.Equal(t, RunResult{
		Outcome:   "pr_opened",
		PR:        "https://github.com/aws-controllers-k8s/s3-controller/pull/240",
		Workflow:  "add-field",
		ProwJobID: "autopilot-0123456789abcdef-g1-r1",
		Tokens:    1280000,
		E2ERuns:   1,
	}, r)
}

func TestParseResultRejects(t *testing.T) {
	good := string(fixture(t))
	for name, tc := range map[string]struct {
		data, workItem, want string
	}{
		"other work item":  {good, "sha256:ffffffffffffffff", "work item"},
		"no work item":     {strings.Replace(good, `"sha256:0123456789abcdef"`, `""`, 1), "sha256:0123456789abcdef", "work item"},
		"no key to check":  {good, "", "no work item"},
		"schema only":      {`{"schema":"ack.autopilot.result/v1","work_item":"sha256:0123456789abcdef"}`, "sha256:0123456789abcdef", "no outcome"},
		"empty outcome":    {strings.Replace(good, `"pr_opened"`, `""`, 1), "sha256:0123456789abcdef", "no outcome"},
		"schema":           {strings.Replace(good, "result/v1", "result/v2", 1), "sha256:0123456789abcdef", "schema"},
		"not json":         {"{", "sha256:0123456789abcdef", "decode"},
		"negative tokens":  {strings.Replace(good, `"total": 1280000`, `"total": -1`, 1), "sha256:0123456789abcdef", "negative"},
		"negative e2e":     {strings.Replace(good, `"attempts": 1`, `"attempts": -1`, 1), "sha256:0123456789abcdef", "negative"},
		"negative impl":    {strings.Replace(good, `"impl": 2`, `"impl": -1`, 1), "sha256:0123456789abcdef", "negative"},
		"negative replan":  {strings.Replace(good, `"replan": 0`, `"replan": -1`, 1), "sha256:0123456789abcdef", "negative"},
		"too large":        {good + strings.Repeat(" ", MaxResultBytes), "sha256:0123456789abcdef", "larger"},
		"trailing garbage": {good + "{}", "sha256:0123456789abcdef", "decode"},
		"trailing brace":   {good + "}", "sha256:0123456789abcdef", "data after the object"},
		"trailing bracket": {good + "]", "sha256:0123456789abcdef", "data after the object"},
		"tokens too big":   {strings.Replace(good, `"total": 1280000`, `"total": 1099511627777`, 1), "sha256:0123456789abcdef", "out of range"},
		"input too big":    {strings.Replace(good, `"input": 1200000`, `"input": 1099511627777`, 1), "sha256:0123456789abcdef", "out of range"},
		"attempts too big": {strings.Replace(good, `"attempts": 1`, `"attempts": 1001`, 1), "sha256:0123456789abcdef", "out of range"},
		"impl too big":     {strings.Replace(good, `"impl": 2`, `"impl": 1001`, 1), "sha256:0123456789abcdef", "out of range"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseResult([]byte(tc.data), tc.workItem)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			if tc.workItem == "" {
				return
			}
			// ParseResultAny skips only the work-item check.
			_, errAny := ParseResultAny([]byte(tc.data))
			if strings.Contains(tc.want, "work item") {
				assert.NoError(t, errAny)
			} else {
				assert.Error(t, errAny)
			}
		})
	}
}

func TestParseResultAny(t *testing.T) {
	data := strings.Replace(string(fixture(t)), `"sha256:0123456789abcdef"`, `""`, 1)
	r, err := ParseResultAny([]byte(data))
	require.NoError(t, err)
	want, err := ParseResult(fixture(t), "sha256:0123456789abcdef")
	require.NoError(t, err)
	assert.Equal(t, want, r)
}

func TestParseResultSchemaSentinel(t *testing.T) {
	data := strings.Replace(string(fixture(t)), "result/v1", "result/v2", 1)
	_, err := ParseResult([]byte(data), "sha256:0123456789abcdef")
	assert.True(t, errors.Is(err, ErrResultSchema), err)
	_, err = ParseResult([]byte("{"), "sha256:0123456789abcdef")
	assert.False(t, errors.Is(err, ErrResultSchema), err)
}

func TestParseResultTokensNotBelowInputPlusOutput(t *testing.T) {
	data := strings.Replace(string(fixture(t)), `"total": 1280000`, `"total": 1`, 1)
	r, err := ParseResult([]byte(data), "sha256:0123456789abcdef")
	require.NoError(t, err)
	assert.Equal(t, int64(1280000), r.Tokens, "input+output when total is smaller")

	data = strings.Replace(string(fixture(t)), `"total": 1280000`, `"total": 2000000`, 1)
	r, err = ParseResult([]byte(data), "sha256:0123456789abcdef")
	require.NoError(t, err)
	assert.Equal(t, int64(2000000), r.Tokens, "total when it is larger")
}

func TestParseResultIgnoresUnknownFields(t *testing.T) {
	data := strings.Replace(string(fixture(t)), `"workflow"`, `"later_field": 1, "workflow"`, 1)
	r, err := ParseResult([]byte(data), "sha256:0123456789abcdef")
	require.NoError(t, err)
	want, err := ParseResult(fixture(t), "sha256:0123456789abcdef")
	require.NoError(t, err)
	assert.Equal(t, want, r)
	assert.Equal(t, int64(1280000), r.Tokens)
}

func TestParseResultAcceptsLimits(t *testing.T) {
	good := string(fixture(t))
	data := strings.Replace(good, `"total": 1280000`, `"total": 1099511627776`, 1)
	data = strings.Replace(data, `"attempts": 1`, `"attempts": 1000`, 1)
	r, err := ParseResult([]byte(data), "sha256:0123456789abcdef")
	require.NoError(t, err)
	assert.Equal(t, int64(1<<40), r.Tokens)
	assert.Equal(t, 1000, r.E2ERuns)
}

func TestInfraReasonsMatchFixture(t *testing.T) {
	// result.py's INFRA_REASONS is tested against the same file.
	b, err := os.ReadFile("testdata/result-reasons-v1.json")
	require.NoError(t, err)
	var want struct{ Infra, Work []string }
	require.NoError(t, json.Unmarshal(b, &want))
	var got []string
	for r := range infraReasons {
		got = append(got, r)
	}
	sort.Strings(got)
	assert.Equal(t, want.Infra, got)
	for _, r := range want.Work {
		assert.False(t, InfraReason(r), r)
	}
	assert.False(t, InfraReason(""), "an empty reason fails toward a person")
	assert.False(t, InfraReason("SOMETHING_NEW"), "an unknown reason fails toward a person")
}
