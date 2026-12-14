---
name: jtao-workflow
description: Use jtao MCP workflow tools to manage WorkItem task DAGs, claim nodes with execution tokens, run real verification receipts, and advance tasks cleanly.
---

# jtao Workflow Skill

Use the `jtao` MCP workflow tools for structured, receipt-verified delivery:

1. **Check or start work**: call `workflow_status` to inspect the active WorkItem, or `workflow_work_create` to define tasks with dependencies and optional verification commands.
   - Prefer `command + args + env` for `verify_spec`. Pass literal arguments in an array and optional environment overrides in a string map, as in `{"command":"pnpm","args":["exec","eslint","src/**/*.ts"],"env":{"CI":"true"},"expectedExitCode":0}`. Keep secrets out of the persisted spec.
   - Never add `/bin/zsh -c` or `fish -c` just to set variables or pass wildcard patterns. If shell syntax is essential, quote or escape literal `*` and `?`. WorkItem creation rejects unquoted wildcards in those scripts.
2. **Claim the current node**: call `workflow_node_claim` to receive the active node contract and its one-time `execution_token`.
3. **Produce real verification evidence** when the claimed node has a `verifySpec`. Call `workflow_receipt_run` with `work_item_id`, `node_id` and the exact `command`, `args` and `env` from that spec. Pass `cwdRel` as `cwd_rel` when set. Use the returned `receipt:<id>` as evidence.
4. **Advance the graph**: call `workflow_node_submit` with `execution_token`, status (`pass` or `blocked`), real `evidence_refs` / `receipt_id`, and handoff summary.
5. **Hand off to background execution**: any unfinished WorkItem in `jtao` can be continued unattended via `scheduler_solo_start` / `scheduler_team_start` MCP tools (or `jtao solo run --work-item <id>`).
