package workflow

import (
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"
)

type ReviewFinding struct {
	Location string `json:"location"`
	Evidence string `json:"evidence"`
	Severity string `json:"severity"`
	Fix      string `json:"fix"`
}

type ReviewVerdict struct {
	SpecStatus string          `json:"specStatus"`
	TreeHash   string          `json:"treeHash"`
	Standards  []ReviewFinding `json:"standards"`
	Spec       []ReviewFinding `json:"spec"`
	Verdict    string          `json:"verdict"`
}

// Validate also enforces the hard-finding veto independently of the model.
func (v *ReviewVerdict) Validate() error {
	if v == nil || v.TreeHash == "" || v.Standards == nil || (v.Verdict != "pass" && v.Verdict != "changes-requested") {
		return fmt.Errorf("invalid dual-axis review verdict")
	}
	switch v.SpecStatus {
	case "", "available": // Older verdicts always required both axes.
		if v.Spec == nil {
			return fmt.Errorf("missing spec axis")
		}
		v.SpecStatus = "available"
	case "missing":
		if len(v.Spec) != 0 {
			return fmt.Errorf("unexpected findings without spec")
		}
		v.Spec = []ReviewFinding{}
	default:
		return fmt.Errorf("invalid spec status")
	}
	for _, axis := range [][]ReviewFinding{v.Standards, v.Spec} {
		if len(axis) > 3 {
			return fmt.Errorf("too many review findings")
		}
		for i := range axis {
			f := &axis[i]
			f.Location = NormalizeReviewLocation(f.Location)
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

// NormalizeReviewLocation accepts checkout-relative paths from either OS.
func NormalizeReviewLocation(raw string) string {
	loc := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
	if loc == "general" {
		return loc
	}
	name, line, ok := strings.Cut(loc, ":")
	name = path.Clean(name)
	if !ok || !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\x00\r\n") {
		return ""
	}
	n, err := strconv.ParseUint(line, 10, 63)
	if err != nil || n == 0 {
		return ""
	}
	return fmt.Sprintf("%s:%d", name, n)
}
