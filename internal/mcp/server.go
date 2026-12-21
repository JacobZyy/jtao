package jtaomcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/JacobZyy/jtao/internal/memory"
	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/verifyenv"
	"github.com/JacobZyy/jtao/internal/workflow"
)

// Config configures the jtao stdio MCP server.
type Config struct {
	DefaultWorkspace string
	Only             string // "" (all) | "memory" | "workflow" | "scheduler"
	BinaryPath       string // Optional jtao executable override for detached scheduler workers
	Memory           *memory.SQLiteService
	Workflow         *workflow.SQLiteService
}

// NewServer registers jtao's memory_*, workflow_*, and scheduler_* MCP tools on a fresh mcp.Server.
func NewServer(cfg Config) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "jtao",
		Version: "0.2.0",
	}, nil)

	only := strings.ToLower(strings.TrimSpace(cfg.Only))
	if only == "" || only == "memory" {
		registerMemoryTools(srv, cfg)
	}
	if only == "" || only == "workflow" {
		registerWorkflowTools(srv, cfg)
	}
	if only == "" || only == "workflow" || only == "scheduler" {
		registerSchedulerTools(srv, cfg)
	}
	return srv
}

// RunStdio runs the MCP server over stdin/stdout until ctx is cancelled or EOF.
func RunStdio(ctx context.Context, cfg Config) error {
	srv := NewServer(cfg)
	return srv.Run(ctx, &mcp.StdioTransport{})
}

func resolveWS(provided, fallback string) (string, error) {
	if ws := strings.TrimSpace(provided); ws != "" {
		return ws, nil
	}
	ws := strings.TrimSpace(fallback)
	if ws == "" {
		return "", fmt.Errorf("workspace_root is required")
	}
	if isNonProjectFallbackDir(ws) {
		return "", fmt.Errorf("workspace_root is required (MCP process cwd %q is not a project workspace; pass the active project's absolute workspace_root)", ws)
	}
	return ws, nil
}

func isNonProjectFallbackDir(dir string) bool {
	cleaned := filepath.Clean(dir)
	if cleaned == "/" || cleaned == "." {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if cleaned == filepath.Clean(home) {
			return true
		}
	}
	slash := filepath.ToSlash(cleaned)
	return strings.Contains(slash, "/.codex/plugins/") ||
		strings.Contains(slash, "/.gemini/config/plugins/") ||
		strings.Contains(slash, "/.gemini/antigravity/")
}

// --- Memory MCP Tools ---

type recallArgs struct {
	WorkspaceRoot string   `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	Query         string   `json:"query" jsonschema:"Search query in Chinese, English, or code identifiers"`
	Sources       []string `json:"sources,omitempty" jsonschema:"Sources to query: memo, checkpoint, event"`
	Space         string   `json:"space,omitempty" jsonschema:"Memo space (default: default)"`
	Agent         string   `json:"agent,omitempty" jsonschema:"Caller agent identity"`
	WorkItemID    string   `json:"work_item_id,omitempty" jsonschema:"Optional WorkItem ID filter"`
	Limit         int      `json:"limit,omitempty" jsonschema:"Maximum hits to return (default 8)"`
}

type recallOut struct {
	Hits []memory.RecallHit `json:"hits"`
}

type writeMemoArgs struct {
	WorkspaceRoot string   `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	Text          string   `json:"text" jsonschema:"Durable project fact or decision to record"`
	Space         string   `json:"space,omitempty" jsonschema:"Memo space (default: default)"`
	Scope         string   `json:"scope,omitempty" jsonschema:"project_shared | agent_private | agent_ephemeral"`
	Agent         string   `json:"agent,omitempty" jsonschema:"Caller agent identity"`
	WorkItemID    string   `json:"work_item_id,omitempty" jsonschema:"Associated WorkItem ID"`
	Refs          []string `json:"refs,omitempty" jsonschema:"Related file paths or references"`
	Entities      []string `json:"entities,omitempty" jsonschema:"Key technical entities for 1-hop recall"`
	EvidenceRef   string   `json:"evidence_ref,omitempty" jsonschema:"Single concrete evidence reference"`
	Confidence    string   `json:"confidence,omitempty" jsonschema:"high | medium"`
	Supersedes    []string `json:"supersedes,omitempty" jsonschema:"Older memo IDs superseded by this fact"`
	ValidAt       string   `json:"valid_at,omitempty" jsonschema:"ISO-8601 effective timestamp"`
}

type usefulArgs struct {
	WorkspaceRoot string   `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	MemoIDs       []string `json:"memo_ids" jsonschema:"Memo IDs returned by memory_recall that proved useful"`
	SessionID     string   `json:"session_id,omitempty" jsonschema:"Current session ID"`
	Agent         string   `json:"agent,omitempty" jsonschema:"Caller agent identity"`
}

type pinArgs struct {
	WorkspaceRoot string `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	Action        string `json:"action" jsonschema:"get | set | append | render"`
	Space         string `json:"space,omitempty" jsonschema:"Memo space (default: default)"`
	Content       string `json:"content,omitempty" jsonschema:"Content to set or line to append"`
	MaxChars      int    `json:"max_chars,omitempty" jsonschema:"Max characters when action=render"`
}

type checkpointArgs struct {
	WorkspaceRoot string   `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	SessionID     string   `json:"session_id,omitempty" jsonschema:"Session ID (auto-created if omitted)"`
	Agent         string   `json:"agent,omitempty" jsonschema:"Agent name (default: codex)"`
	WorkItemID    string   `json:"work_item_id,omitempty" jsonschema:"Associated WorkItem ID"`
	Status        string   `json:"status,omitempty" jsonschema:"running | blocked | done"`
	Summary       string   `json:"summary" jsonschema:"Concise checkpoint summary"`
	NextActions   []string `json:"next_actions,omitempty" jsonschema:"Concrete next actions"`
	Artifacts     []string `json:"artifacts,omitempty" jsonschema:"Related receipt or artifact refs"`
}

type sessionPackArgs struct {
	WorkspaceRoot string `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	SessionID     string `json:"session_id,omitempty" jsonschema:"Session ID to pack"`
	WorkItemID    string `json:"work_item_id,omitempty" jsonschema:"Or WorkItem ID to recall full context"`
	MaxChars      int    `json:"max_chars,omitempty" jsonschema:"Max output characters (default 4000)"`
}

type artifactReadArgs struct {
	WorkspaceRoot string `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	ArtifactRef   string `json:"artifact_ref" jsonschema:"Artifact ID (artifact:...)"`
	Offset        int64  `json:"offset,omitempty" jsonschema:"Byte offset"`
	Limit         int64  `json:"limit,omitempty" jsonschema:"Max bytes to read (default 4000)"`
}

func registerMemoryTools(srv *mcp.Server, cfg Config) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "memory_recall",
		Description: "Search project memos, checkpoints, and session events. Always returns record IDs for memory_useful or supersedes.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in recallArgs) (*mcp.CallToolResult, recallOut, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, recallOut{}, err
		}
		hits, err := cfg.Memory.RecallQuery(ctx, memory.RecallQueryInput{
			WorkspaceRoot: ws,
			Query:         in.Query,
			Sources:       in.Sources,
			Space:         in.Space,
			Agent:         in.Agent,
			WorkItemID:    in.WorkItemID,
			Limit:         in.Limit,
		})
		if err != nil {
			return nil, recallOut{}, err
		}
		return nil, recallOut{Hits: hits}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "memory_write",
		Description: "Write a durable project memo with optional 5-element metadata and supersedes links.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in writeMemoArgs) (*mcp.CallToolResult, memory.WriteMemoResult, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, memory.WriteMemoResult{}, err
		}
		res, err := cfg.Memory.WriteMemo(ctx, memory.WriteMemoInput{
			WorkspaceRoot:        ws,
			Text:                 in.Text,
			Space:                in.Space,
			Scope:                memory.Scope(in.Scope),
			Agent:                in.Agent,
			WorkItemID:           in.WorkItemID,
			Refs:                 in.Refs,
			Entities:             in.Entities,
			EvidenceRef:          in.EvidenceRef,
			Confidence:           in.Confidence,
			Supersedes:           in.Supersedes,
			ValidAt:              in.ValidAt,
			ReturnSupersedeHints: true,
			Provenance: memory.Provenance{
				ProducerType: "mcp",
				PrincipalID:  in.Agent,
			},
		})
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "memory_useful",
		Description: "Record adoption feedback for recalled memo IDs to boost future ranking.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in usefulArgs) (*mcp.CallToolResult, memory.FeedbackResult, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, memory.FeedbackResult{}, err
		}
		res, err := cfg.Memory.MarkUseful(ctx, memory.FeedbackInput{
			WorkspaceRoot: ws,
			MemoIDs:       in.MemoIDs,
			SessionID:     in.SessionID,
			Agent:         in.Agent,
		})
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "memory_pin",
		Description: "Manage pinned project rules and milestones (action: get | set | append | render).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in pinArgs) (*mcp.CallToolResult, any, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, nil, err
		}
		switch strings.ToLower(strings.TrimSpace(in.Action)) {
		case "", "get":
			entry, err := cfg.Memory.PinGet(ctx, ws, in.Space)
			return nil, entry, err
		case "set":
			entry, err := cfg.Memory.PinSet(ctx, ws, in.Space, in.Content)
			return nil, entry, err
		case "append":
			entry, err := cfg.Memory.PinAppend(ctx, ws, in.Space, in.Content)
			return nil, entry, err
		case "render":
			res, err := cfg.Memory.PinRender(ctx, ws, in.Space, in.MaxChars)
			return nil, res, err
		default:
			return nil, nil, fmt.Errorf("unsupported pin action: %q (use get|set|append|render)", in.Action)
		}
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "session_checkpoint",
		Description: "Append a structured progress checkpoint to a session (auto-ensuring the session if needed).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in checkpointArgs) (*mcp.CallToolResult, memory.Checkpoint, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, memory.Checkpoint{}, err
		}
		sess, _, err := cfg.Memory.EnsureSession(ctx, ws, in.SessionID, in.Agent, "", in.Summary, in.WorkItemID)
		if err != nil {
			return nil, memory.Checkpoint{}, err
		}
		cp, err := cfg.Memory.AddCheckpoint(ctx, ws, memory.Checkpoint{
			SessionID:   sess.ID,
			WorkItemID:  in.WorkItemID,
			Status:      in.Status,
			Summary:     in.Summary,
			NextActions: in.NextActions,
			Artifacts:   in.Artifacts,
		})
		return nil, cp, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "session_pack",
		Description: "Fetch a compact cross-session recovery pack by session_id or work_item_id.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in sessionPackArgs) (*mcp.CallToolResult, any, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, nil, err
		}
		if strings.TrimSpace(in.WorkItemID) != "" {
			res, err := cfg.Memory.RecallForWorkItem(ctx, ws, in.WorkItemID, in.MaxChars)
			return nil, res, err
		}
		if strings.TrimSpace(in.SessionID) == "" {
			latest, err := cfg.Memory.LatestSession(ctx, ws, "")
			if err != nil || latest == nil {
				return nil, nil, fmt.Errorf("no session found; provide session_id or work_item_id")
			}
			in.SessionID = latest.ID
		}
		pack, err := cfg.Memory.PackSession(ctx, ws, in.SessionID, in.MaxChars)
		return nil, pack, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "artifact_read",
		Description: "Read a paginated slice of an offloaded large tool/agent output artifact.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in artifactReadArgs) (*mcp.CallToolResult, memory.ArtifactReadResult, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, memory.ArtifactReadResult{}, err
		}
		res, err := cfg.Memory.ReadArtifact(ctx, ws, in.ArtifactRef, in.Offset, in.Limit)
		return nil, res, err
	})
}

// --- Workflow MCP Tools ---

type autoGateArgs struct {
	WorkspaceRoot  string `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	Message        string `json:"message" jsonschema:"User message or slash command"`
	ExplicitIntent string `json:"explicit_intent,omitempty" jsonschema:"Explicit intent: direct|plan|team|harness|debug|review"`
	Client         string `json:"client,omitempty" jsonschema:"Fallback client when T3CODE_THREAD_ID is unset"`
	SessionID      string `json:"session_id,omitempty" jsonschema:"Fallback session ID when T3CODE_THREAD_ID is unset"`
	WorkItemID     string `json:"work_item_id,omitempty" jsonschema:"Optional declared WorkItem ID"`
	DryRun         bool   `json:"dry_run,omitempty" jsonschema:"Classify only without persisting"`
}

type autoGateOut struct {
	Decision workflow.PolicyDecision  `json:"decision"`
	WorkItem *workflow.WorkItemDetail `json:"workItem,omitempty"`
}

type createWorkNodeArg struct {
	ID                string                      `json:"id" jsonschema:"Unique node ID within the WorkItem"`
	Title             string                      `json:"title" jsonschema:"Node title"`
	Objective         string                      `json:"objective,omitempty" jsonschema:"Detailed node objective"`
	Role              string                      `json:"role,omitempty" jsonschema:"Role (default: implementer)"`
	NodeKind          string                      `json:"node_kind,omitempty" jsonschema:"task | plan | verify | review | merge (merge is forbidden in worktree mode)"`
	CanEditFiles      *bool                       `json:"can_edit_files,omitempty" jsonschema:"Whether this node may edit repository files (default true)"`
	OwnedPathPrefixes []string                    `json:"owned_path_prefixes,omitempty" jsonschema:"Required for parallel editable nodes in Team mode (e.g. ['internal/auth/'])"`
	Acceptance        string                      `json:"acceptance,omitempty" jsonschema:"Acceptance criteria"`
	VerifySpec        *workflow.VerifyCommandSpec `json:"verify_spec,omitempty" jsonschema:"Prefer command + args + env. Pass literal arguments as an array and optional environment overrides as a string map. Avoid /bin/zsh -c and fish -c wrappers. Unquoted * and ? in their scripts are rejected."`
	DependsOn         []string                    `json:"depends_on,omitempty" jsonschema:"Upstream node IDs"`
}

type workDependencyArg struct {
	WorkspaceRoot string `json:"workspace_root,omitempty" jsonschema:"Absolute path to upstream project workspace (defaults to current workspace)"`
	WorkItemID    string `json:"work_item_id" jsonschema:"Exact upstream WorkItem ID whose code/contract this WorkItem genuinely requires (not merely the latest active WorkItem)"`
	Require       string `json:"require,omitempty" jsonschema:"done (default, completed and integrated into primary branch) | pushed (also pushed to remote)"`
	Reason        string `json:"reason,omitempty" jsonschema:"Concrete prerequisite reason (e.g. 'backend DTO contract', 'deletes shared hook', 'heavy refactor of same source file'). If the only reason is another active run or a shared test file, omit depends_on and run in parallel."`
}

type workCreateArgs struct {
	OriginTopicID   string                 `json:"origin_topic_id,omitempty" jsonschema:"Originating topic for milestone notifications"`
	ContextRefs     []workflow.ContextRef  `json:"context_refs,omitempty" jsonschema:"Up to 20 scheme:value analysis pointers (read-only inputs). Label up to 120 characters and summary up to 240."`
	DualAxisReview  bool                   `json:"dual_axis_review,omitempty" jsonschema:"Enable standards and specification review for feature, bugfix or refactor"`
	WorkspaceRoot   string                 `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	ID              string                 `json:"id,omitempty" jsonschema:"Canonical slug ID"`
	Title           string                 `json:"title" jsonschema:"WorkItem title"`
	Objective       string                 `json:"objective,omitempty" jsonschema:"WorkItem objective"`
	Blueprint       string                 `json:"blueprint,omitempty" jsonschema:"single | feature | bugfix | refactor | security"`
	IsolationMode   workflow.IsolationMode `json:"isolation_mode,omitempty" jsonschema:"worktree | direct | readonly (defaults to workspace policy)"`
	DeliveryMode    workflow.DeliveryMode  `json:"delivery_mode,omitempty" jsonschema:"Delivery defaults to workspace policy. With worktree isolation, merge_and_push integrates into the primary worktree's currently checked-out branch, tracks remote status, and enables the manual UI Push button. It NEVER automatically runs git push. local_only integrates into the primary checkout with no remote fetch or push. branch_release commits to a dedicated release branch without modifying the primary checkout. report_only is read-only."`
	OriginClient    string                 `json:"origin_client,omitempty" jsonschema:"Fallback origin client when T3CODE_THREAD_ID is unset"`
	OriginSessionID string                 `json:"origin_session_id,omitempty" jsonschema:"Fallback origin session ID when T3CODE_THREAD_ID is unset"`
	DependsOn       []workDependencyArg    `json:"depends_on,omitempty" jsonschema:"Optional upstream WorkItem dependencies. Only set for genuine code/contract prerequisites (cross-repo contract, shared abstraction/removal prerequisite, or heavy refactor of the same source file). Do NOT chain unrelated same-repo WorkItems just because another run is active or touches a shared test file — Solo/Team runs use isolated git worktrees and AI merge integration by default. When serializing on a specific source file, depend on the exact WorkItem modifying that file rather than tail-chaining onto the latest active WorkItem."`
	Nodes           []createWorkNodeArg    `json:"nodes,omitempty" jsonschema:"Custom DAG nodes (overrides blueprint). In worktree mode omit node_kind=merge because jtao automatically appends integrate (merge_gate)."`
	SetActive       bool                   `json:"set_active,omitempty" jsonschema:"Mark as workspace active WorkItem"`
	ExportMarkdown  bool                   `json:"export_markdown,omitempty" jsonschema:"Also project .jtao/workflow/plans/<date>-<id>.md"`
}

type workStatusArgs struct {
	WorkspaceRoot string `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace (optional when work_item_id is given; auto-resolved across registered workspaces)"`
	WorkItemID    string `json:"work_item_id,omitempty" jsonschema:"WorkItem ID (defaults to active WorkItem)"`
}

type workStatusOut struct {
	WorkspaceRoot string                   `json:"workspaceRoot,omitempty"`
	WorkItem      *workflow.WorkItemDetail `json:"workItem,omitempty"`
	ReadyNodes    []workflow.TaskNode      `json:"readyNodes,omitempty"`
	DoneGate      *workflow.DoneGateResult `json:"doneGate,omitempty"`
}

type nodeClaimArgs struct {
	ReopenBlocked bool   `json:"reopen_blocked,omitempty" jsonschema:"Allow claiming a blocked node with satisfied dependencies. Normal submission checks still apply."`
	WorkspaceRoot string `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	WorkItemID    string `json:"work_item_id,omitempty" jsonschema:"WorkItem ID (defaults to active)"`
	NodeID        string `json:"node_id,omitempty" jsonschema:"Optional specific ready node ID"`
}

type nodeSubmitArgs struct {
	WorkspaceRoot  string   `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	WorkItemID     string   `json:"work_item_id" jsonschema:"WorkItem ID"`
	NodeID         string   `json:"node_id" jsonschema:"Node ID"`
	ExecutionToken string   `json:"execution_token" jsonschema:"One-time execution token from workflow_node_claim"`
	Status         string   `json:"status,omitempty" jsonschema:"pass | blocked | needs-input | fail"`
	Summary        string   `json:"summary" jsonschema:"Outcome summary"`
	ReceiptID      string   `json:"receipt_id,omitempty" jsonschema:"Real receipt:<id> from workflow_receipt_run"`
	EvidenceRefs   []string `json:"evidence_refs,omitempty" jsonschema:"Concrete scheme:value evidence references"`
}

type receiptRunArgs struct {
	WorkspaceRoot string            `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	WorkItemID    string            `json:"work_item_id,omitempty" jsonschema:"Associated WorkItem ID"`
	NodeID        string            `json:"node_id,omitempty" jsonschema:"Associated Node ID"`
	Command       string            `json:"command" jsonschema:"Executable to run (e.g. go, npm, pytest)"`
	Args          []string          `json:"args,omitempty" jsonschema:"Command arguments"`
	Env           map[string]string `json:"env,omitempty" jsonschema:"Explicit environment overrides matching verify_spec.env exactly. Inherited variables need not be supplied."`
	CwdRel        string            `json:"cwd_rel,omitempty" jsonschema:"Optional relative subdirectory inside workspace"`
}

// MCP validates arguments before ContextRef.UnmarshalJSON runs.
func workCreateSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[workCreateArgs](nil)
	if err != nil {
		panic(err)
	}
	refs := schema.Properties["context_refs"]
	refs.Items = &jsonschema.Schema{AnyOf: []*jsonschema.Schema{refs.Items, {Type: "string"}}}
	return schema
}

func registerWorkflowTools(srv *mcp.Server, cfg Config) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "workflow_auto_gate",
		Description: "Run deterministic workflow policy classification and optionally open or create the active WorkItem.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in autoGateArgs) (*mcp.CallToolResult, autoGateOut, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, autoGateOut{}, err
		}
		activeDetail, err := cfg.Workflow.GetActiveWorkItem(ctx, ws)
		if err != nil {
			return nil, autoGateOut{}, err
		}
		var active *workflow.WorkItem
		if activeDetail != nil {
			active = &activeDetail.WorkItem
		}
		originClient, originSession := resolveOriginSession(in.Client, in.SessionID)
		decision := cfg.Workflow.ClassifyPolicy(workflow.PolicyClassifyInput{
			Message:        in.Message,
			ExplicitIntent: in.ExplicitIntent,
			Client:         originClient,
			SessionID:      originSession,
			WorkItemID:     in.WorkItemID,
			ActiveItem:     active,
		})
		out := autoGateOut{Decision: decision}
		if in.DryRun {
			return nil, out, nil
		}
		if decision.Persistence == workflow.PersistReuse && activeDetail != nil {
			out.WorkItem = activeDetail
		} else if decision.Persistence == workflow.PersistCreate {
			created, err := cfg.Workflow.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
				WorkspaceRoot:   ws,
				ID:              in.WorkItemID,
				Title:           decision.CleanedPrompt,
				Objective:       decision.CleanedPrompt,
				Route:           decision.RouteHint,
				OriginClient:    originClient,
				OriginSessionID: originSession,
				SetActive:       true,
				ExportMarkdown:  true,
			})
			if err != nil {
				return nil, out, err
			}
			out.WorkItem = &created
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "workflow_work_create",
		InputSchema: workCreateSchema(),
		Description: "Create a WorkItem with either a built-in blueprint or custom dependency-validated Task DAG. " +
			"In worktree mode do not add custom node_kind=merge nodes. jtao automatically appends integrate (merge_gate). " +
			"Independent same-repo WorkItems can run in parallel via isolated git worktrees. Only declare depends_on for genuine code/contract prerequisites. " +
			"Prefer verify_spec command + args + env (executable, literal argument array, optional string map). Never wrap wildcard arguments in /bin/zsh -c or fish -c just to set variables. " +
			"If the target repository has a project-level Stop Hook, avoid duplicate lint and full unit-test verify_spec commands on task nodes. " +
			"When a repository-wide gate is required, put it in a single final verify node.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in workCreateArgs) (*mcp.CallToolResult, workflow.WorkItemDetail, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, workflow.WorkItemDetail{}, err
		}
		policy, err := scheduler.ResolveWorkspacePolicy(ws, scheduler.WorkspacePolicy{
			IsolationMode: in.IsolationMode,
			DeliveryMode:  in.DeliveryMode,
		})
		if err != nil {
			return nil, workflow.WorkItemDetail{}, err
		}
		var nodes []workflow.TaskNode
		var edges []workflow.TaskEdge
		for idx, n := range in.Nodes {
			canEdit := true
			if n.CanEditFiles != nil {
				canEdit = *n.CanEditFiles
			}
			nodes = append(nodes, workflow.TaskNode{
				ID:                n.ID,
				NodeKind:          workflow.NodeKind(n.NodeKind),
				Title:             n.Title,
				Objective:         n.Objective,
				Role:              n.Role,
				OrderIndex:        idx + 1,
				CanEditFiles:      canEdit,
				OwnedPathPrefixes: n.OwnedPathPrefixes,
				Acceptance:        n.Acceptance,
				VerifySpec:        n.VerifySpec,
				MaxRetries:        2,
			})
			for _, dep := range n.DependsOn {
				edges = append(edges, workflow.TaskEdge{FromNodeID: dep, ToNodeID: n.ID})
			}
		}
		var deps []workflow.WorkItemDependency
		for _, dep := range in.DependsOn {
			deps = append(deps, workflow.WorkItemDependency{
				WorkspaceRoot: dep.WorkspaceRoot,
				WorkItemID:    dep.WorkItemID,
				Require:       dep.Require,
				Reason:        dep.Reason,
			})
		}
		originClient, originSession := resolveOriginSession(in.OriginClient, in.OriginSessionID)
		detail, err := cfg.Workflow.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
			WorkspaceRoot:   ws,
			ID:              in.ID,
			Title:           in.Title,
			Objective:       in.Objective,
			Blueprint:       in.Blueprint,
			DualAxisReview:  in.DualAxisReview,
			IsolationMode:   policy.IsolationMode,
			DeliveryMode:    policy.DeliveryMode,
			OriginClient:    originClient,
			OriginSessionID: originSession,
			OriginTopicID:   in.OriginTopicID,
			ContextRefs:     in.ContextRefs,
			DependsOn:       deps,
			Nodes:           nodes,
			Edges:           edges,
			SetActive:       in.SetActive,
			ExportMarkdown:  in.ExportMarkdown,
		})
		return nil, detail, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "workflow_status",
		Description: "Inspect a WorkItem's task DAG, ready nodes, and DoneGate status. When work_item_id is given without a matching workspace_root, automatically searches registered workspaces.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in workStatusArgs) (*mcp.CallToolResult, workStatusOut, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil && strings.TrimSpace(in.WorkItemID) == "" {
			return nil, workStatusOut{}, err
		}
		if strings.TrimSpace(in.WorkItemID) != "" {
			if resolved, findErr := cfg.Workflow.FindWorkspaceForWorkItem(ctx, ws, in.WorkItemID); findErr == nil && resolved != "" {
				ws = resolved
			}
		}
		if strings.TrimSpace(ws) == "" {
			return nil, workStatusOut{}, fmt.Errorf("workspace_root is required when work_item_id cannot be resolved")
		}
		var detail *workflow.WorkItemDetail
		if strings.TrimSpace(in.WorkItemID) != "" {
			detail, err = cfg.Workflow.GetWorkItem(ctx, ws, in.WorkItemID)
		} else {
			detail, err = cfg.Workflow.GetActiveWorkItem(ctx, ws)
		}
		if err != nil || detail == nil {
			return nil, workStatusOut{}, err
		}
		ready, _ := cfg.Workflow.ListReadyNodes(ctx, ws, detail.ID)
		gate, _ := cfg.Workflow.EvaluateDoneGate(ctx, ws, detail.ID)
		return nil, workStatusOut{WorkspaceRoot: ws, WorkItem: detail, ReadyNodes: ready, DoneGate: &gate}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "workflow_node_claim",
		Description: "Claim the next ready node in a WorkItem and issue its one-time execution_token.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in nodeClaimArgs) (*mcp.CallToolResult, *workflow.ClaimedCommand, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, nil, err
		}
		wiID := strings.TrimSpace(in.WorkItemID)
		if wiID == "" {
			active, err := cfg.Workflow.GetActiveWorkItem(ctx, ws)
			if err != nil || active == nil {
				return nil, nil, fmt.Errorf("no active work item found")
			}
			wiID = active.ID
		}
		claimed, err := cfg.Workflow.ClaimNodeWithInput(ctx, workflow.ClaimNodeInput{
			WorkspaceRoot: ws, WorkItemID: wiID, NodeID: in.NodeID, ReopenBlocked: in.ReopenBlocked,
		})
		return nil, claimed, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "workflow_node_submit",
		Description: "Submit node completion/failure with execution_token and real receipt/evidence references to advance the DAG.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in nodeSubmitArgs) (*mcp.CallToolResult, workflow.AdvanceNodeResult, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, workflow.AdvanceNodeResult{}, err
		}
		res, err := cfg.Workflow.SubmitNodeResult(ctx, workflow.SubmitNodeResultInput{
			WorkspaceRoot:  ws,
			WorkItemID:     in.WorkItemID,
			NodeID:         in.NodeID,
			ExecutionToken: in.ExecutionToken,
			Status:         in.Status,
			Summary:        in.Summary,
			ReceiptID:      in.ReceiptID,
			EvidenceRefs:   in.EvidenceRefs,
			Handoff: &workflow.NodeHandoff{
				Status:       in.Status,
				Summary:      in.Summary,
				EvidenceRefs: in.EvidenceRefs,
			},
		})
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "workflow_receipt_run",
		Description: "Execute a real verification command in the workspace and persist a tamper-evident receipt:<id>.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in receiptRunArgs) (*mcp.CallToolResult, runner.ReceiptExecOutput, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, runner.ReceiptExecOutput{}, err
		}
		env, err := verifyenv.Entries(in.Env)
		if err != nil {
			return nil, runner.ReceiptExecOutput{}, err
		}
		cwd := ws
		if rel := strings.TrimSpace(in.CwdRel); rel != "" {
			cwd = filepath.Join(ws, rel)
		}
		exec := runner.ReceiptExecutor{
			Sink: func(rctx context.Context, root string, rec runner.ReceiptRecord) (string, error) {
				stored, err := cfg.Workflow.RecordReceipt(rctx, root, workflow.ExecutionReceipt{
					TreeHash:      rec.TreeHash,
					WorkItemID:    rec.WorkItemID,
					NodeID:        rec.NodeID,
					RunID:         rec.RunID,
					Command:       rec.Command,
					Args:          rec.Args,
					EnvSHA256:     rec.EnvSHA256,
					Cwd:           rec.Cwd,
					ExitCode:      rec.ExitCode,
					TimedOut:      rec.TimedOut,
					DurationMs:    rec.DurationMs,
					StdoutSHA256:  rec.StdoutSHA256,
					StderrSHA256:  rec.StderrSHA256,
					OutputExcerpt: rec.OutputExcerpt,
					FailureKind:   rec.FailureKind,
					ArtifactRef:   rec.ArtifactRef,
					ExecError:     rec.ExecError,
				})
				if err != nil {
					return "", err
				}
				return stored.ID, nil
			},
		}
		if cfg.Memory != nil {
			exec.Offload = func(octx context.Context, root, sessID, wiID, tool, content string) (string, error) {
				art, err := cfg.Memory.StoreArtifact(octx, root, sessID, wiID, tool, content)
				return art.ID, err
			}
		}
		out, err := exec.RunAndRecord(ctx, runner.ReceiptExecInput{
			WorkspaceRoot: ws,
			ExecutionCwd:  cwd,
			WorkItemID:    in.WorkItemID,
			NodeID:        in.NodeID,
			Command:       in.Command,
			Args:          in.Args,
			Env:           env,
		})
		return nil, out, err
	})
}

// --- Scheduler MCP Tools (Non-Blocking Detached Background Orchestration) ---

type soloStartArgs struct {
	WorkspaceRoot      string                 `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	WorkItemID         string                 `json:"work_item_id,omitempty" jsonschema:"WorkItem ID (defaults to active WorkItem)"`
	Provider           string                 `json:"provider,omitempty" jsonschema:"Agent CLI provider: codex (default) | claude"`
	IsolationMode      workflow.IsolationMode `json:"isolation_mode,omitempty" jsonschema:"worktree | direct | readonly (defaults to WorkItem policy)"`
	DeliveryMode       workflow.DeliveryMode  `json:"delivery_mode,omitempty" jsonschema:"Delivery defaults to WorkItem policy. With worktree isolation, merge_and_push integrates into the primary worktree's currently checked-out branch, tracks remote status, and enables the manual UI Push button. It NEVER automatically runs git push. local_only integrates into the primary checkout with no remote fetch or push. branch_release commits to a dedicated release branch without modifying the primary checkout. report_only is read-only."`
	UseWorktree        *bool                  `json:"use_worktree,omitempty" jsonschema:"Legacy isolation option: true selects worktree, false selects direct"`
	IgnoreDependencies bool                   `json:"ignore_dependencies,omitempty" jsonschema:"Bypass upstream WorkItem dependency waiting and start immediately"`
	IgnoreConcurrency  bool                   `json:"ignore_concurrency,omitempty" jsonschema:"Bypass global/per-workspace execution concurrency limits"`
	BaseRef            string                 `json:"base_ref,omitempty" jsonschema:"This Git ref sets only the starting commit of the isolated worktree (default: HEAD). merge_and_push and local_only still integrate into primary HEAD on the currently checked-out branch."`
	MaxIterations      int                    `json:"max_iterations,omitempty" jsonschema:"Maximum Solo iterations (default: 20)"`
	TimeoutSec         int                    `json:"timeout_sec,omitempty" jsonschema:"Per-turn timeout in seconds (default: 1800)"`
	Unattended         bool                   `json:"unattended,omitempty" jsonschema:"Enable unattended pacing gate (quota/cadence/quiet/safe-bypass)"`
	Quota              int                    `json:"quota,omitempty" jsonschema:"Max material turns per rolling quota window (0 = unlimited)"`
	QuotaWindowMin     int                    `json:"quota_window_min,omitempty" jsonschema:"Rolling quota window in minutes (default: 60)"`
	CadenceBaseSec     int                    `json:"cadence_base_sec,omitempty" jsonschema:"Base backoff seconds for monitor_wait cadence"`
	CadenceMaxSec      int                    `json:"cadence_max_sec,omitempty" jsonschema:"Max backoff seconds for monitor_wait cadence"`
	QuietThreshold     int                    `json:"quiet_threshold,omitempty" jsonschema:"Consecutive noop turns before quiet stop"`
	SafeBypass         *bool                  `json:"safe_bypass,omitempty" jsonschema:"Grant one read-only probe turn before human-gate stop when unattended"`
}

type teamStartArgs struct {
	WorkspaceRoot     string `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	WorkItemID        string `json:"work_item_id,omitempty" jsonschema:"WorkItem ID (defaults to active WorkItem)"`
	Provider          string `json:"provider,omitempty" jsonschema:"Agent CLI provider: codex (default) | claude"`
	Concurrency       int    `json:"concurrency,omitempty" jsonschema:"Max concurrent agent nodes (default: 3)"`
	IgnoreConcurrency bool   `json:"ignore_concurrency,omitempty" jsonschema:"Bypass global/per-workspace execution concurrency limits"`
	UseWorktree       bool   `json:"use_worktree,omitempty" jsonschema:"Isolate editable nodes in dedicated git worktrees"`
	BaseRef           string `json:"base_ref,omitempty" jsonschema:"When use_worktree is true, this Git ref sets only the starting commit of each worktree (default: HEAD). merge_and_push and local_only still integrate into primary HEAD on the currently checked-out branch."`
	Snapshot          bool   `json:"snapshot,omitempty" jsonschema:"Capture pre-mutation git snapshot before editable nodes"`
	TimeoutSec        int    `json:"timeout_sec,omitempty" jsonschema:"Per-node timeout in seconds (default: 900)"`
}

type schedulerStatusArgs struct {
	WorkspaceRoot string `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	RunID         string `json:"run_id,omitempty" jsonschema:"Specific Run ID (defaults to latest run)"`
	WorkItemID    string `json:"work_item_id,omitempty" jsonschema:"Filter latest run by WorkItem ID"`
}

type schedulerStatusOut struct {
	Found         bool                   `json:"found"`
	WorkspaceRoot string                 `json:"workspaceRoot,omitempty"`
	Snapshot      *scheduler.RunSnapshot `json:"snapshot,omitempty"`
}

type schedulerStopArgs struct {
	WorkspaceRoot string `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	RunID         string `json:"run_id,omitempty" jsonschema:"Run ID to stop (defaults to latest run)"`
	WorkItemID    string `json:"work_item_id,omitempty" jsonschema:"WorkItem ID to resolve latest run"`
	Reason        string `json:"reason,omitempty" jsonschema:"Human-readable stop reason"`
	Immediate     bool   `json:"immediate,omitempty" jsonschema:"Send SIGTERM immediately instead of waiting for next turn boundary"`
}

type schedulerResumeArgs struct {
	WorkspaceRoot      string `json:"workspace_root,omitempty" jsonschema:"Absolute path to project workspace"`
	RunID              string `json:"run_id,omitempty" jsonschema:"Run ID to resume or retry-blocked (defaults to latest run)"`
	WorkItemID         string `json:"work_item_id,omitempty" jsonschema:"WorkItem ID to resolve latest run"`
	Provider           string `json:"provider,omitempty" jsonschema:"Optional provider override (codex | claude)"`
	MaxIterations      int    `json:"max_iterations,omitempty" jsonschema:"Solo only: optional updated max iterations"`
	Unattended         bool   `json:"unattended,omitempty" jsonschema:"Solo only: enable unattended pacing gate"`
	Concurrency        int    `json:"concurrency,omitempty" jsonschema:"Team only: max concurrent agent nodes"`
	UseWorktree        bool   `json:"use_worktree,omitempty" jsonschema:"Team only: isolate editable nodes in worktrees"`
	IgnoreDependencies bool   `json:"ignore_dependencies,omitempty" jsonschema:"Solo only: bypass upstream WorkItem dependency waiting and start immediately"`
	IgnoreConcurrency  bool   `json:"ignore_concurrency,omitempty" jsonschema:"Bypass global/per-workspace execution concurrency limits"`
	Force              bool   `json:"force,omitempty" jsonschema:"Team only: override repeated-block instability guard"`
}

func registerSchedulerTools(srv *mcp.Server, cfg Config) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "scheduler_solo_start",
		Description: "Launch a detached Solo loop using the WorkItem's isolation and delivery policies or supplied overrides. Returns runId, pid, and logPath.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in soloStartArgs) (*mcp.CallToolResult, scheduler.BackgroundStartResult, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, scheduler.BackgroundStartResult{}, err
		}
		useWT := false
		disableWT := false
		if in.UseWorktree != nil {
			if *in.UseWorktree {
				useWT = true
			} else {
				disableWT = true
			}
		}
		res, err := scheduler.StartBackgroundSolo(ctx, cfg.Workflow, scheduler.BackgroundSoloInput{
			WorkspaceRoot:      ws,
			WorkItemID:         in.WorkItemID,
			Provider:           in.Provider,
			IsolationMode:      in.IsolationMode,
			DeliveryMode:       in.DeliveryMode,
			UseWorktree:        useWT,
			DisableWorktree:    disableWT,
			IgnoreDependencies: in.IgnoreDependencies,
			IgnoreConcurrency:  in.IgnoreConcurrency,
			BaseRef:            in.BaseRef,
			MaxIterations:      in.MaxIterations,
			TimeoutSec:         in.TimeoutSec,
			Unattended:         in.Unattended,
			Quota:              in.Quota,
			QuotaWindowMin:     in.QuotaWindowMin,
			CadenceBaseSec:     in.CadenceBaseSec,
			CadenceMaxSec:      in.CadenceMaxSec,
			QuietThreshold:     in.QuietThreshold,
			SafeBypass:         in.SafeBypass,
			BinaryPath:         cfg.BinaryPath,
		})
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "scheduler_team_start",
		Description: "Launch a detached background Team DAG run with ownership checks and Merge Gate, returning immediately with runId, pid, and logPath.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in teamStartArgs) (*mcp.CallToolResult, scheduler.BackgroundStartResult, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, scheduler.BackgroundStartResult{}, err
		}
		res, err := scheduler.StartBackgroundTeam(ctx, cfg.Workflow, scheduler.BackgroundTeamInput{
			WorkspaceRoot:     ws,
			WorkItemID:        in.WorkItemID,
			Provider:          in.Provider,
			Concurrency:       in.Concurrency,
			IgnoreConcurrency: in.IgnoreConcurrency,
			UseWorktree:       in.UseWorktree,
			BaseRef:           in.BaseRef,
			Snapshot:          in.Snapshot,
			TimeoutSec:        in.TimeoutSec,
			BinaryPath:        cfg.BinaryPath,
		})
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "scheduler_status",
		Description: "Inspect a background Solo or Team run's progress, live worker process liveness, DAG nodes, DoneGate, and recent log output. Automatically searches registered workspaces when work_item_id is given.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in schedulerStatusArgs) (*mcp.CallToolResult, schedulerStatusOut, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil && strings.TrimSpace(in.WorkItemID) == "" {
			return nil, schedulerStatusOut{}, err
		}
		if strings.TrimSpace(in.WorkItemID) != "" {
			if resolved, findErr := cfg.Workflow.FindWorkspaceForWorkItem(ctx, ws, in.WorkItemID); findErr == nil && resolved != "" {
				ws = resolved
			}
		}
		if strings.TrimSpace(ws) == "" {
			return nil, schedulerStatusOut{}, fmt.Errorf("workspace_root is required when work_item_id cannot be resolved")
		}
		snap, err := scheduler.InspectRun(ctx, cfg.Workflow, ws, in.RunID, in.WorkItemID)
		if err != nil {
			return nil, schedulerStatusOut{}, err
		}
		if snap == nil {
			return nil, schedulerStatusOut{Found: false, WorkspaceRoot: ws}, nil
		}
		return nil, schedulerStatusOut{Found: true, WorkspaceRoot: ws, Snapshot: snap}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "scheduler_stop",
		Description: "Stop a running background Solo or Team run cleanly (graceful at next boundary, or immediate SIGTERM).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in schedulerStopArgs) (*mcp.CallToolResult, *scheduler.StopRunResult, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, nil, err
		}
		res, err := scheduler.RequestStop(ctx, cfg.Workflow, ws, in.RunID, in.WorkItemID, in.Reason, in.Immediate)
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "scheduler_resume",
		Description: "Resume a stopped/blocked/crashed Solo run or retry blocked nodes of a Team run in the background.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in schedulerResumeArgs) (*mcp.CallToolResult, scheduler.BackgroundStartResult, error) {
		ws, err := resolveWS(in.WorkspaceRoot, cfg.DefaultWorkspace)
		if err != nil {
			return nil, scheduler.BackgroundStartResult{}, err
		}
		res, err := scheduler.ResumeBackgroundRun(ctx, cfg.Workflow, scheduler.BackgroundResumeInput{
			WorkspaceRoot:      ws,
			RunID:              in.RunID,
			WorkItemID:         in.WorkItemID,
			Provider:           in.Provider,
			MaxIterations:      in.MaxIterations,
			Unattended:         in.Unattended,
			Concurrency:        in.Concurrency,
			UseWorktree:        in.UseWorktree,
			IgnoreDependencies: in.IgnoreDependencies,
			IgnoreConcurrency:  in.IgnoreConcurrency,
			Force:              in.Force,
			BinaryPath:         cfg.BinaryPath,
		})
		return nil, res, err
	})
}

func resolveOriginSession(client, sessionID string) (string, string) {
	if threadID := strings.TrimSpace(os.Getenv("T3CODE_THREAD_ID")); threadID != "" {
		return "t3code", threadID
	}
	c := strings.TrimSpace(client)
	s := strings.TrimSpace(sessionID)
	if s == "" {
		for _, envKey := range []string{"ANTIGRAVITY_CONVERSATION_ID", "GEMINI_CONVERSATION_ID", "CODEX_THREAD_ID", "CLAUDE_SESSION_ID"} {
			if val := strings.TrimSpace(os.Getenv(envKey)); val != "" {
				s = val
				if c == "" {
					switch envKey {
					case "ANTIGRAVITY_CONVERSATION_ID":
						c = "antigravity"
					case "GEMINI_CONVERSATION_ID":
						c = "gemini"
					case "CODEX_THREAD_ID":
						c = "codex"
					case "CLAUDE_SESSION_ID":
						c = "claude"
					}
				}
				break
			}
		}
	}
	if c == "" {
		c = "mcp"
	}
	return c, s
}
