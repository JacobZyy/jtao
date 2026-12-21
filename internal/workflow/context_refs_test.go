package workflow

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestWorkItemContextPointers(t *testing.T) {
	ctx, ws := context.Background(), t.TempDir()
	svc := NewService()
	defer svc.Close()
	refs := []ContextRef{{Ref: "t3-thread://v2/a#item=5", Kind: "thread", Label: "analysis", Summary: "result"}, {Ref: "artifact:a"}, {Ref: "file:a  b"}, {Ref: "topic:a"}}
	item, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{WorkspaceRoot: ws, Title: "Pointers", OriginTopicID: " topic-7 ", ContextRefs: refs})
	if err != nil {
		t.Fatal(err)
	}
	if item.OriginTopicID != "topic-7" || !slices.Equal(item.ContextRefs, refs) {
		t.Fatalf("metadata: %+v", item)
	}
	gate, err := svc.EvaluateDoneGate(ctx, ws, item.ID)
	if err != nil || gate.OK || gate.EvidenceRefs != 0 || !slices.Contains(gate.Reasons, "missing verification evidence") {
		t.Fatalf("gate: %+v %v", gate, err)
	}
	md := renderWorkItemMarkdown(item)
	for _, want := range []string{"origin_topic: `topic-7`", "## Context Pointers", "[thread] t3-thread://v2/a#item=5 — analysis: result", "artifact:a", "file:a  b", "topic:a"} {
		if !strings.Contains(md, want) {
			t.Errorf("missing %q in %s", want, md)
		}
	}
	db, _, err := svc.openDB(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"{}", "", `{"other":1}`, "{"} {
		if _, err := db.ExecContext(ctx, "UPDATE work_items SET metadata_json=? WHERE id=?", raw, item.ID); err != nil {
			t.Fatal(err)
		}
		legacy, err := svc.GetWorkItem(ctx, ws, item.ID)
		if err != nil || legacy == nil || legacy.OriginTopicID != "" || len(legacy.ContextRefs) != 0 {
			t.Fatalf("legacy %q: %+v %v", raw, legacy, err)
		}
	}
}

func TestContextRefUnmarshalJSON(t *testing.T) {
	var ref ContextRef
	if err := json.Unmarshal([]byte(`{"ref":"artifact:layout","kind":"design","label":"Layout","summary":"Draft"}`), &ref); err != nil || ref != (ContextRef{Ref: "artifact:layout", Kind: "design", Label: "Layout", Summary: "Draft"}) {
		t.Fatalf("object: %+v, %v", ref, err)
	}
	if err := json.Unmarshal([]byte(`"artifact:layout"`), &ref); err != nil || ref != (ContextRef{Ref: "artifact:layout"}) {
		t.Fatalf("shorthand: %+v, %v", ref, err)
	}
	for _, raw := range []string{`""`, `"free text"`, `"artifact:placeholder"`, `{"ref":"artifact:placeholder"}`, `null`, `42`, `{"ref":"file:a","label":"` + strings.Repeat("测", 121) + `"}`} {
		if err := json.Unmarshal([]byte(raw), &ref); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestNormalizeContextRefs(t *testing.T) {
	label, summary := strings.Repeat("测", 120), strings.Repeat("验", 240)
	valid := ContextRef{Ref: " file:a ", Kind: " file ", Label: " " + label, Summary: summary + " "}
	refs := slices.Repeat([]ContextRef{valid}, 20)
	got, err := normalizeContextRefs(refs)
	if err != nil || len(got) != 20 || got[0] != (ContextRef{Ref: "file:a", Kind: "file", Label: label, Summary: summary}) {
		t.Fatalf("boundary: %v %v", got, err)
	}
	for _, bad := range [][]ContextRef{append(refs, valid), {{Ref: "free text"}}, {{Ref: "artifact:placeholder"}}, {{Ref: "topic:a", Label: label + "1"}}, {{Ref: "file:a", Summary: summary + "1"}}} {
		if _, err := normalizeContextRefs(bad); err == nil {
			t.Errorf("accepted invalid refs: %v", bad)
		}
	}
}
