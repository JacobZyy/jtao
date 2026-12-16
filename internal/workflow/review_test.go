package workflow

import "testing"

func TestDualAxisVerdict(t *testing.T) {
	v := ReviewVerdict{TreeHash: "abc", Verdict: "pass", Standards: []ReviewFinding{}, Spec: nil}
	if v.Validate() == nil {
		t.Fatal("missing spec axis accepted")
	}
	v.Spec = []ReviewFinding{}
	v.Standards = []ReviewFinding{{Severity: "judgement", Location: "a:2", Evidence: "duplicate code", Fix: "extract"}}
	if err := v.Validate(); err != nil || v.Verdict != "pass" {
		t.Fatal("judgement forced veto", err)
	}
	v.Standards[0].Severity = "hard"
	if err := v.Validate(); err != nil || v.Verdict != "changes-requested" {
		t.Fatal("standards veto missing", err)
	}
	v.Standards[0].Severity = "unknown"
	if v.Validate() == nil {
		t.Fatal("unknown severity accepted")
	}
}
