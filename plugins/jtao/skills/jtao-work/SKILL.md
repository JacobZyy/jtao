---
name: jtao-work
description: >-
  Manage interactive WorkItem DAGs with verification receipts.
  Activate when the user explicitly requests jtao-work or when thread or
  coordinator instructions (such as <t3_assistant_coordinator> or
  <t3_bug_investigation>) direct you to dispatch code changes through jtao.
  Do NOT trigger automatically for ordinary ad-hoc coding, debugging, or Q&A
  without such instructions.
---

# jtao Work Mode (Interactive WorkItem DAG)

Always pass the current repository's absolute path as `workspace_root` on every `jtao` MCP tool call.
During implementation, follow repository standards first and apply personal guidelines (`jt-code-philosophy` / `~/.jtao/standards.md`) when available.

## When to Use

Use this mode for interactive, receipt-verified WorkItems when the user explicitly requests `$jtao-work` or thread or coordinator instructions direct you to dispatch code changes through `jtao`.

## Workflow

1. **Single-repo boundary, dependency discipline & cross-repo chaining**:
   - One WorkItem MUST edit only its own repository (`workspace_root`) so sandbox and worktree isolation stay clean. A WorkItem may stage artifacts in the current repository and run local install or sync commands (e.g. `skills-manager-cli` or `jtao deploy install`) as long as it does not edit files in other Git repositories (use `local_only` for delivery without a push).
   - When a user requirement spans multiple repositories (for example, adding a backend DTO field in repo A and syncing/consuming it in frontend repo B), split it into separate per-repo WorkItems: create the upstream WorkItem first, then pass `depends_on: [{ workspace_root: "<repoA>", work_item_id: "<upstreamId>", require: "done" | "pushed", reason: "..." }]` when creating the downstream WorkItem.
   - **Only declare `depends_on` for genuine prerequisites** (cross-repo contract, shared abstraction/removal prerequisite, or heavy refactor of the exact same core source file) and state the concrete `reason`. Do **not** chain unrelated same-repo WorkItems just because another run is active or touches a shared test file, and never tail-chain blindly onto the latest active WorkItem instead of the exact upstream modifying the same source file.
   - When available, jtao automatically captures `T3CODE_THREAD_ID` as the WorkItem's origin session. Omit provider-specific conversation IDs.
2. **Inspect existing state**: call `workflow_status` first (`workspace_root` may be omitted when `work_item_id` is given — jtao searches registered workspaces automatically).
   - If the user asks about status or wants to continue the active WorkItem, show the DAG state, ready nodes, and `DoneGate` summary.
   - If starting a new requirement, create a WorkItem with `workflow_work_create` (`set_active: true`, `export_markdown: true`). Prefer concrete custom `nodes` with `depends_on`, `acceptance`, and real `verify_spec` commands (`go test`, `pnpm test`, `pytest`, etc.) when the task has clear steps; otherwise choose a blueprint (`feature`, `bugfix`, `refactor`, `security`, or `single`).
   - For multi-file features and refactors, opt into a read-only `node_kind: review` after verification to check both standards and spec compliance. For feature, bugfix or refactor blueprints, set `dual_axis_review: true` (CLI `--dual-axis-review`). Keep small tasks on `single`.
   - Put `jtao standards check` in the Layer 2 verify node's `verify_spec` (e.g. `{"command":"jtao","args":["standards","check"]}`) only when Layer 3 Stop Hooks do not already run it. Never duplicate hook checks.
   - Prefer `command + args + env` for `verify_spec`. Pass literal arguments in an array and optional environment overrides in a string map, as in `{"command":"pnpm","args":["exec","eslint","src/**/*.ts"],"env":{"CI":"true"},"expectedExitCode":0}`. Keep secrets out of the persisted spec.
   - Never add `/bin/zsh -c` or `fish -c` just to set variables or pass wildcard patterns. If shell syntax is essential, quote or escape literal `*` and `?`. WorkItem creation rejects unquoted wildcards in those scripts.
3. **Execute step by step**:
   - Call `workflow_node_claim` to claim the next ready node and obtain its one-time `execution_token`.
   - Implement the node's scoped changes directly in the repository.
   - Run real verification through `workflow_receipt_run` with `work_item_id` and `node_id` to obtain a tamper-evident `receipt:<id>`. When the claimed node has a `verifySpec`, copy its exact `command`, `args` and `env`. Pass `cwdRel` as `cwd_rel` when set. Never fabricate pass evidence in prose.
   - Call `workflow_node_submit` with `execution_token`, `status` (`pass` / `blocked` / `needs-input` / `fail`), `summary`, `receipt_id`, and `evidence_refs`.
4. **Pause or hand off cleanly**:
   - When pausing mid-WorkItem, call `session_checkpoint` with `work_item_id`, summary, and next actions.
   - If the user wants the remaining nodes finished unattended in the background, suggest invoking `$jtao-solo` (sequential loop) or `$jtao-team` (parallel multi-role DAG).
