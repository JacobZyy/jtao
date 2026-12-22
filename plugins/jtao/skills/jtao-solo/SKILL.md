---
name: jtao-solo
description: >-
  Launch, inspect, pause, stop, or resume detached background Solo loops.
  Activate when the user explicitly requests jtao-solo or when thread or
  coordinator instructions (such as <t3_assistant_coordinator> or
  <t3_bug_investigation>) direct you to dispatch code changes through jtao.
  Do NOT trigger automatically for ordinary ad-hoc coding, debugging, or Q&A
  without such instructions.
---

# jtao Solo Mode (Detached Background Loop)

Always pass the current repository's absolute path as `workspace_root` on every `jtao` MCP tool call. Never block the chat turn by running `jtao solo run` synchronously in shell — always use the non-blocking `scheduler_*` MCP tools.
During implementation, follow repository standards first and apply personal guidelines (`jt-code-philosophy` / `~/.jtao/standards.md`) when available.

## Routing User Intent

1. **Check progress / logs**: call `scheduler_status` (optionally with `run_id` or `work_item_id`; `workspace_root` can be omitted when `work_item_id` is provided). Report current status, worker liveness (`liveProcess`), iteration progress, WorkItem node states, and relevant `logTail` excerpt if blocked or failed.
2. **Stop a running Solo loop**: call `scheduler_stop` (pass `immediate: true` if the user wants it terminated immediately rather than waiting for the current turn to finish).
3. **Resume a stopped, blocked, waiting, or orphaned run**: call `scheduler_resume` (set `unattended: true` when requested, or `ignore_dependencies: true` to bypass waiting).
4. **Start a new background Solo run**:
   - **Single-repo rule**: one WorkItem edits only one repository (`workspace_root`). A WorkItem may stage artifacts in the current repository and run local install or sync commands (e.g. `skills-manager-cli` or `jtao deploy install`) as long as it does not edit files in other Git repositories (use `local_only` for delivery without a push). If the task spans multiple repositories (e.g. backend contract change → frontend sync/UI), create separate per-repo WorkItems and link the downstream WorkItem via `depends_on: [{ workspace_root, work_item_id, require: "done" | "pushed", reason: "..." }]`, then call `scheduler_solo_start` on both — the downstream run will wait cleanly in `waiting` state and create its worktree only after upstream completes.
   - **Dependency discipline (`depends_on`) — default to parallel**:
     - Solo runs execute inside isolated git worktrees with AI merge integration (`merge_gate`) by default. Another active or running WorkItem in the same repo is **NOT** a reason to add `depends_on`.
     - Add `depends_on` (with a concrete `reason`) **only** when this WorkItem genuinely requires upstream code/contracts first: (1) cross-repo API/DTO contract prerequisite, (2) structural/semantic prerequisite (e.g. upstream deletes/renames/extracts a shared hook, component, or DTO), or (3) heavy phased refactor of the exact same core source file.
     - **Do NOT** add `depends_on` for unrelated same-repo tasks or when overlap is limited to appending cases to a shared/monolithic test file — let worktree + AI merge handle test merges.
     - **Never tail-chain blindly**: if you truly must serialize on a specific source file, depend on the exact upstream WorkItem touching that source file (forming parallel DAG branches), not merely the most recently created active WorkItem.
   - First call `workflow_status` to see whether an unfinished active WorkItem already matches the user's request (do **not** treat an unrelated active WorkItem as an automatic `depends_on` parent).
   - If no matching WorkItem exists, create one via `workflow_work_create` (`set_active: true`, `export_markdown: true`) with clear node objectives and `acceptance`.
   - When available, jtao automatically captures `T3CODE_THREAD_ID` as the WorkItem's origin session. Omit provider-specific conversation IDs.
   - **Layer 1 — Coding nodes (`node_kind: task`).** Use the repository's native Layer 3 Stop Hook for incremental validation at the end of each turn when the hook is configured. Debug with a specific test file or `-t` / `--testNamePattern`. Keep any task-level `verify_spec` scoped to that node's acceptance criteria and avoid duplicating checks already run by the Stop Hook.
   - **Layer 2 — Final verification (`node_kind: verify`).** If repository-wide checks are required, put them in a single final verify node that depends on all coding nodes. Set a concrete `verify_spec` for the full suite and other repository-wide checks. The host runs the command through `verify_slots` (one concurrent verification by default) and records the receipt.
   - For multi-file features and refactors, opt into a read-only `node_kind: review` after verification to check both standards and spec compliance. For feature, bugfix or refactor blueprints, set `dual_axis_review: true` (CLI `--dual-axis-review`). Keep small tasks on `single`.
   - Put `jtao standards check` in the Layer 2 verify node's `verify_spec` (e.g. `{"command":"jtao","args":["standards","check"]}`) only when Layer 3 Stop Hooks do not already run it. Never duplicate hook checks.
   - Prefer `command + args + env` for `verify_spec`. Pass literal arguments in an array and optional environment overrides in a string map, as in `{"command":"pnpm","args":["exec","eslint","src/**/*.ts"],"env":{"CI":"true"},"expectedExitCode":0}`. Keep secrets out of the persisted spec.
   - Never add `/bin/zsh -c` or `fish -c` just to set variables or pass wildcard patterns. If shell syntax is essential, quote or escape literal `*` and `?`. WorkItem creation rejects unquoted wildcards in those scripts.
   - Call `scheduler_solo_start` (non-blocking). Set:
     - `unattended: true` when the user wants unattended / overnight / hands-off pacing (quota, cadence backoff, quiet stop, read-only safe-bypass).
     - Worktree isolation + repo setup (`.jtao/worktree-setup.sh` / `.codex/environments/environment.toml`) + auto-commit, automatic local/remote-upstream rebase integration, and isolated conflict auto-resolution with verification re-runs (stopping only on genuine business-logic conflicts) are enabled by default in git repos; pass `isolation_mode: "direct"` only when the user explicitly wants edits directly in the primary workspace or when the current session is already running inside a dedicated worktree and should not create a nested worktree.
     - `max_iterations` / `provider` (`codex` default, or `claude`) if specified by the user.
   - Immediately report `runId`, `workItemId`, `pid`, `status`, and `logPath`, and remind the user they can keep working or come back anytime and ask for status / stop / resume right in chat.
