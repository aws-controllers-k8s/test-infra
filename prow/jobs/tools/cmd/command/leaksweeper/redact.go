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

package leaksweeper

import (
	"io"
	"sort"
	"strings"
)

// Job logs and artifacts can be world-readable, so account IDs must not reach
// them. Code identifies an account by its services (Account.Label). As a
// second line of defence everything the tool prints or stores also goes through
// RedactIDs, which catches IDs inside text it does not control, such as aws-nuke
// output and AWS CLI error messages.

const redactedID = "<account>"

// RedactIDs replaces every run of exactly 12 digits with "<account>". Shorter
// and longer digit runs (timestamps, counts, request IDs) are left alone.
func RedactIDs(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] < '0' || s[i] > '9' {
			b.WriteByte(s[i])
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		if j-i == 12 {
			b.WriteString(redactedID)
		} else {
			b.WriteString(s[i:j])
		}
		i = j
	}
	return b.String()
}

// RedactBytes is RedactIDs for byte slices.
func RedactBytes(b []byte) []byte { return []byte(RedactIDs(string(b))) }

// redactWriter redacts each Write. The log package and fmt write one complete
// line at a time, so an ID is never split across writes.
type redactWriter struct{ w io.Writer }

func (r redactWriter) Write(p []byte) (int, error) {
	if _, err := r.w.Write(RedactBytes(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Label names an account by its sorted services, for logs, the summary and
// artifact paths.
func (a Account) Label() string {
	s := append([]string(nil), a.Services...)
	sort.Strings(s)
	if len(s) == 0 {
		return "unknown"
	}
	return strings.Join(s, "+")
}
