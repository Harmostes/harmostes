# The Knowledge system — store, scopes, code graphs (ADR-0028)

Load this when querying the Knowledge Store, reading a code graph, or reasoning
about the machine/human knowledge split.

## Two sealed domains

- **Machine domain — the Knowledge Store.** Facts, claims, Code Graphs, recall
  indexes. Kernel-embedded: one SQLite file per Knowledge Scope on the PVC
  (`harmostes-knowledge`, `modernc.org/sqlite` + FTS5, recursive-CTE traversal).
  **Fully autonomous — humans never write it, never resolve its conflicts.**
  The UI observes it read-only.
- **Human domain — the wiki.** Minimal, high-level prose; the system of record
  for the human layer. The store **never writes** the wiki; the mirror is
  **one-way (wiki → store)**.
- **The lever:** a human corrects knowledge by editing the wiki page; the
  import picks it up and the store adapts.
- Claims from wiki pages carry human authority; within a class newer provenance
  wins; the loser is never deleted — it stays annotated `superseded by`.

## Code graphs

The **template registry** produces the graphs — `code-graph` (clone → codegraph,
one snapshot per repo+SHA) and `wiki-maintenance` (clone → wiki-import →
store-validate). A snapshot is keyed repo + SHA; a re-ingest of a moved branch
loads the delta. **Start with `graph_status`**; the store is co-located, never
reached over a network.

## Serving over MCP (ADR-0024/0025/0026)

- `graph_status` — what is ingested for a repo: revisions, counts, import age,
  the code-graph workflow watching it. Start here when you do not know a pin.
- `graph_query` — `overview | entity | search | routes | deps | callers |
  callees | impact | path | implementations | unresolved | context |
  dead-code | cycles | affected | diff` (per-SHA).
- `graph_context` — bounded neighbourhood dossier: subject + neighbours grouped
  by direction/kind inside a deterministic character budget.
- `graph_diff` — revision-to-revision set difference.
- `graph_gc` — retention; `keep` is a k8s-config decision value — **dry-run
  first**.

**Pin a revision** (`<sha12>` from `graph_status`; an armed review session
injects `RIG_EXPECTED_SHA` for the reviewed repo). The store holds locations and
descriptions, **never source**: `context` returns `file:line` **pointers** —
read your own checkout.

**Budgets are deterministic and say what was cut** (`truncated` +
`truncatedReason` `budget` / `subject-exceeds-budget`). An empty answer with a
`note` (kinds searched, vocabulary present) is honest, not evidence of absence,
and refusals name the next step.

## Retired

`Architecture.md`, `model.c4`, `rig.db` as shipped artifacts, the `arch-sync`
pipeline and the `wiki-lint` template (arch-sync retired with them). Architecture
renders from the store in the UI; agents query per-SHA graphs via `graph_query`.
