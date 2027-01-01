# Query cookbook — attempts, runs, jobs, pods, UI

Load this when inspecting run state or debugging execution.

## Model first

An attempt IS the graph execution (ADR-0007): one Attempt CR per run; each
node execution inside it is a **run** recorded in `status.runs` (and its
envelope in `status.nodeResults`) — not a pod. Two execution paths feed an
Attempt: pub/sub triggers run a **one-shot worker exec'd by the worker pool**
(`deploy/harmostes-worker-pool`, container `worker`); gate-armed reviews
dispatch a **Job per attempt** (`harmostes.dev/attempt=<name>`, container
`run`). The Attempt CR is the durable spine; Jobs/pods are ephemeral. Query
CRs for state and history, pods only for live logs.

**Durable layer — Attempt CRs (`harmostes.dev/v1alpha1`):**

```bash
# Every attempt: phase + owner + workflow (owner = who may see it in the UI)
kubectl get attempts.harmostes.dev -n harmostes \
  -o custom-columns=NAME:.metadata.name,PHASE:.status.phase,OWNER:.metadata.labels.harmostes\.dev/owner,WF:.metadata.labels.harmostes\.dev/workflow

# All attempts of one workflow (attempt names embed workflow + head SHA:
# attempt-pr-review-rhesadox-0f034bedd3a0)
kubectl get attempts.harmostes.dev -n harmostes -l harmostes.dev/workflow=pr-review-rhesadox

# The run list: one row per node-execution; phase "running" = live position
kubectl get attempt <name> -n harmostes \
  -o jsonpath='{range .status.runs[*]}{.name}{"\t"}{.phase}{"\t"}{.startedAt}{"\t"}{.endedAt}{"\n"}{end}'

# The node-result ledger: per-node state + duration (ms) as the UI's graph
# and timing waterfall render it
kubectl get attempt <name> -n harmostes \
  -o jsonpath='{range .status.nodeResults[*]}{.nodeID}{"\t"}{.runID}{"\t"}{.status}{"\t"}{.durationMs}{"\t"}{.producedAt}{"\n"}{end}'
```

Phase vocabulary: attempt `reconciling` (in progress) → `validated` (a
deterministic claim confirmed the targeted state) / `failed` /
`superseded` (a newer targeted state replaced this one); runs are
`running` → `succeeded`/`failed`. Envelope status: `ok`/`failed`/`skipped`.

**Ephemeral layer — Jobs/pods, keyed by the attempt label (gate-armed
reviews; the pool path logs in the worker-pool pod):**

```bash
kubectl get jobs -n harmostes -l harmostes.dev/attempt=<attempt-name>
kubectl get pods -n harmostes -l harmostes.dev/attempt=<attempt-name> -o wide
kubectl logs -n harmostes -l harmostes.dev/attempt=<attempt-name> -c run --tail=100 -f
```

**Through the UI (owner-scoped reads; port-forward + session header):**

```bash
kubectl port-forward -n harmostes svc/harmostes-ui 18083:8083 &
U="-H X-Authentik-Username:<owner>"   # foreign names 404 — no existence leak
curl -s $U http://127.0.0.1:18083/                            # wall (live rollups)
curl -s $U http://127.0.0.1:18083/runs                        # attempt list
curl -s $U http://127.0.0.1:18083/runs/<attempt>              # detail: graph + claims + transcripts
curl -s $U http://127.0.0.1:18083/runs/<attempt>/runs/<run>/logs        # log fragment (HTML)
curl -s $U http://127.0.0.1:18083/runs/<attempt>/runs/<run>/session     # agent transcript
curl -s $U http://127.0.0.1:18083/runs/<attempt>/runs/<run>/pi-session  # raw pi session JSONL
curl -sN $U http://127.0.0.1:18083/runs/<attempt>/graph/events          # live graph SSE stream
curl -sN $U http://127.0.0.1:18083/api/wall/events                      # live wall SSE stream
```

A foreign or unknown attempt name under `/runs/...` returns the same 404 —
the multi-tenant gate; don't debug it as a routing bug.

## Verification curls (after any workflow-related change)

```bash
# The workflow is visible/operable in the UI (port-forward + session header):
curl -s -H "X-Authentik-Username: <owner>" http://127.0.0.1:18083/workflows | grep <workflow-name>

# Thin instance resolves (detail shows the template's nodes):
curl -s -H "X-Authentik-Username: <owner>" \
  http://127.0.0.1:18083/workflows/<workflow-name> | grep -E "pr-fetch|AGENT|post-review" # template-dependent
```

Plus the no-GitOps-drift check:
`kubectl get workflows.harmostes.dev -n harmostes -o custom-columns=NAME:.metadata.name,OWNER:.metadata.labels.harmostes\.dev/owner`
→ every row has an OWNER (UI-stamped); zero rows = also fine.

## Reading the session lineage (ADR-0010, #367)

PR-scoped pi session lineages: the session store is keyed
`pi-lineage/<repo>~<pr>` in Dapr state — fetch/materialize at run start,
stable `harmostes-<pr>` session id, publish back post-run; resumed runs
get a delta prompt, and the identical prefix gives provider KV-cache
hits across review rounds. The worker also persists a per-attempt copy
in the Dapr state store (`statestore`, Valkey behind it):
`<workflow>:<run>:session` holds the harness transcript JSON (the UI's
session view); `<workflow>:<run>:pi-session` holds only the tiny metadata
blob (`bytes`, `savedAt`, tool-usage counts — the UI's O(1) fork-button
probe, written AFTER the payload); and `<workflow>:<run>:pi-session/data`
holds the redacted pi JSONL as a JSON-quoted string prefixed `gz1:` —
JSON-decode the string, drop the marker, base64-decode, gunzip. Don't
decode that by hand: the UI route
`/runs/<attempt>/runs/<run>/pi-session` already serves the decoded JSONL.

## Kernel internals — worker/controller logs (kubectl)

The suite is CR-shaped, not deploy-shaped: worker/controller logs, Dapr
plumbing, RBAC, Helm/Flux stay raw kubectl.

```bash
kubectl logs -n harmostes deploy/harmostes-worker-pool -c worker --tail=50
kubectl logs -n harmostes deploy/harmostes-controller -c controller --tail=50
# Gate holds at a glance (#512): red/pending-CI holds are healthy — only
# "ingress may be lost" rows deserve a second look:
kubectl logs -n harmostes deploy/harmostes-worker-pool -c worker \
  | grep -E "armed .*\(waiting: (ci |label absent)"
```

Gate-hold log discrimination (#512, release 1.2.0-215+):
`ci red/pending at head (…) — dispatch on green` is the benign armed
hold; `ingress may be lost` (green or unreadable head, no verdict) is
the only class worth a second look — one grep separates them.

## Execution-model details (for debugging)

Controller → Dapr `harmostes-triggers` → worker pool → one-shot worker
(`prepare → agent → gate → deploy`); ACK/NACK, at-least-once delivery
(Redis Streams); single-flight per pod; `detect: changed` skips no-op
runs; Node Result Envelopes + Attempt CRs record history (ADR-0005).

**Dead-dispatch breaker (ADR-0007):** reviews run attempt-scoped Jobs;
N dispatches dying verdictless ⇒ re-arm refused; override by
re-applying the `needs-review` label.

**Review claim is SUBTRACTIVE (#512):**
`harmostes.dev/review-claim=released` marks RELEASED, ABSENCE means
live — never "repair" a live claim by adding a label; a stranded marker
is invisible (holds no slot) and the next candidate arm heals it.

Session lineages (ADR-0010): see the section above.
