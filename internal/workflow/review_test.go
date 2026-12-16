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

func TestReviewSpecAndLocations(t *testing.T) {
	v := ReviewVerdict{TreeHash: "abc", Standards: []ReviewFinding{}, SpecStatus: "missing", Verdict: "pass"}
	if err := v.Validate(); err != nil || v.Spec == nil {
		t.Fatalf("missing spec: %+v %v", v, err)
	}
	f := ReviewFinding{Location: ` ./src\file.go:03 `, Evidence: "failure", Severity: "hard", Fix: "repair"}
	v.Spec = []ReviewFinding{f}
	if v.Validate() == nil {
		t.Fatal("findings accepted without spec")
	}
	v.SpecStatus = "unknown"
	if v.Validate() == nil {
		t.Fatal("unknown status accepted")
	}
	v.SpecStatus = "available"
	if err := v.Validate(); err != nil || v.Spec[0].Location != "src/file.go:3" || v.Verdict != "changes-requested" {
		t.Fatal(v, err)
	}
	v.Spec = []ReviewFinding{f, f, f, f}
	if v.Validate() == nil {
		t.Fatal("unbounded findings")
	}
	for _, bad := range []string{"../a:1", "/a:1", "a:0", "a:-1", "a", "a:1:2", `C:\a:1`, "a/../../b:1"} {
		if NormalizeReviewLocation(bad) != "" {
			t.Errorf("accepted %q", bad)
		}
	}
	if NormalizeReviewLocation("general") != "general" {
		t.Fatal("general rejected")
	}
}

func TestBlueprintReviewAcceptance(t *testing.T) {
	nodes, _, err := NewService().expandBlueprint("feature", "deliver payments", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if n.NodeKind == NodeKindReview {
			if n.Acceptance != "deliver payments" {
				t.Fatal(n.Acceptance)
			}
			return
		}
	}
	t.Fatal("missing reviewer")
}
