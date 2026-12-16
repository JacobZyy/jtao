package ui

import (
	"encoding/json"
	"github.com/JacobZyy/jtao/internal/workflow"
	"testing"
)

// items[].reviewVerdict?: "pass" | "changes-requested"
// items[].standardsSummary?: {hard: number, judgement: number, checkStatus?: NodeStatus}
func TestOverviewQualityJSON(t *testing.T) {
	var item WorkItemProgress
	check := func(nodes []workflow.TaskNode, summary, verdict string) {
		t.Helper()
		item.StandardsSummary, item.ReviewVerdict = qualityBadges(nodes)
		raw, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		var obj map[string]json.RawMessage
		if err = json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		if string(obj["standardsSummary"]) != summary || string(obj["reviewVerdict"]) != verdict {
			t.Fatal(string(raw))
		}
	}
	check(nil, "", "")
	review := &workflow.ReviewVerdict{TreeHash: "abc", Verdict: "changes-requested", Standards: []workflow.ReviewFinding{{Severity: "hard", Evidence: "dup", Location: "a.go:1", Fix: "extract"}}, Spec: []workflow.ReviewFinding{}}
	check([]workflow.TaskNode{{NodeKind: workflow.NodeKindReview, Handoff: &workflow.NodeHandoff{ReviewVerdict: review}}, {Status: workflow.NodeDone, VerifySpec: &workflow.VerifyCommandSpec{Command: "jtao", Args: []string{"standards", "check"}}}}, `{"hard":1,"judgement":0,"checkStatus":"done"}`, `"changes-requested"`)
}
