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
	"fmt"
	"regexp"
	"sort"
	"strconv"
)

// The patterns below read aws-nuke's log text. The text is also present inside
// the "msg" field of --json lines, so one pattern serves both formats. They are
// based on the libnuke source and need a check against a real run.
var (
	scanSummaryRE = regexp.MustCompile(`Scan complete: (\d+) total, (\d+) nukeable, (\d+) filtered`)
	nukeDoneRE    = regexp.MustCompile(`Nuke complete: (\d+) failed, (\d+) skipped, (\d+) finished`)
	itemRE        = regexp.MustCompile(`(?m)(?:^|[\s"])[a-z0-9-]+ - ([A-Za-z][A-Za-z0-9:]*) - [^\n]*? - (would remove|filtered by config)`)
)

// ScanSummary is what one aws-nuke run reported.
type ScanSummary struct {
	Total, Nukeable, Filtered int
	HaveScan                  bool
	Failed, Skipped, Finished int
	HaveNuke                  bool
	// WouldRemove and Filtered count items per resource type.
	WouldRemoveByType map[string]int
	FilteredByType    map[string]int
}

// ParseNukeOutput extracts counts and per-type items from aws-nuke output.
func ParseNukeOutput(out []byte) ScanSummary {
	s := ScanSummary{WouldRemoveByType: map[string]int{}, FilteredByType: map[string]int{}}
	if m := scanSummaryRE.FindSubmatch(out); m != nil {
		s.Total, s.Nukeable, s.Filtered = atoi(m[1]), atoi(m[2]), atoi(m[3])
		s.HaveScan = true
	}
	if ms := nukeDoneRE.FindAllSubmatch(out, -1); len(ms) > 0 {
		m := ms[len(ms)-1]
		s.Failed, s.Skipped, s.Finished = atoi(m[1]), atoi(m[2]), atoi(m[3])
		s.HaveNuke = true
	}
	for _, m := range itemRE.FindAllSubmatch(out, -1) {
		if string(m[2]) == "would remove" {
			s.WouldRemoveByType[string(m[1])]++
		} else {
			s.FilteredByType[string(m[1])]++
		}
	}
	return s
}

func atoi(b []byte) int {
	n, _ := strconv.Atoi(string(b))
	return n
}

// CheckScanParentChild fails when a type that would be removed has a required
// child that the scan filtered: AWS then refuses the parent every pass.
func CheckScanParentChild(s ScanSummary) []string {
	var problems []string
	parents := make([]string, 0, len(requiredChildren))
	for p := range requiredChildren {
		parents = append(parents, p)
	}
	sort.Strings(parents)
	for _, p := range parents {
		if s.WouldRemoveByType[p] == 0 {
			continue
		}
		for _, c := range requiredChildren[p] {
			if s.FilteredByType[c] > 0 {
				problems = append(problems, fmt.Sprintf("%d %s would be removed but %d %s are filtered", s.WouldRemoveByType[p], p, s.FilteredByType[c], c))
			}
		}
	}
	return problems
}

// expectedResidualTypes are types whose deletion is asynchronous or delayed
// by AWS, so a post-apply scan may still list them.
var expectedResidualTypes = map[string]bool{
	"MSKCluster": true, "OSDomain": true, "EKSCluster": true, "MemoryDBCluster": true,
	"ElasticacheCacheCluster": true, "ElasticacheReplicationGroup": true, "EC2NATGateway": true,
	"ACMPCACertificateAuthority": true, "KMSKey": true,
}

// SplitResidual separates the types a post-apply scan still lists into
// expected (in-flight deletions) and unexpected (a gap in the includes).
func SplitResidual(s ScanSummary) (expected, unexpected int) {
	for t, n := range s.WouldRemoveByType {
		if expectedResidualTypes[t] {
			expected += n
		} else {
			unexpected += n
		}
	}
	return expected, unexpected
}
