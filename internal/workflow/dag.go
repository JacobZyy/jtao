package workflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/JacobZyy/jtao/internal/verifyenv"
)

var (
	unsafeWorkItemChars = regexp.MustCompile(`[/\\:*?"<>|\x00-\x1f]`)
	slugNonAlnum        = regexp.MustCompile(`[^a-z0-9\p{Han}]+`)
	placeholderRefRegex = regexp.MustCompile(`(?i)artifact-or-command-ref|placeholder|真实存在|\btodo\b|\btbd\b`)
	validRefSchemeRegex = regexp.MustCompile(`^[a-z][a-z0-9+.-]*:.+$`)
)

// CanonicalWorkItemID validates and normalizes a work item ID (fail-closed against path traversal).
func CanonicalWorkItemID(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("work item id must not be empty")
	}
	if strings.Contains(trimmed, "..") || unsafeWorkItemChars.MatchString(trimmed) {
		return "", fmt.Errorf("unsafe work item id: %q", raw)
	}
	slug := slugify(trimmed)
	if slug == "" {
		return "", fmt.Errorf("work item id has no usable characters: %q", raw)
	}
	if len([]rune(slug)) > 80 {
		return "", fmt.Errorf("work item id too long (max 80 chars): %q", raw)
	}
	return slug, nil
}

// CanonicalizeWorkItemID is the non-throwing normalizer used for policy comparisons.
func CanonicalizeWorkItemID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	return slugify(trimmed)
}

func slugify(text string) string {
	lower := strings.ToLower(strings.TrimSpace(text))
	replaced := slugNonAlnum.ReplaceAllString(lower, "-")
	trimmed := strings.Trim(replaced, "-")
	runes := []rune(trimmed)
	if len(runes) > 64 {
		trimmed = strings.Trim(string(runes[:64]), "-")
	}
	return trimmed
}

func validateVerifySpec(spec *VerifyCommandSpec) error {
	if spec == nil {
		return nil
	}
	if _, err := verifyenv.Entries(spec.Env); err != nil {
		return err
	}

	// zsh and fish can abort on unmatched patterns before the verifier runs.
	// Inspect only the shell's command string, never literal argv or env values.
	shell := filepath.Base(strings.TrimSpace(spec.Command))
	if shell != "zsh" && shell != "fish" {
		return nil
	}
	// zsh takes its script after all options. fish accepts multiple -c
	// options, each with a separate or attached command string.
	zshCommand := false
	for i := 0; i < len(spec.Args); i++ {
		arg := spec.Args[i]
		var script string
		switch {
		case shell == "zsh" && (arg == "-o" || arg == "+o"):
			i++ // option name
			continue
		case arg == "--" || !strings.HasPrefix(arg, "-"):
			if arg == "--" {
				i++
			}
			if !zshCommand || i == len(spec.Args) {
				return nil
			}
			script = spec.Args[i]
		case shell == "zsh":
			if !strings.HasPrefix(arg, "--") && strings.Contains(arg, "c") {
				zshCommand = true
			}
			continue
		case strings.HasPrefix(arg, "--command="):
			script = strings.TrimPrefix(arg, "--command=")
		case arg == "--command" || (!strings.HasPrefix(arg, "--") && strings.Contains(arg, "c")):
			_, script, _ = strings.Cut(arg, "c")
			if arg == "--command" || script == "" {
				if i+1 == len(spec.Args) {
					return nil
				}
				i++
				script = spec.Args[i]
			}
		default:
			continue
		}
		if hasUnquotedWildcard(script) {
			return fmt.Errorf("%s -c contains an unquoted wildcard (* or ?), use command + args + env or quote the pattern", spec.Command)
		}
		if shell == "zsh" {
			break // Remaining arguments are positional parameters.
		}
	}
	return nil
}

func hasUnquotedWildcard(script string) bool {
	var quote byte
	for i := 0; i < len(script); i++ {
		ch := script[i]
		switch {
		case ch == '\\' && quote != '\'':
			i++ // Escaped character.
		case quote != 0:
			if ch == quote {
				quote = 0
			}
		case ch == '\'' || ch == '"':
			quote = ch
		case ch == '#' && (i == 0 || strings.ContainsRune(" \t\n;|&", rune(script[i-1]))):
			for i < len(script) && script[i] != '\n' {
				i++
			}
		case ch == '$' && i+1 < len(script) && (script[i+1] == '?' || script[i+1] == '*'):
			i++ // Shell status and positional parameters.
		case ch == '*' || ch == '?':
			return true
		}
	}
	return false
}

// ValidateGraph verifies node specs, unique node IDs, valid edge endpoints, no self-loops,
// and an acyclic DAG via Kahn's algorithm.
func ValidateGraph(nodes []TaskNode, edges []TaskEdge) error {
	if len(nodes) == 0 {
		return fmt.Errorf("task graph requires at least one node")
	}
	byID := make(map[string]struct{}, len(nodes))
	indegree := make(map[string]int, len(nodes))
	dependents := make(map[string][]string, len(nodes))

	for _, n := range nodes {
		id := strings.TrimSpace(n.ID)
		if id == "" {
			return fmt.Errorf("task node id must not be empty")
		}
		if _, dup := byID[id]; dup {
			return fmt.Errorf("duplicate task node id: %s", id)
		}
		if err := validateVerifySpec(n.VerifySpec); err != nil {
			return fmt.Errorf("node %s verifySpec: %w", id, err)
		}
		byID[id] = struct{}{}
		indegree[id] = 0
	}

	edgeSeen := make(map[string]struct{}, len(edges))
	for _, e := range edges {
		from := strings.TrimSpace(e.FromNodeID)
		to := strings.TrimSpace(e.ToNodeID)
		if from == to {
			return fmt.Errorf("self-dependency cycle on node: %s", from)
		}
		if _, ok := byID[from]; !ok {
			return fmt.Errorf("edge references unknown fromNodeId: %s", from)
		}
		if _, ok := byID[to]; !ok {
			return fmt.Errorf("edge references unknown toNodeId: %s", to)
		}
		key := from + "->" + to
		if _, dup := edgeSeen[key]; dup {
			return fmt.Errorf("duplicate dependency edge: %s", key)
		}
		edgeSeen[key] = struct{}{}
		dependents[from] = append(dependents[from], to)
		indegree[to]++
	}

	queue := make([]string, 0, len(nodes))
	for id, deg := range indegree {
		if deg == 0 {
			queue = append(queue, id)
		}
	}
	visited := 0
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		visited++
		for _, next := range dependents[curr] {
			indegree[next]--
			if indegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	if visited != len(nodes) {
		return fmt.Errorf("task graph contains a dependency cycle")
	}
	return nil
}

// CreateWorkItem persists a new WorkItem and its validated Task DAG.
func (s *SQLiteService) CreateWorkItem(ctx context.Context, in CreateWorkItemInput) (WorkItemDetail, error) {
	refs, err := normalizeContextRefs(in.ContextRefs)
	if err != nil {
		return WorkItemDetail{}, err
	}
	title := strings.TrimSpace(in.Title)
	objective := strings.TrimSpace(in.Objective)
	if title == "" {
		title = objective
	}
	if title == "" {
		return WorkItemDetail{}, fmt.Errorf("work item title or objective is required")
	}
	if objective == "" {
		objective = title
	}

	rawID := strings.TrimSpace(in.ID)
	if rawID == "" {
		rawID = title
	}
	id, err := CanonicalWorkItemID(rawID)
	if err != nil {
		return WorkItemDetail{}, err
	}
	isolationMode, err := NormalizeIsolationMode(in.IsolationMode)
	if err != nil {
		return WorkItemDetail{}, err
	}
	deliveryMode, err := NormalizeDeliveryMode(in.DeliveryMode)
	if err != nil {
		return WorkItemDetail{}, err
	}

	if isolationMode == IsolationWorktree {
		for _, node := range in.Nodes {
			if strings.TrimSpace(string(node.NodeKind)) == "merge" {
				return WorkItemDetail{}, fmt.Errorf("remove custom node %q with node_kind=merge: in worktree mode jtao Solo/Team automatically appends the built-in integrate (merge_gate) node to manage commits and primary integration. A custom merge node deadlocks because workers cannot commit", node.ID)
			}
		}
	}

	// Verify baseline receipt when configured (Rex long-running delivery invariant).
	if strings.TrimSpace(in.BaselineReceiptID) != "" && in.BaselineSpec != nil {
		if err := validateVerifySpec(in.BaselineSpec); err != nil {
			return WorkItemDetail{}, fmt.Errorf("baseline verifySpec: %w", err)
		}
		ver, err := s.VerifyReceipt(ctx, in.WorkspaceRoot, in.BaselineReceiptID, *in.BaselineSpec)
		if err != nil {
			return WorkItemDetail{}, err
		}
		if !ver.OK && ver.FailureKind != verifyenv.Business {
			return WorkItemDetail{}, fmt.Errorf("baseline receipt verification failed: %s", ver.Reason)
		}
	}

	nodes := in.Nodes
	edges := in.Edges
	blueprint := strings.TrimSpace(in.Blueprint)
	if len(nodes) == 0 {
		if blueprint == "" {
			blueprint = "single"
		}
		nodes, edges, err = s.expandBlueprint(blueprint, objective, in.DualAxisReview)
		if err != nil {
			return WorkItemDetail{}, err
		}
	} else if blueprint == "" {
		blueprint = "custom"
	}

	if err := ValidateGraph(nodes, edges); err != nil {
		return WorkItemDetail{}, err
	}

	normalizedDeps, err := s.normalizeAndValidateWorkItemDependencies(ctx, in.WorkspaceRoot, id, in.DependsOn)
	if err != nil {
		return WorkItemDetail{}, err
	}
	route := strings.TrimSpace(in.Route)
	if route == "" {
		route = "implement"
	}
	client := strings.TrimSpace(in.OriginClient)
	if client == "" {
		client = "cli"
	}

	db, _, err := s.openDB(ctx, in.WorkspaceRoot)
	if err != nil {
		return WorkItemDetail{}, err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return WorkItemDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()

	item := WorkItem{
		ID: id, Title: title, Objective: objective, Route: route, Blueprint: blueprint,
		IsActive: in.SetActive, IsolationMode: isolationMode, DeliveryMode: deliveryMode,
		BaselineReceiptID: strings.TrimSpace(in.BaselineReceiptID), OriginClient: client,
		OriginTopicID: strings.TrimSpace(in.OriginTopicID), ContextRefs: refs,
		OriginSessionID: strings.TrimSpace(in.OriginSessionID), DependsOn: normalizedDeps,
	}
	if err := insertWorkItemTx(ctx, tx, item, nodes, edges, s.nowISO()); err != nil {
		return WorkItemDetail{}, err
	}

	if err := tx.Commit(); err != nil {
		return WorkItemDetail{}, err
	}
	_ = RegisterWorkspace(in.WorkspaceRoot)

	if in.ExportMarkdown {
		_, _, _ = s.ExportMarkdown(ctx, in.WorkspaceRoot, id)
	}

	detail, err := s.GetWorkItem(ctx, in.WorkspaceRoot, id)
	if err != nil {
		return WorkItemDetail{}, err
	}
	return *detail, nil
}

type workItemMetadata struct {
	OriginTopicID string       `json:"originTopicId,omitempty"`
	ContextRefs   []ContextRef `json:"contextRefs,omitempty"`
}

// insertWorkItemTx stores a normalized plan without starting a scheduler run.
func insertWorkItemTx(ctx context.Context, tx *sql.Tx, item WorkItem, nodes []TaskNode, edges []TaskEdge, now string) error {
	if item.IsActive {
		if _, err := tx.ExecContext(ctx, `UPDATE work_items SET is_active = 0 WHERE is_active = 1`); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO work_items (
			id, title, objective, route, blueprint, status, is_active, isolation_mode, delivery_mode,
			baseline_receipt_id, origin_client, origin_session_id, plan_md_path,
			depends_on_json, metadata_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?)
	`, item.ID, item.Title, item.Objective, item.Route, item.Blueprint, WorkActive, item.IsActive,
		item.IsolationMode, item.DeliveryMode, item.BaselineReceiptID, item.OriginClient, item.OriginSessionID,
		marshalJSON(item.DependsOn, "[]"), marshalJSON(workItemMetadata{OriginTopicID: item.OriginTopicID, ContextRefs: item.ContextRefs}, "{}"), now, now)
	if err != nil {
		return fmt.Errorf("insert work_items: %w", err)
	}
	return insertGraphTx(ctx, tx, item.ID, nodes, edges, now)
}

// OpenOrCreateWorkItem idempotently activates an existing WorkItem by canonical ID or creates a new one.
func (s *SQLiteService) OpenOrCreateWorkItem(ctx context.Context, in CreateWorkItemInput) (WorkItemDetail, bool, error) {
	if strings.TrimSpace(in.ID) != "" {
		id, err := CanonicalWorkItemID(in.ID)
		if err != nil {
			return WorkItemDetail{}, false, err
		}
		existing, err := s.GetWorkItem(ctx, in.WorkspaceRoot, id)
		if err != nil {
			return WorkItemDetail{}, false, err
		}
		if existing != nil {
			if in.SetActive && !existing.IsActive {
				db, _, err := s.openDB(ctx, in.WorkspaceRoot)
				if err == nil {
					_, _ = db.ExecContext(ctx, `UPDATE work_items SET is_active = 0 WHERE is_active = 1`)
					_, _ = db.ExecContext(ctx, `UPDATE work_items SET is_active = 1, updated_at = ? WHERE id = ?`, s.nowISO(), id)
					existing.IsActive = true
				}
			}
			return *existing, false, nil
		}
	}
	created, err := s.CreateWorkItem(ctx, in)
	return created, err == nil, err
}

const workItemColumns = `id, title, objective, route, blueprint, status, is_active,
	baseline_receipt_id, origin_client, origin_session_id, plan_md_path,
	depends_on_json, metadata_json, archived_at, created_at, updated_at,
	isolation_mode, delivery_mode, delivery_state, delivery_ref`

func scanWorkItem(row interface{ Scan(...any) error }) (WorkItem, error) {
	var wi WorkItem
	var depsRaw, metadataRaw string
	var isActiveInt int
	if err := row.Scan(
		&wi.ID, &wi.Title, &wi.Objective, &wi.Route, &wi.Blueprint, &wi.Status, &isActiveInt,
		&wi.BaselineReceiptID, &wi.OriginClient, &wi.OriginSessionID, &wi.PlanMDPath,
		&depsRaw, &metadataRaw, &wi.ArchivedAt, &wi.CreatedAt, &wi.UpdatedAt,
		&wi.IsolationMode, &wi.DeliveryMode, &wi.DeliveryState, &wi.DeliveryRef,
	); err != nil {
		return WorkItem{}, err
	}
	wi.IsActive = isActiveInt != 0
	wi.DependsOn = unmarshalDependencies(depsRaw)
	var meta workItemMetadata
	if metadataRaw != "" && metadataRaw != "{}" && json.Unmarshal([]byte(metadataRaw), &meta) == nil {
		wi.OriginTopicID, wi.ContextRefs = meta.OriginTopicID, meta.ContextRefs
	}
	return wi, nil
}

// GetWorkItem loads a WorkItem together with all its TaskNodes and TaskEdges.
func (s *SQLiteService) GetWorkItem(ctx context.Context, workspaceRoot, workItemID string) (*WorkItemDetail, error) {
	db, _, err := s.openDB(ctx, workspaceRoot)
	if err != nil {
		return nil, err
	}
	return loadWorkItemDetail(ctx, db, workItemID)
}

type graphReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func loadWorkItemDetail(ctx context.Context, db graphReader, workItemID string) (*WorkItemDetail, error) {
	row := db.QueryRowContext(ctx, `SELECT `+workItemColumns+` FROM work_items WHERE id = ?`, strings.TrimSpace(workItemID))
	wi, err := scanWorkItem(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	nodes, err := loadNodes(ctx, db, wi.ID)
	if err != nil {
		return nil, err
	}
	edges, err := loadEdges(ctx, db, wi.ID)
	if err != nil {
		return nil, err
	}
	return &WorkItemDetail{WorkItem: wi, Nodes: nodes, Edges: edges}, nil
}

// GetActiveWorkItem returns the currently active WorkItem in the workspace, if any.
func (s *SQLiteService) GetActiveWorkItem(ctx context.Context, workspaceRoot string) (*WorkItemDetail, error) {
	db, _, err := s.openDB(ctx, workspaceRoot)
	if err != nil {
		return nil, err
	}
	var id string
	err = db.QueryRowContext(ctx, `SELECT id FROM work_items WHERE is_active = 1 ORDER BY updated_at DESC LIMIT 1`).Scan(&id)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.GetWorkItem(ctx, workspaceRoot, id)
}

// ListWorkItems returns WorkItems ordered by most recently updated.
func (s *SQLiteService) ListWorkItems(ctx context.Context, workspaceRoot string, statuses []WorkItemStatus, limit int) ([]WorkItem, error) {
	db, _, err := s.openDB(ctx, workspaceRoot)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 30
	}
	query := `SELECT ` + workItemColumns + ` FROM work_items`
	var args []any
	if len(statuses) > 0 {
		holders := make([]string, len(statuses))
		for i, st := range statuses {
			holders[i] = "?"
			args = append(args, string(st))
		}
		query += " WHERE status IN (" + strings.Join(holders, ",") + ")"
	}
	query += " ORDER BY is_active DESC, updated_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []WorkItem
	for rows.Next() {
		wi, err := scanWorkItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, wi)
	}
	return out, rows.Err()
}

// SetWorkItemPolicy records the execution policy selected when starting Solo.
func (s *SQLiteService) SetWorkItemPolicy(ctx context.Context, workspaceRoot, workItemID string, isolation IsolationMode, delivery DeliveryMode) error {
	db, _, err := s.openDB(ctx, workspaceRoot)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `
		UPDATE work_items SET isolation_mode = ?, delivery_mode = ?, delivery_state = '', delivery_ref = '', updated_at = ?
		WHERE id = ? AND (isolation_mode <> ? OR delivery_mode <> ?)
	`, isolation, delivery, s.nowISO(), workItemID, isolation, delivery)
	return err
}

// MarkWorkItemReadyForRelease records the branch containing a completed work item's changes.
func (s *SQLiteService) MarkWorkItemReadyForRelease(ctx context.Context, workspaceRoot, workItemID, branch string) error {
	db, _, err := s.openDB(ctx, workspaceRoot)
	if err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, `
		UPDATE work_items SET delivery_state = ?, delivery_ref = ?, is_active = 0, updated_at = ?
		WHERE id = ? AND status = ? AND delivery_mode = ?
	`, DeliveryReadyForRelease, branch, s.nowISO(), workItemID, WorkDone, DeliveryBranchRelease)
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated == 0 {
		return fmt.Errorf("work item %s is not complete for branch release", workItemID)
	}
	return nil
}

// MarkWorkItemReleased consumes a prepared branch exactly once.
func (s *SQLiteService) MarkWorkItemReleased(ctx context.Context, root, id, prURL string) error {
	db, _, err := s.openDB(ctx, root)
	if err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, `
 UPDATE work_items SET delivery_state=?, delivery_ref=COALESCE(NULLIF(?, ''), delivery_ref), updated_at=?
 WHERE id=? AND status=? AND delivery_mode=? AND delivery_state=?
 `, DeliveryReleased, strings.TrimSpace(prURL), s.nowISO(), id, WorkDone, DeliveryBranchRelease, DeliveryReadyForRelease)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return fmt.Errorf("work item %s is not ready for release", id)
	}
	return err
}

// SetWorkItemStatus transitions a WorkItem's status, enforcing EvaluateDoneGate before done.
func (s *SQLiteService) SetWorkItemStatus(ctx context.Context, workspaceRoot, workItemID string, status WorkItemStatus, force bool) (WorkItemDetail, error) {
	if status == WorkDone && !force {
		gate, err := s.EvaluateDoneGate(ctx, workspaceRoot, workItemID)
		if err != nil {
			return WorkItemDetail{}, err
		}
		if !gate.OK {
			return WorkItemDetail{}, fmt.Errorf("cannot mark work item %s done: %s", workItemID, strings.Join(gate.Reasons, "; "))
		}
	}
	db, _, err := s.openDB(ctx, workspaceRoot)
	if err != nil {
		return WorkItemDetail{}, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return WorkItemDetail{}, err
	}
	defer tx.Rollback()
	if err := setWorkItemStatusTx(ctx, tx, workItemID, status, status == WorkDone || status == WorkCancelled, s.nowISO()); err != nil {
		return WorkItemDetail{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkItemDetail{}, err
	}
	detail, err := s.GetWorkItem(ctx, workspaceRoot, workItemID)
	if err != nil {
		return WorkItemDetail{}, err
	}
	return *detail, nil
}

func setWorkItemStatusTx(ctx context.Context, tx *sql.Tx, id string, status WorkItemStatus, clearActive bool, now string) error {
	// A late worker result must not reopen an item after cancellation.
	res, err := tx.ExecContext(ctx, `UPDATE work_items SET status = ?,
		is_active = CASE WHEN ? THEN 0 ELSE is_active END, updated_at = ? WHERE id = ?
		AND (status != 'cancelled' OR ? = 'cancelled')`, status, clearActive, now, id, status)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("work item not found or cancelled: %s", id)
	}
	if status == WorkDone {
		return publishCommandRepairsTx(ctx, tx, id, now)
	}
	return nil
}

// SetWorkItemArchived marks a terminal WorkItem (done or cancelled) as archived or unarchived.
func (s *SQLiteService) SetWorkItemArchived(ctx context.Context, workspaceRoot, workItemID string, archived bool) (WorkItemDetail, error) {
	existing, err := s.GetWorkItem(ctx, workspaceRoot, workItemID)
	if err != nil {
		return WorkItemDetail{}, err
	}
	if existing == nil {
		return WorkItemDetail{}, fmt.Errorf("work item not found: %s", workItemID)
	}
	if archived && existing.Status != WorkDone && existing.Status != WorkCancelled {
		return WorkItemDetail{}, fmt.Errorf("only terminal work items (done or cancelled) can be archived; current status=%s", existing.Status)
	}

	db, _, err := s.openDB(ctx, workspaceRoot)
	if err != nil {
		return WorkItemDetail{}, err
	}
	archivedAt := ""
	if archived {
		archivedAt = s.nowISO()
	}
	if _, err := db.ExecContext(ctx, `UPDATE work_items SET archived_at = ?, is_active = CASE WHEN ? != '' THEN 0 ELSE is_active END, updated_at = ? WHERE id = ?`,
		archivedAt, archivedAt, s.nowISO(), existing.ID); err != nil {
		return WorkItemDetail{}, err
	}
	detail, err := s.GetWorkItem(ctx, workspaceRoot, existing.ID)
	if err != nil {
		return WorkItemDetail{}, err
	}
	return *detail, nil
}

// ReplaceGraph atomically replaces the DAG nodes and edges for an existing WorkItem.
func (s *SQLiteService) ReplaceGraph(ctx context.Context, workspaceRoot, workItemID string, nodes []TaskNode, edges []TaskEdge) (WorkItemDetail, error) {
	if err := ValidateGraph(nodes, edges); err != nil {
		return WorkItemDetail{}, err
	}
	db, _, err := s.openDB(ctx, workspaceRoot)
	if err != nil {
		return WorkItemDetail{}, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return WorkItemDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM task_edges WHERE work_item_id = ?`, workItemID); err != nil {
		return WorkItemDetail{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM task_nodes WHERE work_item_id = ?`, workItemID); err != nil {
		return WorkItemDetail{}, err
	}
	now := s.nowISO()
	if err := insertGraphTx(ctx, tx, workItemID, nodes, edges, now); err != nil {
		return WorkItemDetail{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE work_items SET updated_at = ? WHERE id = ?`, now, workItemID); err != nil {
		return WorkItemDetail{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkItemDetail{}, err
	}
	detail, err := s.GetWorkItem(ctx, workspaceRoot, workItemID)
	if err != nil {
		return WorkItemDetail{}, err
	}
	return *detail, nil
}

// ListReadyNodes returns all pending/active nodes whose upstream dependencies are all done or skipped.
func (s *SQLiteService) ListReadyNodes(ctx context.Context, workspaceRoot, workItemID string) ([]TaskNode, error) {
	detail, err := s.GetWorkItem(ctx, workspaceRoot, workItemID)
	if err != nil {
		return nil, err
	}
	if detail == nil {
		return nil, fmt.Errorf("work item not found: %s", workItemID)
	}
	return readyNodesFromDetail(*detail), nil
}

// ClaimNode seals a fresh one-time executionToken onto a ready (or already active) node.
func (s *SQLiteService) ClaimNode(ctx context.Context, workspaceRoot, workItemID, nodeID string) (*ClaimedCommand, error) {
	return s.ClaimNodeWithInput(ctx, ClaimNodeInput{WorkspaceRoot: workspaceRoot, WorkItemID: workItemID, NodeID: nodeID})
}

// ClaimNodeWithInput checks dependencies and issues the token in one transaction.
func (s *SQLiteService) ClaimNodeWithInput(ctx context.Context, in ClaimNodeInput) (*ClaimedCommand, error) {
	workspaceRoot, workItemID, nodeID := in.WorkspaceRoot, strings.TrimSpace(in.WorkItemID), in.NodeID
	db, _, err := s.openDB(ctx, workspaceRoot)
	if err != nil {
		return nil, err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	detail, err := loadWorkItemDetail(ctx, tx, workItemID)
	if err != nil {
		return nil, err
	}
	if detail == nil {
		return nil, fmt.Errorf("work item not found: %s", workItemID)
	}

	if detail.Status == WorkCancelled {
		return nil, fmt.Errorf("work item %s is cancelled", workItemID)
	}
	ready := claimableNodes(*detail, in.ReopenBlocked && IsRetryableWorkItemStatus(detail.Status))
	if len(ready) == 0 {
		return nil, nil
	}

	var target *TaskNode
	if strings.TrimSpace(nodeID) != "" {
		for i := range ready {
			if ready[i].ID == strings.TrimSpace(nodeID) {
				target = &ready[i]
				break
			}
		}
		if target == nil {
			return nil, fmt.Errorf("node %q is not ready or does not exist in work item %q", nodeID, workItemID)
		}
	} else {
		// Prefer an already active node so retries stay focused on the current node.
		for i := range ready {
			if ready[i].Status == NodeActive {
				target = &ready[i]
				break
			}
		}
		if target == nil {
			target = &ready[0]
		}
	}
	var feedback *ReviewVerdict
	var history *NodeHandoff
	remainingWriters := 0
	preferWriter := nodeID == "" && target.Status == NodePending && target.NodeKind == NodeKindVerify
	if target.CanEditFiles || preferWriter {
		for _, review := range detail.Nodes {
			if review.NodeKind != NodeKindReview || review.Status != NodePending || review.Handoff == nil {
				continue
			}
			v := review.Handoff.ReviewVerdict
			if v == nil || v.Verdict != "changes-requested" {
				continue
			}
			reopen := reviewUpstream(detail, review.ID, v)
			if !reopen[target.ID] {
				continue
			}
			// Finish the batch before running a verifier on a faster branch.
			if preferWriter {
				for i := range ready {
					if ready[i].CanEditFiles && reopen[ready[i].ID] {
						target = &ready[i]
						break
					}
				}
				if !target.CanEditFiles {
					continue
				}
			}
			feedback = filterVerdictForWriter(v, *target)
			if feedback == nil {
				continue
			}
			history = review.Handoff
			for _, other := range detail.Nodes {
				if other.ID != target.ID && reopen[other.ID] && other.CanEditFiles && other.Status != NodeDone && other.Status != NodeSkipped {
					remainingWriters++
				}
			}
			break
		}
	}

	token := newToken("exec")
	now := s.nowISO()
	if _, err := tx.ExecContext(ctx, `
		UPDATE task_nodes SET status = ?, execution_token = ?, updated_at = ?
		WHERE work_item_id = ? AND id = ?
	`, string(NodeActive), token, now, workItemID, target.ID); err != nil {
		return nil, err
	}
	if target.Status == NodeBlocked && detail.Status == WorkBlocked {
		if err := setWorkItemStatusTx(ctx, tx, workItemID, WorkActive, false, now); err != nil {
			return nil, err
		}
	} else if detail.Status == WorkActive {
		_, _ = tx.ExecContext(ctx, `UPDATE work_items SET status = ?, updated_at = ? WHERE id = ? AND status='active'`, string(WorkExecuting), now, workItemID)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	target.Status = NodeActive
	target.ExecutionToken = token
	target.UpdatedAt = now
	return &ClaimedCommand{
		ReviewFeedback:       feedback,
		ReviewHistory:        history,
		ReviewBatchRemaining: remainingWriters,
		WorkItemID:           workItemID,
		Node:                 *target,
		ExecutionToken:       token,
	}, nil
}

// SubmitNodeResult validates the one-time execution token, evidence refs, and optional
// real command receipt, then transitions the DAG cleanly.
func (s *SQLiteService) SubmitNodeResult(ctx context.Context, in SubmitNodeResultInput) (AdvanceNodeResult, error) {
	return s.submitNodeResult(ctx, in, "")
}

// SkipIntegrationNode completes a claimed integration gate when the host finds no work to integrate.
func (s *SQLiteService) SkipIntegrationNode(ctx context.Context, in SubmitNodeResultInput) (AdvanceNodeResult, error) {
	return s.submitNodeResult(ctx, in, NodeKindMergeGate)
}

// SkipReviewNode is host-only. Ordinary submissions cannot self-report a skip.
func (s *SQLiteService) SkipReviewNode(ctx context.Context, in SubmitNodeResultInput, base string) (AdvanceNodeResult, error) {
	if base == "" || in.Handoff == nil || in.Handoff.TreeHash != base {
		return AdvanceNodeResult{}, fmt.Errorf("review requires unchanged scoped tree")
	}
	return s.submitNodeResult(ctx, in, NodeKindReview)
}

func (s *SQLiteService) submitNodeResult(ctx context.Context, in SubmitNodeResultInput, skip NodeKind) (AdvanceNodeResult, error) {
	detail, err := s.GetWorkItem(ctx, in.WorkspaceRoot, in.WorkItemID)
	if err != nil {
		return AdvanceNodeResult{}, err
	}
	if detail == nil {
		return AdvanceNodeResult{}, fmt.Errorf("work item not found: %s", in.WorkItemID)
	}

	var node *TaskNode
	for i := range detail.Nodes {
		if detail.Nodes[i].ID == strings.TrimSpace(in.NodeID) {
			node = &detail.Nodes[i]
			break
		}
	}
	if node == nil {
		return AdvanceNodeResult{}, fmt.Errorf("node not found: %s", in.NodeID)
	}
	if node.ExecutionToken == "" || strings.TrimSpace(in.ExecutionToken) != node.ExecutionToken {
		return AdvanceNodeResult{}, fmt.Errorf("executionToken mismatch for node %s: claim the node first", node.ID)
	}

	evidence := collectUniqueRefs(in.ReceiptID, in.EvidenceRefs, in.Handoff)
	for _, ref := range evidence {
		if err := ValidateEvidenceRef(ref); err != nil {
			return AdvanceNodeResult{}, err
		}
	}

	if skip == NodeKindReview && skip != node.NodeKind {
		return AdvanceNodeResult{}, fmt.Errorf("cannot skip %s as %s", node.ID, skip)
	}
	if skip == NodeKindMergeGate {
		if node.NodeKind != NodeKindMergeGate {
			return AdvanceNodeResult{}, fmt.Errorf("node %s is not an integration gate", node.ID)
		}
		return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, strings.TrimSpace(in.ExecutionToken), NodeSkipped, node.RetryCount, evidence, in.Handoff, DecisionContinue, in.Summary)
	}

	status := strings.ToLower(strings.TrimSpace(in.Status))
	if status == "" {
		status = "pass"
	}
	expectedToken := strings.TrimSpace(in.ExecutionToken)

	// Non-pass status -> human-gate or blocked immediately.
	if status == "needs-input" {
		return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeBlocked, node.RetryCount, evidence, in.Handoff, DecisionHumanGate, "node requires operator input")
	}
	if node.NodeKind == NodeKindReview && status != "fail" && in.Handoff != nil {
		h := in.Handoff
		if v := h.ReviewVerdict; v.Validate() == nil && v.TreeHash == h.TreeHash && v.Verdict == "changes-requested" {
			h.Status = "blocked"
			reason := "review changes requested"
			if in.AllowReviewRemediation && node.RetryCount < node.MaxRetries && len(reviewUpstream(detail, node.ID, v)) > 0 {
				return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodePending, node.RetryCount+1, evidence, h, DecisionRetry, reason)
			}
			if node.RetryCount >= node.MaxRetries {
				reason += " (retries exhausted)"
			}
			return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeBlocked, node.RetryCount, evidence, h, DecisionHumanGate, reason+": "+h.Summary)
		}
	}
	// An explicit failed execution is authoritative even if the caller
	// reported "blocked". A passing receipt cannot override a failed agent.
	reportedFailure := status == "blocked" || status == "fail"
	if node.VerifySpec != nil && (!reportedFailure || strings.TrimSpace(in.ReceiptID) != "") {
		receiptID := strings.TrimSpace(in.ReceiptID)
		if receiptID == "" {
			for _, ref := range evidence {
				if strings.HasPrefix(ref, "receipt:") {
					receiptID = ref
					break
				}
			}
		}
		if receiptID == "" {
			return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeBlocked, node.RetryCount, evidence, in.Handoff, DecisionBlocked, "missing required execution receipt for verification command")
		}
		ver, err := s.VerifyReceipt(ctx, in.WorkspaceRoot, receiptID, *node.VerifySpec)
		if err != nil {
			return AdvanceNodeResult{}, err
		}
		if node.NodeKind == NodeKindVerify {
			ver = s.CompareBaseline(ctx, in.WorkspaceRoot, detail.BaselineReceiptID, *node.VerifySpec, ver)
		}
		if ver.OK && ver.Receipt != nil && in.Handoff != nil {
			if node.NodeKind == NodeKindReview && in.Handoff.TreeHash != ver.Receipt.TreeHash {
				return AdvanceNodeResult{}, fmt.Errorf("review and receipt trees differ")
			}
			in.Handoff.TreeHash = ver.Receipt.TreeHash
		}
		if !ver.OK {
			// A failed command repair must never consume a business retry.
			if ver.FailureKind.Repairable() || ver.FailureKind == verifyenv.Start {
				return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeBlocked, node.RetryCount, evidence, in.Handoff, DecisionBlocked, "verification environment error: "+ver.Reason)
			}
			// Command ran validly but failed exit code -> retry within budget, else human-gate.
			if ver.FailureKind == verifyenv.Business || ver.FailureKind == verifyenv.Timeout {
				if node.NodeKind == NodeKindReview {
					return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeBlocked, node.RetryCount, evidence, in.Handoff, DecisionHumanGate, ver.Reason)
				}
				nextRetry := node.RetryCount + 1
				if !in.DisableInPlaceRetry && nextRetry <= node.MaxRetries {
					return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeActive, nextRetry, evidence, in.Handoff, DecisionRetry, ver.Reason)
				}
				if in.DisableInPlaceRetry {
					return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeBlocked, node.RetryCount, evidence, in.Handoff, DecisionBlocked, ver.Reason)
				}
				return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeBlocked, nextRetry, evidence, in.Handoff, DecisionHumanGate, "verification failed and retries exhausted: "+ver.Reason)
			}
			// Wrong command, missing receipt, or tampered ref -> fail-closed blocked.
			return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeBlocked, node.RetryCount, evidence, in.Handoff, DecisionBlocked, ver.Reason)
		}
	}

	if node.NodeKind == NodeKindReview && reportedFailure {
		if status == "fail" {
			return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeBlocked, node.RetryCount, evidence, in.Handoff, DecisionBlocked, in.Summary)
		}
		return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeBlocked, node.RetryCount, evidence, in.Handoff, DecisionHumanGate, in.Summary)
	}
	if node.NodeKind == NodeKindReview {
		h := in.Handoff
		if skip == NodeKindReview && h != nil && h.Status == "skipped" && h.TreeHash != "" && h.ReviewVerdict == nil {
			return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeSkipped, node.RetryCount, evidence, h, DecisionContinue, h.Summary)
		}
		if h == nil || h.ReviewVerdict.Validate() != nil || h.TreeHash != h.ReviewVerdict.TreeHash || h.ReviewVerdict.Verdict != "pass" {
			if h != nil {
				h.Status = "blocked"
			}
			return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeBlocked, node.RetryCount, evidence, h, DecisionBlocked, "review missing, invalid or requires changes")
		}
	}
	if reportedFailure {
		nextRetry := node.RetryCount + 1
		if !in.DisableInPlaceRetry && nextRetry <= node.MaxRetries {
			return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeActive, nextRetry, evidence, in.Handoff, DecisionRetry, "node reported failure within retry budget")
		}
		if in.DisableInPlaceRetry {
			return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeBlocked, node.RetryCount, evidence, in.Handoff, DecisionBlocked, in.Summary)
		}
		return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeBlocked, nextRetry, evidence, in.Handoff, DecisionHumanGate, "node exhausted retry budget")
	}

	return s.commitNodeTransition(ctx, in.WorkspaceRoot, detail, node, expectedToken, NodeDone, node.RetryCount, evidence, in.Handoff, DecisionContinue, "node verified and accepted")
}

// IsResettableNodeStatus reports whether a node status is an eligible settled
// state for reset/reopen operations (explicitly excluding active).
func IsResettableNodeStatus(status NodeStatus) bool {
	switch status {
	case NodeDone, NodeBlocked, NodeSkipped, NodePending, NodeFailed:
		return true
	default:
		return false
	}
}

// IsRetryableWorkItemStatus reports whether a work item status is eligible for
// reset/retry transitions (explicitly excluding merge_pending, done, cancelled).
func IsRetryableWorkItemStatus(status WorkItemStatus) bool {
	switch status {
	case WorkActive, WorkApproved, WorkExecuting, WorkBlocked:
		return true
	default:
		return false
	}
}

func (s *SQLiteService) commitNodeTransition(
	ctx context.Context,
	workspaceRoot string,
	detail *WorkItemDetail,
	node *TaskNode,
	expectedToken string,
	nextStatus NodeStatus,
	retryCount int,
	newEvidence []string,
	handoff *NodeHandoff,
	decision AdvanceDecision,
	reason string,
) (AdvanceNodeResult, error) {
	if expectedToken == "" {
		if !IsResettableNodeStatus(node.Status) || strings.TrimSpace(node.ExecutionToken) != "" {
			return AdvanceNodeResult{}, fmt.Errorf("node %s holds an active claim or non-resettable status (status=%s)", node.ID, node.Status)
		}
	} else if node.ExecutionToken != expectedToken {
		return AdvanceNodeResult{}, fmt.Errorf("executionToken mismatch for node %s", node.ID)
	}

	var reopen map[string]bool
	if node.NodeKind == NodeKindReview && nextStatus == NodePending {
		var reopenVerdict *ReviewVerdict
		if decision == DecisionRetry && handoff != nil {
			reopenVerdict = handoff.ReviewVerdict
		}
		reopen = reviewUpstream(detail, node.ID, reopenVerdict)
		for i := range detail.Nodes {
			n := &detail.Nodes[i]
			if !reopen[n.ID] || (decision == DecisionContinue && n.NodeKind != NodeKindVerify) {
				continue
			}
			if !IsResettableNodeStatus(n.Status) || strings.TrimSpace(n.ExecutionToken) != "" {
				return AdvanceNodeResult{}, fmt.Errorf("upstream node %s holds an active claim or non-resettable status (status=%s)", n.ID, n.Status)
			}
		}
	}

	// Historical receipts are audit-only, never candidates for this seal.
	preserveRepairEvidence(node.Handoff, handoff)
	if node.NodeKind == NodeKindReview {
		// A rejected submission must not seed the approval cache through
		// ApprovedReviewFor's legacy ReviewVerdict fallback.
		if nextStatus != NodeDone && handoff != nil && handoff.ReviewVerdict != nil && handoff.ReviewVerdict.Verdict == "pass" {
			handoff.ReviewVerdict = nil
		}
		preserveReviewHistory(node.Handoff, handoff)
	}
	mergedEvidence := mergeUniqueStrings(node.EvidenceRefs, newEvidence)
	if handoff != nil {
		mergedEvidence = mergeUniqueStrings(mergedEvidence, handoff.EvidenceRefs)
	}
	now := s.nowISO()

	db, _, err := s.openDB(ctx, workspaceRoot)
	if err != nil {
		return AdvanceNodeResult{}, err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return AdvanceNodeResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if node.NodeKind == NodeKindReview && nextStatus == NodePending {
		var wiStatus WorkItemStatus
		var archivedAt string
		if err := tx.QueryRowContext(ctx, `SELECT status, COALESCE(archived_at, '') FROM work_items WHERE id = ?`, detail.ID).Scan(&wiStatus, &archivedAt); err != nil {
			return AdvanceNodeResult{}, err
		}
		if archivedAt != "" || !IsRetryableWorkItemStatus(wiStatus) {
			return AdvanceNodeResult{}, fmt.Errorf("work item %s (status=%s) cannot reopen review upstream", detail.ID, wiStatus)
		}
		for i := range detail.Nodes {
			n := &detail.Nodes[i]
			if !reopen[n.ID] || (decision == DecisionContinue && n.NodeKind != NodeKindVerify) {
				continue
			}
			res, err := tx.ExecContext(ctx,
				"UPDATE task_nodes SET status='pending', execution_token='', updated_at=? WHERE work_item_id=? AND id=? AND status=? AND status IN ('done','blocked','skipped','pending','failed') AND COALESCE(execution_token,'')='' AND updated_at=?",
				now, detail.ID, n.ID, string(n.Status), n.UpdatedAt)
			if err != nil {
				return AdvanceNodeResult{}, err
			}
			if count, err := res.RowsAffected(); err != nil || count != 1 {
				return AdvanceNodeResult{}, fmt.Errorf("upstream node %s changed concurrently during review reopen", n.ID)
			}
			n.Status = NodePending
			n.UpdatedAt = now
			n.ExecutionToken = ""
		}
	}

	// Seal token consumed on terminal or retry transition so next turn must re-claim.
	var res sql.Result
	if expectedToken != "" {
		res, err = tx.ExecContext(ctx, `
			UPDATE task_nodes
			SET status = ?, retry_count = ?, execution_token = '',
			    handoff_json = ?, evidence_refs_json = ?, updated_at = ?
			WHERE work_item_id = ? AND id = ? AND status = ? AND COALESCE(execution_token, '') = ?
		`, string(nextStatus), retryCount, marshalJSON(handoff, "null"), marshalJSON(mergedEvidence, "[]"), now, detail.ID, node.ID, string(node.Status), expectedToken)
	} else {
		res, err = tx.ExecContext(ctx, `
			UPDATE task_nodes
			SET status = ?, retry_count = ?, execution_token = '',
			    handoff_json = ?, evidence_refs_json = ?, updated_at = ?
			WHERE work_item_id = ? AND id = ? AND status = ?
			  AND status IN ('done', 'blocked', 'skipped', 'pending', 'failed')
			  AND COALESCE(execution_token, '') = '' AND updated_at = ?
		`, string(nextStatus), retryCount, marshalJSON(handoff, "null"), marshalJSON(mergedEvidence, "[]"), now, detail.ID, node.ID, string(node.Status), node.UpdatedAt)
	}
	if err != nil {
		return AdvanceNodeResult{}, err
	}
	if count, err := res.RowsAffected(); err != nil || count != 1 {
		return AdvanceNodeResult{}, fmt.Errorf("node %s changed concurrently during transition", node.ID)
	}

	node.Status = nextStatus
	node.RetryCount = retryCount
	node.ExecutionToken = ""
	node.Handoff = handoff
	node.EvidenceRefs = mergedEvidence
	node.UpdatedAt = now

	// Check if entire graph is now complete.
	allDone := true
	for _, n := range detail.Nodes {
		if n.Status != NodeDone && n.Status != NodeSkipped {
			allDone = false
			break
		}
	}

	var nextIDs []string
	status := WorkExecuting
	if allDone {
		decision = DecisionCompleted
		reason = "all task nodes verified and completed"
		status = WorkDone
	} else {
		if decision == DecisionBlocked || decision == DecisionHumanGate {
			status = WorkBlocked
		}
		for _, rn := range readyNodesFromDetail(*detail) {
			nextIDs = append(nextIDs, rn.ID)
		}
	}
	if err := setWorkItemStatusTx(ctx, tx, detail.ID, status, false, now); err != nil {
		return AdvanceNodeResult{}, err
	}

	if err := tx.Commit(); err != nil {
		return AdvanceNodeResult{}, err
	}

	if detail.PlanMDPath != "" {
		_, _, _ = s.ExportMarkdown(ctx, workspaceRoot, detail.ID)
	}

	return AdvanceNodeResult{
		Decision:    decision,
		WorkItemID:  detail.ID,
		Node:        *node,
		NextNodeIDs: nextIDs,
		Reason:      reason,
	}, nil
}

// AddEvidence attaches a verified reference to a specific task node.
func (s *SQLiteService) AddEvidence(ctx context.Context, workspaceRoot, workItemID, nodeID, ref string) error {
	if err := ValidateEvidenceRef(ref); err != nil {
		return err
	}
	detail, err := s.GetWorkItem(ctx, workspaceRoot, workItemID)
	if err != nil {
		return err
	}
	if detail == nil {
		return fmt.Errorf("work item not found: %s", workItemID)
	}
	var existing []string
	found := false
	for _, n := range detail.Nodes {
		if n.ID == nodeID {
			existing = n.EvidenceRefs
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("node not found: %s", nodeID)
	}
	merged := mergeUniqueStrings(existing, []string{strings.TrimSpace(ref)})
	db, _, err := s.openDB(ctx, workspaceRoot)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `
		UPDATE task_nodes SET evidence_refs_json = ?, updated_at = ?
		WHERE work_item_id = ? AND id = ?
	`, marshalJSON(merged, "[]"), s.nowISO(), workItemID, nodeID)
	return err
}

// EvaluateDoneGate verifies all nodes are done/skipped and at least one evidence ref exists.
func (s *SQLiteService) EvaluateDoneGate(ctx context.Context, workspaceRoot, workItemID string) (DoneGateResult, error) {
	detail, err := s.GetWorkItem(ctx, workspaceRoot, workItemID)
	if err != nil {
		return DoneGateResult{}, err
	}
	if detail == nil {
		return DoneGateResult{}, fmt.Errorf("work item not found: %s", workItemID)
	}

	res := DoneGateResult{NodesTotal: len(detail.Nodes)}
	var incomplete []string
	for _, n := range detail.Nodes {
		res.EvidenceRefs += len(n.EvidenceRefs)
		if n.Status == NodeDone || n.Status == NodeSkipped {
			res.NodesDone++
		} else {
			incomplete = append(incomplete, fmt.Sprintf("%s(%s)", n.ID, n.Status))
		}
	}
	if len(incomplete) > 0 {
		res.Reasons = append(res.Reasons, "incomplete nodes: "+strings.Join(incomplete, ", "))
	}
	if res.EvidenceRefs == 0 {
		res.Reasons = append(res.Reasons, "missing verification evidence")
	}
	res.OK = len(res.Reasons) == 0
	return res, nil
}

// ValidateEvidenceRef checks that ref uses a valid ASCII scheme:value format
// and is not empty or a known placeholder.
func ValidateEvidenceRef(ref string) error {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return fmt.Errorf("evidence ref cannot be empty")
	}
	if placeholderRefRegex.MatchString(trimmed) || !validRefSchemeRegex.MatchString(trimmed) {
		return fmt.Errorf("invalid or placeholder evidence ref %q: must use scheme:value format", ref)
	}
	return nil
}

// IsPlaceholderEvidenceRef reports whether ref matches known placeholder/forged patterns.
func IsPlaceholderEvidenceRef(ref string) bool {
	return placeholderRefRegex.MatchString(strings.TrimSpace(ref))
}

func readyNodesFromDetail(d WorkItemDetail) []TaskNode {
	return claimableNodes(d, false)
}

func claimableNodes(d WorkItemDetail, reopenBlocked bool) []TaskNode {
	statusByID := make(map[string]NodeStatus, len(d.Nodes))
	for _, n := range d.Nodes {
		statusByID[n.ID] = n.Status
	}
	depsByNode := make(map[string][]string)
	for _, e := range d.Edges {
		depsByNode[e.ToNodeID] = append(depsByNode[e.ToNodeID], e.FromNodeID)
	}

	// Require all transitive ancestors to be done/skipped so reopening a writer
	// behind an unchanged non-editable intermediate node still holds downstream steps.
	ancestorsOK := make(map[string]bool, len(d.Nodes))
	visiting := make(map[string]bool, len(d.Nodes))
	var checkAncestors func(string) bool
	checkAncestors = func(id string) bool {
		if ok, cached := ancestorsOK[id]; cached {
			return ok
		}
		if visiting[id] {
			return false
		}
		visiting[id] = true
		ok := true
		for _, depID := range depsByNode[id] {
			st := statusByID[depID]
			if (st != NodeDone && st != NodeSkipped) || !checkAncestors(depID) {
				ok = false
				break
			}
		}
		delete(visiting, id)
		ancestorsOK[id] = ok
		return ok
	}

	var ready []TaskNode
	for _, n := range d.Nodes {
		if n.Status != NodePending && n.Status != NodeActive && !(reopenBlocked && n.Status == NodeBlocked) {
			continue
		}
		if checkAncestors(n.ID) {
			ready = append(ready, n)
		}
	}
	return ready
}

func insertGraphTx(ctx context.Context, tx *sql.Tx, workItemID string, nodes []TaskNode, edges []TaskEdge, now string) error {
	for i, n := range nodes {
		kind := n.NodeKind
		if kind == "" {
			kind = NodeKindTask
		}
		if kind == NodeKindReview {
			if n.MaxRetries == 0 {
				n.MaxRetries = 2
			}
			n.CanEditFiles = false
			n.Role = "reviewer"
		}
		role := strings.TrimSpace(n.Role)
		if role == "" {
			role = "implementer"
		}
		st := n.Status
		if st == "" {
			st = NodePending
		}
		orderIdx := n.OrderIndex
		if orderIdx == 0 {
			orderIdx = i + 1
		}
		maxRetries := n.MaxRetries
		if maxRetries < 0 {
			maxRetries = 0
		}
		canEditInt := 0
		if n.CanEditFiles {
			canEditInt = 1
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO task_nodes (
				id, work_item_id, node_kind, title, objective, role, status, order_index,
				parallel_group, can_edit_files, owned_path_prefixes_json, targets_json,
				acceptance, verify_spec_json, template_stage, retry_count, max_retries,
				execution_token, handoff_json, evidence_refs_json, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?)
		`,
			strings.TrimSpace(n.ID), workItemID, string(kind), strings.TrimSpace(n.Title), strings.TrimSpace(n.Objective),
			role, string(st), orderIdx, strings.TrimSpace(n.ParallelGroup), canEditInt,
			marshalJSON(n.OwnedPathPrefixes, "[]"), marshalJSON(n.Targets, "[]"),
			strings.TrimSpace(n.Acceptance), marshalJSON(n.VerifySpec, "null"), strings.TrimSpace(n.TemplateStage),
			n.RetryCount, maxRetries, marshalJSON(n.Handoff, "null"), marshalJSON(n.EvidenceRefs, "[]"), now, now,
		)
		if err != nil {
			return fmt.Errorf("insert task_node %s: %w", n.ID, err)
		}
	}
	for _, e := range edges {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO task_edges (work_item_id, from_node_id, to_node_id) VALUES (?, ?, ?)
		`, workItemID, strings.TrimSpace(e.FromNodeID), strings.TrimSpace(e.ToNodeID))
		if err != nil {
			return fmt.Errorf("insert task_edge %s->%s: %w", e.FromNodeID, e.ToNodeID, err)
		}
	}
	return nil
}

func loadNodes(ctx context.Context, db graphReader, workItemID string) ([]TaskNode, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, work_item_id, node_kind, title, objective, role, status, order_index,
		       parallel_group, can_edit_files, owned_path_prefixes_json, targets_json,
		       acceptance, verify_spec_json, template_stage, retry_count, max_retries,
		       execution_token, handoff_json, evidence_refs_json, created_at, updated_at
		FROM task_nodes WHERE work_item_id = ? ORDER BY order_index ASC, id ASC
	`, workItemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []TaskNode
	for rows.Next() {
		var n TaskNode
		var kindStr, statusStr, ownedJSON, targetsJSON, verifyJSON, handoffJSON, evJSON string
		var canEditInt int
		if err := rows.Scan(
			&n.ID, &n.WorkItemID, &kindStr, &n.Title, &n.Objective, &n.Role, &statusStr, &n.OrderIndex,
			&n.ParallelGroup, &canEditInt, &ownedJSON, &targetsJSON,
			&n.Acceptance, &verifyJSON, &n.TemplateStage, &n.RetryCount, &n.MaxRetries,
			&n.ExecutionToken, &handoffJSON, &evJSON, &n.CreatedAt, &n.UpdatedAt,
		); err != nil {
			return nil, err
		}
		n.NodeKind = NodeKind(kindStr)
		n.Status = NodeStatus(statusStr)
		n.CanEditFiles = canEditInt != 0
		n.OwnedPathPrefixes = unmarshalStrings(ownedJSON)
		n.Targets = unmarshalStrings(targetsJSON)
		n.EvidenceRefs = unmarshalStrings(evJSON)
		if verifyJSON != "" && verifyJSON != "null" {
			var spec VerifyCommandSpec
			if err := json.Unmarshal([]byte(verifyJSON), &spec); err != nil {
				return nil, fmt.Errorf("decode node %s verifySpec: %w", n.ID, err)
			}
			n.VerifySpec = &spec
		}
		if handoffJSON != "" && handoffJSON != "null" {
			var h NodeHandoff
			if err := json.Unmarshal([]byte(handoffJSON), &h); err == nil {
				n.Handoff = &h
			}
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func loadEdges(ctx context.Context, db graphReader, workItemID string) ([]TaskEdge, error) {
	rows, err := db.QueryContext(ctx, `SELECT from_node_id, to_node_id FROM task_edges WHERE work_item_id = ?`, workItemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskEdge
	for rows.Next() {
		var e TaskEdge
		if err := rows.Scan(&e.FromNodeID, &e.ToNodeID); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func collectUniqueRefs(receiptID string, refs []string, handoff *NodeHandoff) []string {
	var all []string
	if strings.TrimSpace(receiptID) != "" {
		all = append(all, strings.TrimSpace(receiptID))
	}
	all = append(all, refs...)
	if handoff != nil {
		all = append(all, handoff.EvidenceRefs...)
	}
	return mergeUniqueStrings(nil, all)
}

func mergeUniqueStrings(base, extra []string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	var out []string
	for _, list := range [][]string{base, extra} {
		for _, item := range list {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out
}

func unmarshalDependencies(raw string) []WorkItemDependency {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return nil
	}
	var out []WorkItemDependency
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *SQLiteService) normalizeAndValidateWorkItemDependencies(
	ctx context.Context,
	workspaceRoot string,
	selfID string,
	deps []WorkItemDependency,
) ([]WorkItemDependency, error) {
	if len(deps) == 0 {
		return nil, nil
	}
	absSelfWS, err := filepath.Abs(strings.TrimSpace(workspaceRoot))
	if err != nil {
		return nil, fmt.Errorf("resolve workspaceRoot for dependsOn: %w", err)
	}
	selfKey := absSelfWS + "::" + selfID
	seen := make(map[string]struct{}, len(deps))
	normalized := make([]WorkItemDependency, 0, len(deps))

	for _, rawDep := range deps {
		depID, err := CanonicalWorkItemID(rawDep.WorkItemID)
		if err != nil {
			return nil, fmt.Errorf("invalid dependsOn workItemId %q: %w", rawDep.WorkItemID, err)
		}
		depWS := strings.TrimSpace(rawDep.WorkspaceRoot)
		if depWS == "" {
			depWS = absSelfWS
		} else {
			depWS, err = filepath.Abs(depWS)
			if err != nil {
				return nil, fmt.Errorf("resolve dependsOn workspaceRoot %q: %w", rawDep.WorkspaceRoot, err)
			}
		}
		req := strings.ToLower(strings.TrimSpace(rawDep.Require))
		if req == "" {
			req = "done"
		}
		if req != "done" && req != "pushed" {
			return nil, fmt.Errorf("invalid dependsOn require %q (expected done or pushed)", rawDep.Require)
		}

		depKey := depWS + "::" + depID
		if depKey == selfKey {
			return nil, fmt.Errorf("work item %s cannot depend on itself", selfID)
		}
		if _, dup := seen[depKey]; dup {
			continue
		}
		seen[depKey] = struct{}{}

		if !HasWorkflowDB(depWS) {
			return nil, fmt.Errorf("upstream work item %s not found in %s (no workflow.db)", depID, depWS)
		}
		upstream, err := s.GetWorkItem(ctx, depWS, depID)
		if err != nil {
			return nil, fmt.Errorf("load upstream work item %s in %s: %w", depID, depWS, err)
		}
		if upstream == nil {
			return nil, fmt.Errorf("upstream work item %s not found in %s", depID, depWS)
		}

		// DFS cycle check across workspaces to prevent circular WorkItem dependencies.
		visited := map[string]bool{selfKey: true}
		if err := s.checkWorkItemCycle(ctx, depWS, upstream, selfKey, visited); err != nil {
			return nil, err
		}

		normalized = append(normalized, WorkItemDependency{
			WorkspaceRoot: depWS,
			WorkItemID:    depID,
			Require:       req,
			Reason:        strings.TrimSpace(rawDep.Reason),
		})
	}
	return normalized, nil
}

func (s *SQLiteService) checkWorkItemCycle(
	ctx context.Context,
	currentWS string,
	current *WorkItemDetail,
	targetKey string,
	visited map[string]bool,
) error {
	if current == nil {
		return nil
	}
	currKey := currentWS + "::" + current.ID
	if visited[currKey] {
		return nil
	}
	visited[currKey] = true
	for _, dep := range current.DependsOn {
		depWS := strings.TrimSpace(dep.WorkspaceRoot)
		if depWS == "" {
			depWS = currentWS
		} else if abs, err := filepath.Abs(depWS); err == nil {
			depWS = abs
		}
		depKey := depWS + "::" + dep.WorkItemID
		if depKey == targetKey {
			return fmt.Errorf("work item dependency cycle detected via %s (%s)", dep.WorkItemID, depWS)
		}
		if !HasWorkflowDB(depWS) {
			continue
		}
		next, err := s.GetWorkItem(ctx, depWS, dep.WorkItemID)
		if err != nil || next == nil {
			continue
		}
		if err := s.checkWorkItemCycle(ctx, depWS, next, targetKey, visited); err != nil {
			return err
		}
	}
	return nil
}

// FindWorkspaceForWorkItem locates the registered workspace containing workItemID
// without creating workflow.db files in workspaces that do not already have one.
func (s *SQLiteService) FindWorkspaceForWorkItem(ctx context.Context, preferredWorkspace, workItemID string) (string, error) {
	trimmedID := strings.TrimSpace(workItemID)
	if trimmedID == "" {
		return strings.TrimSpace(preferredWorkspace), nil
	}
	if pref := strings.TrimSpace(preferredWorkspace); pref != "" && HasWorkflowDB(pref) {
		if wi, err := s.GetWorkItem(ctx, pref, trimmedID); err == nil && wi != nil {
			return pref, nil
		}
	}
	workspaces, err := ListRegisteredWorkspaces()
	if err != nil {
		return strings.TrimSpace(preferredWorkspace), nil
	}
	for _, ws := range workspaces {
		if !HasWorkflowDB(ws) {
			continue
		}
		if wi, err := s.GetWorkItem(ctx, ws, trimmedID); err == nil && wi != nil {
			return ws, nil
		}
	}
	return strings.TrimSpace(preferredWorkspace), nil
}

func isEditableWriter(n TaskNode) bool {
	return n.CanEditFiles && (n.NodeKind == NodeKindTask || n.NodeKind == NodeKindPhase)
}

func isTraversableNonEditable(n TaskNode) bool {
	if n.CanEditFiles {
		return false
	}
	return n.NodeKind == NodeKindVerify || n.NodeKind == NodeKindTask || n.NodeKind == NodeKindPhase
}

// RemediationWriterCandidates returns the nearest upstream editable writers for
// targetID without crossing protected gate boundaries (merge_gate, review).
func RemediationWriterCandidates(nodes []TaskNode, edges []TaskEdge, targetID string) []TaskNode {
	nodeByID := make(map[string]TaskNode, len(nodes))
	parents := make(map[string][]string, len(edges))
	for _, n := range nodes {
		nodeByID[n.ID] = n
	}
	for _, e := range edges {
		parents[e.ToNodeID] = append(parents[e.ToNodeID], e.FromNodeID)
	}
	seen := map[string]bool{}
	var candidates []TaskNode
	var findWriters func(string)
	findWriters = func(cur string) {
		if seen[cur] {
			return
		}
		seen[cur] = true
		n, ok := nodeByID[cur]
		if !ok {
			return
		}
		if isEditableWriter(n) {
			candidates = append(candidates, n)
			return
		}
		if isTraversableNonEditable(n) {
			for _, p := range parents[cur] {
				findWriters(p)
			}
		}
	}
	for _, p := range parents[targetID] {
		findWriters(p)
	}
	return candidates
}

// reviewUpstream traverses eligible non-editable dependencies (stopping at
// protected gate boundaries) to find nearest editable writers, routes findings
// by OwnedPathPrefixes when available, and invalidates verification steps on
// each selected path.
func reviewUpstream(d *WorkItemDetail, id string, verdict *ReviewVerdict) map[string]bool {
	candidates := RemediationWriterCandidates(d.Nodes, d.Edges, id)
	if len(candidates) == 0 {
		return map[string]bool{}
	}

	selected := selectRemediationWriters(candidates, verdict)
	if len(selected) == 0 {
		return map[string]bool{}
	}

	nodes := make(map[string]TaskNode, len(d.Nodes))
	parents := make(map[string][]string, len(d.Edges))
	for _, n := range d.Nodes {
		nodes[n.ID] = n
	}
	for _, e := range d.Edges {
		parents[e.ToNodeID] = append(parents[e.ToNodeID], e.FromNodeID)
	}

	// Mark selected writers and verification steps along paths from selected writers to review.
	reachesSelected := map[string]bool{}
	reopen := map[string]bool{}
	var mark func(string) bool
	mark = func(cur string) bool {
		if ok, done := reachesSelected[cur]; done {
			return ok
		}
		reachesSelected[cur] = false
		n, ok := nodes[cur]
		if !ok {
			return false
		}
		if isEditableWriter(n) {
			if selected[cur] {
				reachesSelected[cur] = true
				reopen[cur] = true
			}
			return reachesSelected[cur]
		}
		if isTraversableNonEditable(n) {
			hit := false
			for _, p := range parents[cur] {
				if mark(p) {
					hit = true
				}
			}
			reachesSelected[cur] = hit
			if hit && (n.NodeKind == NodeKindVerify || n.VerifySpec != nil) {
				reopen[cur] = true
			}
		}
		return reachesSelected[cur]
	}
	for _, p := range parents[id] {
		mark(p)
	}
	return reopen
}

func selectRemediationWriters(candidates []TaskNode, verdict *ReviewVerdict) map[string]bool {
	if len(candidates) == 0 {
		return nil
	}
	paths := RemediationFilePaths(verdict)
	if verdict != nil && len(paths) == 0 {
		return nil
	}
	all := make(map[string]bool, len(candidates))
	for _, w := range candidates {
		all[w.ID] = true
	}
	if verdict == nil {
		return all
	}
	var scoped, unscoped []TaskNode
	for _, w := range candidates {
		if len(w.OwnedPathPrefixes) > 0 {
			scoped = append(scoped, w)
		} else {
			unscoped = append(unscoped, w)
		}
	}
	if len(scoped) == 0 {
		return all
	}
	selected := map[string]bool{}
	for _, file := range paths {
		matched := false
		for _, w := range scoped {
			if matchesOwnedPrefix(file, w.OwnedPathPrefixes) {
				selected[w.ID] = true
				matched = true
			}
		}
		if !matched {
			if len(unscoped) > 0 {
				for _, w := range unscoped {
					selected[w.ID] = true
				}
			} else {
				return nil
			}
		}
	}
	return selected
}

// ShortCircuitReviewNode halts a pending review node to blocked/human-gate when
// host remediation detects an unchanged or previously rejected tree before
// intermediate verification runs.
func (s *SQLiteService) ShortCircuitReviewNode(ctx context.Context, workspaceRoot, workItemID, nodeID, reason string, handoff *NodeHandoff) (AdvanceNodeResult, error) {
	detail, err := s.GetWorkItem(ctx, workspaceRoot, workItemID)
	if err != nil {
		return AdvanceNodeResult{}, err
	}
	if detail == nil {
		return AdvanceNodeResult{}, fmt.Errorf("work item not found: %s", workItemID)
	}
	if detail.ArchivedAt != "" || !IsRetryableWorkItemStatus(detail.Status) {
		return AdvanceNodeResult{}, fmt.Errorf("work item %s (status=%s) cannot short-circuit review", detail.ID, detail.Status)
	}
	var node *TaskNode
	for i := range detail.Nodes {
		if detail.Nodes[i].ID == strings.TrimSpace(nodeID) {
			node = &detail.Nodes[i]
			break
		}
	}
	if node == nil {
		return AdvanceNodeResult{}, fmt.Errorf("node not found: %s", nodeID)
	}
	if node.NodeKind != NodeKindReview || node.Status != NodePending || strings.TrimSpace(node.ExecutionToken) != "" {
		return AdvanceNodeResult{}, fmt.Errorf("review node %s cannot be short-circuited (status=%s)", node.ID, node.Status)
	}
	if handoff != nil {
		cp := *handoff
		cp.Status = "blocked"
		handoff = &cp
	}
	return s.commitNodeTransition(ctx, workspaceRoot, detail, node, "", NodeBlocked, node.RetryCount, nil, handoff, DecisionHumanGate, reason)
}

// ResumeReview preserves the cycle budget. External edits need fresh
// verification, while a previously rejected tree still needs an editor.
func (s *SQLiteService) ResumeReview(ctx context.Context, root string, d *WorkItemDetail, n *TaskNode, tree string, editable bool) (AdvanceNodeResult, error) {
	if n.NodeKind != NodeKindReview || (n.Status != NodeBlocked && n.Status != NodeFailed) || strings.TrimSpace(n.ExecutionToken) != "" || n.Handoff == nil || tree == "" {
		return AdvanceNodeResult{}, fmt.Errorf("cannot resume review %s", n.ID)
	}
	h := n.Handoff
	count := n.RetryCount
	decision := DecisionContinue
	if h.HasRejectedTree(tree) {
		v := h.ReviewVerdict
		if !editable || count >= n.MaxRetries || v.Validate() != nil || v.Verdict != "changes-requested" || len(reviewUpstream(d, n.ID, v)) == 0 {
			return AdvanceNodeResult{Decision: DecisionHumanGate, Reason: "Review tree unchanged: " + h.Summary}, nil
		}
		count++
		decision = DecisionRetry
	}
	return s.commitNodeTransition(ctx, root, d, n, "", NodePending, count, nil, h, decision, "resume review")
}
