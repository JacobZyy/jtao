package verifyenv

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

type testReport struct {
	Runner string
	Failed []string
}

// FailureExcerpt retains all IDs or none. A partial list could hide a regression.
func FailureExcerpt(output string, pos int) string {
	excerpt := Excerpt(output, pos)
	if len(excerpt) < len(output) && strings.HasPrefix(output, "{") {
		if r, ok := parseReport(output); ok {
			b, _ := json.Marshal(r)
			if len(b) <= 64000 {
				return reportPrefix + string(b)
			}
		}
	}
	return excerpt
}

const reportPrefix = "jtao:test-report:v1:"

func parseReport(output string) (testReport, bool) {
	var r testReport
	if strings.Contains(output, "[REDACTED]") {
		return r, false
	}
	if data, ok := strings.CutPrefix(output, reportPrefix); ok {
		if json.Unmarshal([]byte(data), &r) != nil || !slices.IsSorted(r.Failed) {
			return r, false
		}
		return r, r.Runner == "go" || r.Runner == "vitest"
	}
	var v struct {
		NumFailedTests            *int
		NumRuntimeErrorTestSuites int
		TestResults               []struct {
			Name, Status     string
			AssertionResults []struct{ FullName, Status string }
		}
	}
	if json.Unmarshal([]byte(output), &v) == nil && v.TestResults != nil {
		r.Runner = "vitest"
		if v.NumRuntimeErrorTestSuites != 0 {
			return r, false
		}
		for _, suite := range v.TestResults {
			before := len(r.Failed)
			for _, a := range suite.AssertionResults {
				if a.Status == "" {
					return r, false
				}
				if a.Status == "failed" {
					if a.FullName == "" || suite.Name == "" {
						return r, false
					}
					r.Failed = append(r.Failed, suite.Name+"::"+a.FullName)
				}
			}
			if before == len(r.Failed) && suite.Status == "failed" {
				return r, false
			}
		}
		if v.NumFailedTests != nil && *v.NumFailedTests != len(r.Failed) {
			return r, false
		}
	} else {
		r.Runner = "go"
		failed := map[string]bool{}
		for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
			var e struct{ Action, Package, Test, FailedBuild string }
			if json.Unmarshal([]byte(line), &e) != nil || e.Package == "" || e.FailedBuild != "" {
				return r, false
			}
			switch e.Action {
			case "fail":
				if e.Test == "" {
					if !failed[e.Package] {
						return r, false
					}
					continue
				}
				failed[e.Package] = true
				r.Failed = append(r.Failed, e.Package+"::"+e.Test)
			case "pass", "start", "run", "pause", "cont", "bench", "output", "skip":
			default:
				return r, false
			}
		}
	}
	slices.Sort(r.Failed)
	r.Failed = slices.Compact(r.Failed)
	return r, len(r.Failed) > 0
}

// Vitest reports absolute suite paths, which differ across worktrees.
func (r testReport) relativeTo(cwd string) {
	if r.Runner != "vitest" || cwd == "" {
		return
	}
	for i, id := range r.Failed {
		r.Failed[i] = strings.TrimPrefix(id, filepath.Clean(cwd)+string(filepath.Separator))
	}
	slices.Sort(r.Failed)
}

// RegressionDiff uses an empty before value for a successful baseline.
// An empty reason means the caller must retain the exit-code decision.
func RegressionDiff(before, after, baseDir, postDir string) (pass bool, reason string) {
	a, ok := parseReport(after)
	if !ok || len(a.Failed) == 0 {
		return false, ""
	}
	b, ok := parseReport(before)
	if before != "" && (!ok || a.Runner != b.Runner) {
		return false, ""
	}
	b.relativeTo(baseDir)
	a.relativeTo(postDir)
	var existing, added []string
	for _, id := range a.Failed {
		if _, found := slices.BinarySearch(b.Failed, id); found {
			existing = append(existing, id)
		} else {
			added = append(added, id)
		}
	}
	return len(added) == 0, fmt.Sprintf("new regressions: %q; pre-existing failures: %q", added, existing)
}
