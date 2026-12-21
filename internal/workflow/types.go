package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/JacobZyy/jtao/internal/verifyenv"
)

// PolicyMode controls how aggressively plans are persisted.
type PolicyMode string

const (
	PolicyAdaptive PolicyMode = "adaptive"
	PolicyStrict   PolicyMode = "strict"
)

// IsolationMode selects the workspace in which a work item executes.
type IsolationMode string

const (
	IsolationWorktree IsolationMode = "worktree"
	IsolationDirect   IsolationMode = "direct"
	IsolationReadOnly IsolationMode = "readonly"
)

// NormalizeIsolationMode validates a mode and applies the default when omitted.
func NormalizeIsolationMode(mode IsolationMode) (IsolationMode, error) {
	switch mode {
	case "":
		return IsolationWorktree, nil
	case IsolationWorktree, IsolationDirect, IsolationReadOnly:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid isolationMode %q, expected worktree, direct, or readonly", mode)
	}
}

// DeliveryMode selects how a work item's result is delivered.
type DeliveryMode string

const (
	DeliveryMergeAndPush  DeliveryMode = "merge_and_push"
	DeliveryBranchRelease DeliveryMode = "branch_release"
	DeliveryLocalOnly     DeliveryMode = "local_only"
	DeliveryReportOnly    DeliveryMode = "report_only"
)

// NormalizeDeliveryMode validates a mode and applies the default when omitted.
func NormalizeDeliveryMode(mode DeliveryMode) (DeliveryMode, error) {
	switch mode {
	case "":
		return DeliveryMergeAndPush, nil
	case DeliveryMergeAndPush, DeliveryBranchRelease, DeliveryLocalOnly, DeliveryReportOnly:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid deliveryMode %q, expected merge_and_push, branch_release, local_only, or report_only", mode)
	}
}

// DeliveryState records the delivery lifecycle separately from work item status.
// An empty value means that delivery has yet to be recorded.
type DeliveryState string

const DeliveryReleased DeliveryState = "released"

const DeliveryReadyForRelease DeliveryState = "ready_for_release"

// Disposition is the deterministic workflow classification of a turn.
type Disposition string

const (
	DispositionNoop    Disposition = "noop"
	DispositionDirect  Disposition = "direct"
	DispositionGuarded Disposition = "guarded"
	DispositionPlanned Disposition = "planned"
	DispositionBlocked Disposition = "blocked"
)

// ExecutionHost identifies which execution layer should own the turn.
type ExecutionHost string

const (
	HostSingle  ExecutionHost = "single"
	HostTeam    ExecutionHost = "team"
	HostHarness ExecutionHost = "harness"
)

// PersistenceAction decides whether a WorkItem should be created or reused.
type PersistenceAction string

const (
	PersistNone   PersistenceAction = "none"
	PersistReuse  PersistenceAction = "reuse"
	PersistCreate PersistenceAction = "create"
)

// PolicyClassifyInput feeds pure turn classification without side effects.
type PolicyClassifyInput struct {
	Message        string
	ExplicitIntent string
	PolicyMode     PolicyMode
	Client         string
	SessionID      string
	WorkItemID     string
	NewWorkItem    bool
	ActiveItem     *WorkItem
}

// PolicyDecision is the deterministic output of Policy.Classify.
type PolicyDecision struct {
	Disposition   Disposition       `json:"disposition"`
	Continuation  string            `json:"continuation"` // none | same-session-ack | explicit-resume | missing
	Persistence   PersistenceAction `json:"persistence"`
	RouteHint     string            `json:"routeHint"`
	ExecutionHost ExecutionHost     `json:"executionHost"`
	Reason        string            `json:"reason"`
	CleanedPrompt string            `json:"cleanedPrompt"`
	ActiveItemID  string            `json:"activeItemId,omitempty"`
}

// WorkItemStatus represents the lifecycle state of a WorkItem.
type WorkItemStatus string

const (
	WorkActive       WorkItemStatus = "active"
	WorkApproved     WorkItemStatus = "approved"
	WorkExecuting    WorkItemStatus = "executing"
	WorkMergePending WorkItemStatus = "merge_pending"
	WorkDone         WorkItemStatus = "done"
	WorkBlocked      WorkItemStatus = "blocked"
	WorkCancelled    WorkItemStatus = "cancelled"
)

// NodeStatus represents the lifecycle state of a single DAG node.
type NodeStatus string

const (
	NodePending NodeStatus = "pending"
	NodeActive  NodeStatus = "active"
	NodeDone    NodeStatus = "done"
	NodeBlocked NodeStatus = "blocked"
	NodeSkipped NodeStatus = "skipped"
	NodeFailed  NodeStatus = "failed"
)

// NodeKind classifies nodes in the unified Task DAG.
type NodeKind string

const (
	NodeKindTask      NodeKind = "task"
	NodeKindPhase     NodeKind = "phase"
	NodeKindReview    NodeKind = "review"
	NodeKindVerify    NodeKind = "verify"
	NodeKindMergeGate NodeKind = "merge_gate"
)

// VerifyCommandSpec defines a concrete command that must pass to verify a node.
type VerifyCommandSpec struct {
	Command          string            `json:"command"`
	Args             []string          `json:"args,omitempty"`
	Env              map[string]string `json:"env,omitempty"`
	CwdRel           string            `json:"cwdRel,omitempty"`
	ExpectedExitCode int               `json:"expectedExitCode"`
}

// NodeHandoff captures structured output from an agent finishing a node.
type NodeHandoff struct {
	TreeHash           string                    `json:"treeHash,omitempty"`
	ReviewVerdict      *ReviewVerdict            `json:"reviewVerdict,omitempty"`
	RejectedTreeHashes []string                  `json:"rejectedTreeHashes,omitempty"`
	ApprovedTreeHash   string                    `json:"approvedTreeHash,omitempty"`
	ApprovedVerdict    *ReviewVerdict            `json:"approvedVerdict,omitempty"`
	ApprovedReviews    map[string]*ReviewVerdict `json:"approvedReviews,omitempty"`
	Status             string                    `json:"status"` // pass | blocked | needs-input | fail
	Summary            string                    `json:"summary"`
	Findings           []string                  `json:"findings,omitempty"`
	Blockers           []string                  `json:"blockers,omitempty"`
	FilesTouched       []string                  `json:"filesTouched,omitempty"`
	NextSteps          []string                  `json:"nextSteps,omitempty"`
	EvidenceRefs       []string                  `json:"evidenceRefs,omitempty"`
}

// TaskNode is a single unit of work inside a WorkItem DAG.
type TaskNode struct {
	ID                string             `json:"id"`
	WorkItemID        string             `json:"workItemId"`
	NodeKind          NodeKind           `json:"nodeKind"`
	Title             string             `json:"title"`
	Objective         string             `json:"objective,omitempty"`
	Role              string             `json:"role"`
	Status            NodeStatus         `json:"status"`
	OrderIndex        int                `json:"orderIndex"`
	ParallelGroup     string             `json:"parallelGroup,omitempty"`
	CanEditFiles      bool               `json:"canEditFiles"`
	OwnedPathPrefixes []string           `json:"ownedPathPrefixes,omitempty"`
	Targets           []string           `json:"targets,omitempty"`
	Acceptance        string             `json:"acceptance,omitempty"`
	VerifySpec        *VerifyCommandSpec `json:"verifySpec,omitempty"`
	TemplateStage     string             `json:"templateStage,omitempty"`
	RetryCount        int                `json:"retryCount"`
	MaxRetries        int                `json:"maxRetries"`
	ExecutionToken    string             `json:"executionToken,omitempty"`
	Handoff           *NodeHandoff       `json:"handoff,omitempty"`
	EvidenceRefs      []string           `json:"evidenceRefs,omitempty"`
	CreatedAt         string             `json:"createdAt"`
	UpdatedAt         string             `json:"updatedAt"`
}

// TaskEdge encodes a directed dependency: FromNodeID must complete before ToNodeID.
type TaskEdge struct {
	FromNodeID string `json:"fromNodeId"`
	ToNodeID   string `json:"toNodeId"`
}

// WorkItemDependency declares an upstream WorkItem that must reach Require ("done" or "pushed")
// before this WorkItem starts execution.
type WorkItemDependency struct {
	WorkspaceRoot string `json:"workspaceRoot,omitempty"`
	WorkItemID    string `json:"workItemId"`
	Require       string `json:"require,omitempty"` // "done" (default) | "pushed"
	Reason        string `json:"reason,omitempty"`  // Concrete prerequisite rationale
}

// WorkItem is the unified top-level plan and delivery ledger.
type WorkItem struct {
	OriginTopicID     string               `json:"originTopicId,omitempty"`
	ContextRefs       []ContextRef         `json:"contextRefs,omitempty"`
	ID                string               `json:"id"`
	Title             string               `json:"title"`
	Objective         string               `json:"objective"`
	Route             string               `json:"route"`
	Blueprint         string               `json:"blueprint"`
	Status            WorkItemStatus       `json:"status"`
	IsolationMode     IsolationMode        `json:"isolationMode"`
	DeliveryMode      DeliveryMode         `json:"deliveryMode"`
	DeliveryState     DeliveryState        `json:"deliveryState,omitempty"`
	DeliveryRef       string               `json:"deliveryRef,omitempty"`
	IsActive          bool                 `json:"isActive"`
	BaselineReceiptID string               `json:"baselineReceiptId,omitempty"`
	OriginClient      string               `json:"originClient"`
	OriginSessionID   string               `json:"originSessionId,omitempty"`
	PlanMDPath        string               `json:"planMdPath,omitempty"`
	DependsOn         []WorkItemDependency `json:"dependsOn,omitempty"`
	ArchivedAt        string               `json:"archivedAt,omitempty"`
	CreatedAt         string               `json:"createdAt"`
	UpdatedAt         string               `json:"updatedAt"`
}

// ContextRef points to analysis input. It never counts as verification evidence.
type ContextRef struct {
	Ref     string `json:"ref"`
	Kind    string `json:"kind,omitempty"`
	Label   string `json:"label,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// UnmarshalJSON accepts a full context pointer or a scheme:value string.
func (r *ContextRef) UnmarshalJSON(data []byte) error {
	type plain ContextRef
	var decoded plain
	if len(data) > 0 && data[0] == '"' {
		if err := json.Unmarshal(data, &decoded.Ref); err != nil {
			return err
		}
	} else if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	refs, err := normalizeContextRefs([]ContextRef{ContextRef(decoded)})
	if err != nil {
		return err
	}
	*r = refs[0]
	return nil
}

func normalizeContextRefs(refs []ContextRef) ([]ContextRef, error) {
	if len(refs) > 20 {
		return nil, fmt.Errorf("at most 20 context refs allowed")
	}
	var out []ContextRef
	for i, r := range refs {
		r.Ref = strings.TrimSpace(r.Ref)
		if err := ValidateEvidenceRef(r.Ref); err != nil {
			return nil, fmt.Errorf("context ref %d: %w", i, err)
		}
		r.Kind = strings.TrimSpace(r.Kind)
		r.Label = strings.TrimSpace(r.Label)
		r.Summary = strings.TrimSpace(r.Summary)
		if utf8.RuneCountInString(r.Label) > 120 || utf8.RuneCountInString(r.Summary) > 240 {
			return nil, fmt.Errorf("context ref %d exceeds label (120) or summary (240) character limit", i)
		}
		out = append(out, r)
	}
	return out, nil
}

// DisplayLine renders untrusted analysis text as one list entry.
func (r ContextRef) DisplayLine(compact bool) string {
	kind := r.Kind
	if kind == "" {
		kind, _, _ = strings.Cut(r.Ref, ":")
	}
	line := "- [" + kind + "] " + r.Ref
	if !compact {
		if r.Label != "" {
			line += " — " + r.Label
		}
		if r.Summary != "" {
			line += ": " + r.Summary
		}
	}
	return strings.Map(func(ch rune) rune {
		switch ch {
		case '\r', '\n', '\u2028', '\u2029':
			return ' '
		}
		return ch
	}, line)
}

// WorkItemDetail bundles a WorkItem with its full DAG.
type WorkItemDetail struct {
	WorkItem
	Nodes []TaskNode `json:"nodes"`
	Edges []TaskEdge `json:"edges"`
}

// CreateWorkItemInput defines a new WorkItem and optional initial graph.
type CreateWorkItemInput struct {
	OriginTopicID     string
	ContextRefs       []ContextRef
	WorkspaceRoot     string
	ID                string
	Title             string
	Objective         string
	Route             string
	Blueprint         string
	DualAxisReview    bool
	IsolationMode     IsolationMode
	DeliveryMode      DeliveryMode
	BaselineReceiptID string
	BaselineSpec      *VerifyCommandSpec
	OriginClient      string
	OriginSessionID   string
	DependsOn         []WorkItemDependency
	Nodes             []TaskNode
	Edges             []TaskEdge
	SetActive         bool
	ExportMarkdown    bool
}

type ClaimNodeInput struct {
	WorkspaceRoot string
	WorkItemID    string
	NodeID        string
	ReopenBlocked bool
}

// ClaimedCommand is the host-sealed execution contract handed to an agent or scheduler.
type ClaimedCommand struct {
	ReviewFeedback       *ReviewVerdict `json:"-"`
	ReviewHistory        *NodeHandoff   `json:"-"`
	ReviewBatchRemaining int            `json:"-"`
	WorkItemID           string         `json:"workItemId"`
	Node                 TaskNode       `json:"node"`
	ExecutionToken       string         `json:"executionToken"`
}

// SubmitNodeResultInput submits evidence and outcome for a claimed node.
type SubmitNodeResultInput struct {
	AllowReviewRemediation bool `json:"-"`
	DisableInPlaceRetry    bool `json:"-"`
	WorkspaceRoot          string
	WorkItemID             string
	NodeID                 string
	ExecutionToken         string
	Status                 string // pass | blocked | needs-input | fail
	Summary                string
	ReceiptID              string
	EvidenceRefs           []string
	Handoff                *NodeHandoff
}

// AdvanceDecision classifies what the caller should do next after submitting a node result.
type AdvanceDecision string

const (
	DecisionContinue  AdvanceDecision = "continue"
	DecisionRetry     AdvanceDecision = "retry"
	DecisionBlocked   AdvanceDecision = "blocked"
	DecisionHumanGate AdvanceDecision = "human-gate"
	DecisionCompleted AdvanceDecision = "completed"
)

// AdvanceNodeResult reports the post-verification state transition.
type AdvanceNodeResult struct {
	Decision    AdvanceDecision `json:"decision"`
	WorkItemID  string          `json:"workItemId"`
	Node        TaskNode        `json:"node"`
	NextNodeIDs []string        `json:"nextNodeIds,omitempty"`
	Reason      string          `json:"reason"`
}

// DoneGateResult reports whether a WorkItem satisfies completion requirements.
type DoneGateResult struct {
	OK           bool     `json:"ok"`
	Reasons      []string `json:"reasons,omitempty"`
	NodesTotal   int      `json:"nodesTotal"`
	NodesDone    int      `json:"nodesDone"`
	EvidenceRefs int      `json:"evidenceRefs"`
}

// ExecutionReceipt is an immutable record of an actually executed local command.
type ExecutionReceipt struct {
	TreeHash      string                `json:"treeHash,omitempty"`
	ID            string                `json:"id"` // receipt:<id>
	WorkItemID    string                `json:"workItemId,omitempty"`
	NodeID        string                `json:"nodeId,omitempty"`
	RunID         string                `json:"runId,omitempty"`
	Command       string                `json:"command"`
	Args          []string              `json:"args,omitempty"`
	EnvSHA256     string                `json:"envSha256,omitempty"`
	Cwd           string                `json:"cwd"`
	ExitCode      int                   `json:"exitCode"`
	TimedOut      bool                  `json:"timedOut"`
	DurationMs    int64                 `json:"durationMs"`
	StdoutSHA256  string                `json:"stdoutSha256"`
	StderrSHA256  string                `json:"stderrSha256"`
	OutputExcerpt string                `json:"outputExcerpt,omitempty"`
	FailureKind   verifyenv.FailureKind `json:"failureKind,omitempty"`
	ArtifactRef   string                `json:"artifactRef,omitempty"`
	ExecError     string                `json:"execError,omitempty"`
	CreatedAt     string                `json:"createdAt"`
}

// ReceiptVerifyResult reports whether a receipt satisfies a VerifyCommandSpec.
type ReceiptVerifyResult struct {
	OK          bool                  `json:"ok"`
	Reason      string                `json:"reason,omitempty"`
	FailureKind verifyenv.FailureKind `json:"failureKind,omitempty"` // Only set for a matching, failed execution.
	Receipt     *ExecutionReceipt     `json:"receipt,omitempty"`
}

// BlueprintSummary describes a built-in workflow blueprint.
type BlueprintSummary struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	PhaseCount  int    `json:"phaseCount"`
}

// Service is the fixed decoupled contract of internal/workflow.
type Service interface {
	ClassifyPolicy(in PolicyClassifyInput) PolicyDecision

	CreateWorkItem(ctx context.Context, in CreateWorkItemInput) (WorkItemDetail, error)
	OpenOrCreateWorkItem(ctx context.Context, in CreateWorkItemInput) (WorkItemDetail, bool, error)
	GetWorkItem(ctx context.Context, workspaceRoot, workItemID string) (*WorkItemDetail, error)
	GetActiveWorkItem(ctx context.Context, workspaceRoot string) (*WorkItemDetail, error)
	ListWorkItems(ctx context.Context, workspaceRoot string, statuses []WorkItemStatus, limit int) ([]WorkItem, error)
	SetWorkItemStatus(ctx context.Context, workspaceRoot, workItemID string, status WorkItemStatus, force bool) (WorkItemDetail, error)
	ReplaceGraph(ctx context.Context, workspaceRoot, workItemID string, nodes []TaskNode, edges []TaskEdge) (WorkItemDetail, error)
	ExportMarkdown(ctx context.Context, workspaceRoot, workItemID string) (string, string, error)

	ListReadyNodes(ctx context.Context, workspaceRoot, workItemID string) ([]TaskNode, error)
	ClaimNodeWithInput(ctx context.Context, in ClaimNodeInput) (*ClaimedCommand, error)
	ClaimNode(ctx context.Context, workspaceRoot, workItemID, nodeID string) (*ClaimedCommand, error)
	SubmitNodeResult(ctx context.Context, in SubmitNodeResultInput) (AdvanceNodeResult, error)
	AddEvidence(ctx context.Context, workspaceRoot, workItemID, nodeID, ref string) error
	EvaluateDoneGate(ctx context.Context, workspaceRoot, workItemID string) (DoneGateResult, error)

	RecordReceipt(ctx context.Context, workspaceRoot string, r ExecutionReceipt) (ExecutionReceipt, error)
	GetReceipt(ctx context.Context, workspaceRoot, receiptID string) (*ExecutionReceipt, error)
	VerifyReceipt(ctx context.Context, workspaceRoot, receiptID string, spec VerifyCommandSpec) (ReceiptVerifyResult, error)

	ListBlueprints() ([]BlueprintSummary, error)
	ExpandBlueprint(name, objective string) ([]TaskNode, []TaskEdge, error)
}
