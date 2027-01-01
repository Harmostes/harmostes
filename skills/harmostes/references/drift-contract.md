# Drift-prevention contract — piece-by-piece

Load this when reviewing or making changes to the workflow machinery (kernel
PRs, templates PRs, k8s-config MRs, docs). The invariant and the everyday
reject-lens live in SKILL.md; this is the per-piece map.

## The single path, in detail

Point-level detail behind SKILL.md's summary:

- **Repo-delivered templates** are code in `Harmostes/templates/<name>/`:
  `template.yaml` + the payload (task text, vendored plugins, engine scripts,
  checks, hooks, skill). Flux delivers them (`harmostes-templates.yaml`, one
  Kustomization over the monorepo root; `spec.source` names repo + path, branch
  and the landing-webhook secret). The live CR is Flux-owned — in-cluster edits
  are refused loudly, naming the owner. **Agents are the expected change
  driver**; the MR-bridge propose is the human escape hatch. Each template
  carries full executable defaults plus a **`spec.scope`** declaration for every
  instance-config key its prepare plugin consumes (the UI form renders from
  `spec.scope`; creation stores ONLY declared keys in `spec.config`).
- **Cluster-native templates** are authored in the UI (canvas, inspector, raw
  YAML — one Template Document, projections only; the Ownership Boundary is the
  rule that each field is writable through exactly one surface). Save = CR write,
  revisioned by the history recorder. **Export** is the sole UI path into the
  repository — a saved cluster-native template is promoted; Flux adopting the
  same-named CR flips its class to repo-delivered.
- **Instances are inert by default**: a form submit never arms an unattended
  agent loop (`spec.disabled: true`); arming is a deliberate act. Instances are
  created **only in the UI** (`/workflows/new`) and hold only
  `{templateRef, source, config}`. The fork-maintenance fleet's instances still
  ship from k8s-config (`platform/harmostes/workflow-instance-*.yaml`,
  owner-labeled, MR-changed) — legacy exceptions, not the pattern.
- **Owner stamping is server-set** (`v1alpha1.StampOwnerLabel`, `api/v1alpha1/labels.go`,
  from the authenticated session — never client input). Writes require an
  Authentik-authoritative identity; dev identities (`X-Harmostes-Dev-User`)
  write only on servers started with `ui.devWrite` (dev/fixture) and stamp into
  the reserved `dev-<user>` owner namespace — they can never occupy a real
  user's label.
- **Resolution at every point of use**: the worker merges `templateRef` at run
  start (`ApplyTemplateDefaults` in `api/v1alpha1/template.go` — instance-set
  fields win, `spec.config` overlays `prepare.config` per key, nil-safe; applied
  after CR fetch); the UI resolves for rendering (list grouping, detail
  pipeline, graph API). `GET /api/schema` serves the CRDs' OpenAPI schema live —
  the CRD is the only hand-maintained schema in the stack.

History: GitOps creation was dismantled (#291 — produced an owner-invisible
workflow); ADR-0012 rebuilt it with owner stamping (harmostes#414), and its
2026-12-16 amendment split authoring into the two provenance classes.

## Kernel PRs (Harmostes/harmostes)

The UI-only path depends on six load-bearing pieces — changes must keep all six
intact:

| Piece | Where | Must remain |
|---|---|---|
| Creation routes | `internal/ui/server.go` (`GET /workflows/new`, `POST /workflows`, `POST /workflows/{name}/delete`) | Registered, templateRef-only, owner-stamping |
| Owner stamping | `v1alpha1.StampOwnerLabel` (`api/v1alpha1/labels.go`), called from `internal/ui/workflows.go` | Server-set from session, never client input |
| Template resolution | `api/v1alpha1/template.go` (`ApplyTemplateDefaults`) + worker fetch in `cmd/harmostes-worker/main.go` | Field-wise, instance wins, nil-safe; applied after CR fetch |
| Read-path resolution | `internal/ui` (`resolveWorkflow` in list/detail/graph) + creation RBAC in `chart/templates/ui-rbac.yaml` | Thin instances render merged shape; UI SA has workflow create/delete |
| Scope schema | `api/v1alpha1/workflowtemplate_types.go` (`ScopeParam`) + `scopeConfigJSON` in `internal/ui/workflows.go` | The template owns its config dialect: form renders from `spec.scope`, creation stores ONLY declared keys |
| One archetype registry | `internal/ui` (no gateCatalog — deleted; grouping by `templateRef`) | No hardcoded archetype catalogs anywhere; templates are the registry |

**Also reject** any PR that reintroduces a Go-side gate/archetype catalog,
hardcodes instance-config keys in the creation form, copies CRD YAML into
k8s-config (CRDs are single-sourced from the kernel repo via the
`harmostes-crds` Flux source), or puts a model or another decision value into
`chart/values.yaml` or a template.

## Templates PRs (Harmostes/templates)

- The template CR + payload live in `Harmostes/templates/<name>/`; keep the
  directory self-contained (`template.yaml`, payload, tests, `kustomization.yaml`).
- **Kernel pins are per-template state**: a pin bump must ride the sync that makes
  the vendored copy match.
- `spec.source` must point back at this repo + path — it drives the MR-bridge
  propose and the landing webhooks.

## k8s-config MRs

- `platform/harmostes/workflows/` must **not exist** and must not be re-created.
- Templates do NOT live in k8s-config (nor in the chart). They live in
  `Harmostes/templates` or are cluster-native CRs. k8s-config carries **decision
  values**: HelmRelease values and `platform/harmostes/config/overlays/{prod,dev}`
  (AgentProfile windows, fork defs, `worker.agentModel`).
- CRDs: k8s-config holds **zero CRD bytes** — the `harmostes-crds` GitRepository
  + Kustomization source `chart/crds/` from the kernel repo (`prune: false`).

## Documentation changes

- The wiki is the source of truth: [How-Harmostes-Works](https://github.com/Harmostes/harmostes/wiki/How-Harmostes-Works)
  (model), [Templates-and-Instances](https://github.com/Harmostes/harmostes/wiki/Templates-and-Instances)
  (field contract), [Managing-Workflows](https://github.com/Harmostes/harmostes/wiki/Managing-Workflows)
  (operations). Any procedure doc that teaches creating workflows outside the UI
  is drift — fix it, don't follow it.
- Diátaxis: this skill must never contradict the wiki's Managing-Workflows.

## Verification after any workflow-related change

```bash
# 1. Only the UI path created workflows (no GitOps drift):
kubectl get workflows.harmostes.dev -n harmostes \
  -o custom-columns=NAME:.metadata.name,OWNER:.metadata.labels.harmostes\.dev/owner
# → every row has an OWNER (UI-stamped); zero rows = also fine

# 2. The workflow is visible/operable in the UI (port-forward + session header):
kubectl port-forward -n harmostes svc/harmostes-ui 18083:8083 &
curl -s -H "X-Authentik-Username: <owner>" http://127.0.0.1:18083/workflows | grep <workflow-name>

# 3. Thin instance resolves (detail shows the template's nodes):
curl -s -H "X-Authentik-Username: <owner>" \
  http://127.0.0.1:18083/workflows/<workflow-name> | grep -E "pr-fetch|AGENT|post-review" # template-dependent
```

A change that passes tests but leaves any check red is **not done**.
