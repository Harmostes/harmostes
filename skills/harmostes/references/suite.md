# The suite: CLI and MCP (ADR-0024)

Harmostes ships as a suite — one ops core (`internal/ops`), three surfaces
over it. Tools are mechanics; SKILL.md is judgment; this file is the
mechanics detail.

## Preference order

`harmostes` CLI / MCP tools first; raw `kubectl` only for what the suite
lacks (event plumbing, deployments, RBAC). The suite codifies the old
incantations — trigger = the same `trigger-revision` annotation, attempt
reads = the same CR queries, logs = the same attempt-labeled pods — one
implementation, drift impossible by construction.

## CLI

Kubeconfig-driven (sees what the kubeconfig sees). Globals on every
command: `-n/--namespace`, `--context`, `--kubeconfig`, `-o table|json`.
Exit codes: 0 ok, 1 error, 2 usage. Flags and positionals interleave.

| Verb | Replaces |
|---|---|
| `workflow list` | `kubectl get workflow.harmostes.dev -n ns` (+ gate, trigger-pending) |
| `workflow get <n>` | `-o jsonpath` status scrapes (+ trigger landed?) |
| `workflow trigger <n>` | `kubectl annotate … trigger-revision` (unique `manual-<unixnano>`) |
| `attempt list [wf]` | attempts CR list + run counts, newest first |
| `attempt get <n>` | runs + node envelopes (the CR ledger tail) |
| `attempt logs <att> <run>` | attempt-labeled pod discovery + clientset tails; recycled pod → session drawer |
| `attempt wait <n>` | poll-until-terminal (validated/superseded/failed) |
| `template list` / `template get <n>` | workflowtemplates scan / declared scope params |
| `connectionprofile list` / `get <n>` | external-system profiles (secret NAMES only) |
| `agentprofile list` / `get <n>` | agent environments: harness, extensions, model windows |
| `graph status <repo>` | ingested revisions for a repo (pin, counts, import age) + the code-graph workflow watching it |
| `graph query <repo> <sha> [op]` | SHA-pinned code-graph read (overview/entity/search/routes/deps/callers/callees/impact/path/implementations/unresolved/context/dead-code/cycles/affected/diff) |
| `graph context <repo> <sha> <target>` | bounded neighbourhood dossier (grouped neighbours, deterministic `--budget`, 500..20000) |
| `graph diff <repo> <shaA> <shaB>` | revision-to-revision graph difference |
| `graph gc [--keep N] [--dry-run]` | scope retention (keep from k8s-config; dry-run first) |

Structure is GENERATED from the ops surface registry (ADR-0025): help
text, verb validation, and MCP tool registration all render from
`internal/ops/registry.go`; a scheme resource without a surface turns
the conformance suite red — hand-in-hand by gate, not by hope.

`-o json` emits the MCP-shaped structs; JSON is contract.

## MCP

`harmostes mcp [-n ns]` — stdio, official go-sdk; tools map 1:1 to the
registry verbs above (`workflow_*`, `attempt_*`, `template_*`, `graph_query`,
`graph_context`, `graph_diff`, `graph_gc`, `graph_status`, `connectionprofile_*`,
`agentprofile_*`). The graph tools need a co-located store (`--knowledge-root`
/ `$HARMOSTES_KNOWLEDGE_DIR`) and the server's `Instructions` field carries the
short graph contract (pin a revision, pointers not source, budget/truncation).
Configure: `pi mcp add harmostes -- harmostes mcp -n harmostes`. Scoping is
kubeconfig scoping; failures surface as tool errors with the sentinel text
(`not found: workflow "x" in namespace "y"`).

## Kernel internals stay kubectl

Worker/controller logs, Dapr plumbing, RBAC, Helm/Flux — the suite is
CR-shaped, not deploy-shaped. See [queries.md](queries.md) for the full
CR cookbook behind these verbs.

Wiki: [CLI-Reference](https://github.com/Harmostes/harmostes/wiki/CLI-Reference) ·
[MCP-Tools-Reference](https://github.com/Harmostes/harmostes/wiki/MCP-Tools-Reference) ·
[ADR-0024](https://github.com/Harmostes/harmostes/wiki/ADR-0024-One-Ops-Core-Three-Surfaces).
