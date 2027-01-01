---
name: harmostes
description: "Operate harmostes — the Kubernetes-native orchestration platform where the fleet's agentic workflows end up and run: deterministic operations + agentic reasoning as templated workflows on a worker pool. ENFORCE its single supported implementation path. Use when creating, deploying, triggering, monitoring, or removing workflows; authoring templates; debugging workflow failures; reviewing changes that touch workflow machinery (kernel, chart, templates, k8s-config, docs); or any question about how harmostes works. Core job: drift prevention — workflows are implemented exactly one way."
---

# Harmostes — Workflow Orchestration Platform

Harmostes is **the orchestration tool the fleet's agent workflows end up on**:
unattended agentic work — PR review, fork maintenance, wiki and code-graph
maintenance — is authored as a Template, runs as a Workflow instance on the
worker pool, and is recorded as Attempts. The **skills are the agent brains
inside** those workflows; harmostes schedules, executes and validates them.
Workflows are CRs (`Workflow`, `harmostes.dev/v1alpha1`): trigger via Dapr
pub/sub (ACK/NACK, at-least-once), execute as typed graphs (`prepare → agent →
gate → deploy`). Model first: [How Harmostes Works](https://github.com/Harmostes/harmostes/wiki/How-Harmostes-Works).

## THE single supported way (memorize this)

One creation surface, two template provenance classes (ADR-0012, 2026-12-16):

`TEMPLATE (Harmostes/templates/<t>/template.yaml, Flux — or a cluster-native CR
saved from the UI) → INSTANCE (thin {templateRef, source, config}, born
disabled, owner-stamped) → SURFACE (UI /workflows/new)`

- **Repo-delivered templates** are code in `Harmostes/templates` (one dir per
  template: `template.yaml` + payload), delivered by Flux; `spec.source` names
  repo + path (drives MR-bridge propose and landing webhooks). The live CR is
  Flux-owned — in-cluster edits are refused loudly. **Agents are the expected
  change driver**; the MR-bridge propose is the human escape hatch.
- **Cluster-native templates** are authored in the UI (canvas, inspector, raw
  YAML — one Template Document, projections only): Save = CR write, revisioned.
  **Export** is the sole UI path into the repository (Flux adopts the
  same-named CR; the class flips to repo-delivered).
- **Instances** are created in the UI and nowhere else: thin CRs holding only
  `{templateRef, source, config}` (config limited to `spec.scope`), **born
  `spec.disabled: true`**, `harmostes.dev/owner` stamped server-side, reads
  owner-scoped. The fork-maintenance fleet still ships its instances from
  k8s-config (`workflow-instance-*.yaml`, owner-labeled) — a legacy exception.

**The invariant:** *every workflow carries `harmostes.dev/owner`; a workflow
invisible to its owner must not exist.* Ad-hoc `kubectl apply` of an owner-less
Workflow CR is drift. Resolution (template merge, per-key overlay) happens at
every point of use: [references/drift-contract.md](references/drift-contract.md).

**Reject any PR/MR that:** re-adds example Workflow CR YAML or any YAML/GitOps
creation flow; creates Workflow CRs from anything but the UI; fattens an instance
with a duplicated pipeline shape; puts templates, payloads or CRD bytes into
k8s-config; re-renders WorkflowTemplates from the chart; reintroduces a Go-side
gate/archetype catalog; hardcodes instance-config keys in the creation form;
pins a model or another decision value in the kernel or a template. A change
that passes tests but leaves any check red is **not done**.

## Where decisions live (the three-tier boundary)

The kernel ships logic and documentation only. Decision values (models, windows,
timeouts, budgets, fix bounds) live in **k8s-config** and flow in via
HelmRelease values; `chart/values.yaml` carries empty defaults + `required` on
purpose (`scripts/boundary-guard.sh` fails a default). **One model decision**:
k8s-config `worker.agentModel` → the chart-rendered `harmostes-agent-settings`
ConfigMap, consumed by worker pool, templates and fork resolver — never a
per-workflow pin. Precedence: AgentProfile windows → template model →
`HARMOSTES_AGENT_MODEL`, pinned once into `wf.Spec.Agent.Model`.

## The suite: CLI and MCP are the canonical surfaces (ADR-0024)

`harmostes` CLI and `harmostes mcp` (18 stdio tools, generated from the ops
registry; ADR-0025/0026) are canonical — CLI/MCP first, raw `kubectl` only for
what the suite lacks. Verbs: `workflow list|get|trigger · attempt
list|get|logs|wait · template list|get · graph query|context|diff|gc|status ·
connectionprofile list|get · agentprofile list|get`. Mechanics:
[references/suite.md](references/suite.md).

## The Knowledge system (ADR-0028)

The **Knowledge Store** is kernel-embedded (one SQLite file per Knowledge Scope
on the PVC; FTS5, enola code graphs, facts/claims) and is the **machine
domain** — humans never write it; the **wiki is the human domain**, mirrored
one-way (wiki → store). Query the graph over MCP — `graph_status` first, then
`graph_query` / `graph_context` / `graph_diff` / `graph_gc`. Pin a revision;
returns are `file:line` **pointers**, never source. Contract and budgets:
[references/knowledge.md](references/knowledge.md).

## Common operations

**Create a workflow (the only way)** — UI → **Workflows → New Workflow**
(`/workflows/new`): pick a template, supply name (`{gate}-{targetSlug}`),
schedule, scope; the owner is stamped from your session. No fitting template:
change a repo-delivered **template** via PR to `Harmostes/templates`, or author
a cluster-native one in the UI — never a fat instance, never YAML.

**Trigger / toggle / delete** — UI actions on the workflow detail page; from a
shell or agent: `harmostes -n harmostes workflow trigger <name>` (arms a unique
`trigger-revision`; `workflow get`'s TRIGGER field answers "did it land?").

**Monitor & debug** — `workflow list` · `attempt list <workflow>` · `attempt
wait <attempt>`. An attempt IS the run (ADR-0007); phases: attempt `reconciling`
→ `validated`/`failed`/`superseded`, runs `running` → `succeeded`/`failed`,
envelope `ok`/`failed`/`skipped`. The UI observes (Live · Runs · Workflows ·
Knowledge) **and** authors templates. Red or pending-CI gate holds are healthy —
only `ingress may be lost` rows deserve a second look
([references/queries.md](references/queries.md)).

## The gate-centric model

A workflow's **template** determines its structure; naming `{gate}-{targetSlug}`.
Registry (`Harmostes/templates`): `pr-review` (`pr-fetch` → agent → gate →
`post-review`) · `fork-maintenance` (`fork-sync` → noop → noop, agent off, plus
the conflict resolver Deployment) · `code-graph` (`clone` → `codegraph`,
per-SHA) · `wiki-maintenance` (`clone` → `wiki-import` → `store-validate`) ·
`noop` (deterministic passthrough). `wiki-lint` is retired.

## Where things live

| Artifact | Location |
|----------|----------|
| **Instances** | UI (`/workflows/new`, inert); legacy fork fleet in `k8s-config/platform/harmostes/workflow-instance-*.yaml` |
| **Templates** | `Harmostes/templates/<name>/` (Flux) or cluster-native CRs saved from the UI |
| **Kernel / chart** | `Harmostes/harmostes`; chart `oci://ghcr.io/harmostes` |
| **Decisions** | `k8s-config/platform/harmostes/` (values, `config/overlays/{prod,dev}`) |
| **Docs** | `Harmostes/harmostes.wiki` |

Namespace `harmostes` @ `admin@talosoci` · UI `harmostes.rezus.cloud` (Authentik
SSO) · Dapr topic `harmostes-triggers` (`pubsub.redis` on Valkey) · images
`ghcr.io/harmostes/harmostes-*`. The worker image carries `harmostes-worker`,
`harmostes-agent` (the standalone primitive: `task --skill --model --tools
--workdir --task-file --gate --max-fixes --log --timeout`) and `harmostes`;
`harmostes.py` is deleted (v1.12.46).

## Versions and releases (ADR-0020)

Every merge bumps the patch and ships — `feat:` included; conventional PR titles
are mandatory (the title is the squash commit; an unparseable title never ships).
Minors only via milestone closure (`Release-As`, owner-gated); never hand-craft
a release PR. `chart/values.yaml skills.rev` must equal the `.agents` gitlink.

## Canonical documentation

Model **How-Harmostes-Works** · **Managing-Workflows** · field contract
**Templates-and-Instances** · depth: Architecture, Graph-Native-Workflows,
Gate-Catalog, Workflow-CRD-Reference, Configuration-Contract; ADRs 0006–0010,
0012 (provenance classes), 0020 (releases), 0024/0025 (ops core, generated
surfaces), 0026 (MCP rail), 0028 (Knowledge system); glossary `CONTEXT.md`.

## Relationship to other skills

**`dev-workflow`** governs changes to the harmostes codebase (the review it arms
runs as a harmostes workflow); **`pr-review`** / **`fork-maintenance`** /
**`llm-wiki`** are the agent brains inside these workflows. **This is where the
fleet's agent workflows end up:** unattended agentic work becomes a template +
workflow instance here — not a script, cron box or CI job.
