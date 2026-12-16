package scheduler

import (
	"testing"

	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestEditableParallelOwnership(t *testing.T) {
	d := workflow.WorkItemDetail{Nodes: []workflow.TaskNode{
		{ID: "b", CanEditFiles: true}, {ID: "review"}, {ID: "a", CanEditFiles: true},
	}}
	if AssertEditableParallelOwnership(d) == nil {
		t.Fatal("unscoped parallel writers")
	}
	d.Edges = []workflow.TaskEdge{{FromNodeID: "a", ToNodeID: "review"}, {FromNodeID: "review", ToNodeID: "b"}}
	if err := AssertEditableParallelOwnership(d); err != nil {
		t.Fatal(err)
	}
	d.Edges = d.Edges[:1]
	d.Nodes[0].OwnedPathPrefixes = []string{"apps/web/"}
	if AssertEditableParallelOwnership(d) == nil {
		t.Fatal("one unscoped writer")
	}
	d.Nodes[2].OwnedPathPrefixes = []string{"packages/", "./apps/"}
	if AssertEditableParallelOwnership(d) == nil {
		t.Fatal("nested ownership")
	}
	d.Nodes[2].OwnedPathPrefixes = []string{"apps/web-api"}
	if err := AssertEditableParallelOwnership(d); err != nil {
		t.Fatal(err)
	}
}
