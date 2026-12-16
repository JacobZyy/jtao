package workflow

import (
	"fmt"
	"strings"
)

type ReviewFinding struct {
	Location string `json:"location"`
	Evidence string `json:"evidence"`
	Severity string `json:"severity"`
	Fix      string `json:"fix"`
}

type ReviewVerdict struct {
	TreeHash  string          `json:"treeHash"`
	Standards []ReviewFinding `json:"standards"`
	Spec      []ReviewFinding `json:"spec"`
	Verdict   string          `json:"verdict"`
}

// Validate also enforces the hard-finding veto independently of the model.
func (v *ReviewVerdict) Validate() error {
	if v == nil || v.TreeHash == "" || v.Standards == nil || v.Spec == nil || (v.Verdict != "pass" && v.Verdict != "changes-requested") {
		return fmt.Errorf("invalid dual-axis review verdict")
	}
	for _, axis := range [][]ReviewFinding{v.Standards, v.Spec} {
		for _, f := range axis {
			if strings.TrimSpace(f.Location) == "" || strings.TrimSpace(f.Evidence) == "" || strings.TrimSpace(f.Fix) == "" || (f.Severity != "hard" && f.Severity != "judgement") {
				return fmt.Errorf("invalid review finding")
			}
			if f.Severity == "hard" {
				v.Verdict = "changes-requested"
			}
		}
	}
	return nil
}
