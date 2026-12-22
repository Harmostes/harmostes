package main

// The MCP surface: the ops core served as MCP tools over stdio (issue
// #996, ADR-0025). Tool REGISTRATION is generated from the surface
// registry — one tool per Capability, description from the table. The
// typed handlers below are semantics (In/Out structs), not structure:
// the handler map must cover every registry capability, and a missing
// entry fails loudly at registration (the conformance test pins it
// earlier). Hosts (pi, …) configure it as a stdio server:
//
//	pi mcp add harmostes -- harmostes mcp -n harmostes
//
// The server sees what the invoking user's kubeconfig sees; scoping is
// kubeconfig scoping.

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Harmostes/harmostes/internal/ops"
)

const mcpUsage = `usage: harmostes mcp [flags]

serve the harmostes operations as MCP tools over stdio. Runs until the
client disconnects. Configure it in an MCP host, e.g.:

  pi mcp add harmostes -- harmostes mcp -n harmostes

tools (generated from the surface registry — see the CLI Reference):
  workflow_list / workflow_get / workflow_trigger
  attempt_list / attempt_get / attempt_logs / attempt_wait
  template_list / template_get
  graph_status / graph_query / graph_context / graph_diff / graph_gc
              (need a co-located store: --knowledge-root or
              $HARMOSTES_KNOWLEDGE_DIR)
  connectionprofile_list / connectionprofile_get
  agentprofile_list / agentprofile_get

flags: -n/--namespace, --context, --kubeconfig`

// ---- tool inputs (schemas inferred; jsonschema tags describe properties,
// json omitempty marks optionals) ----

type nameIn struct {
	Name string `json:"name" jsonschema:"the object name"`
}

type attemptListIn struct {
	Workflow string `json:"workflow,omitempty" jsonschema:"filter by workflow name; empty = all"`
}

type attemptLogsIn struct {
	Attempt string `json:"attempt" jsonschema:"the attempt name"`
	Run     string `json:"run"  jsonschema:"the run name (see attempt_get runs)"`
	Tail    int64  `json:"tail,omitempty" jsonschema:"log tail lines (default 200; 0 = all)"`
}

type attemptWaitIn struct {
	Name           string `json:"name" jsonschema:"the attempt name"`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty" jsonschema:"give-up after this many seconds (default 1800)"`
	PollSeconds    int    `json:"pollSeconds,omitempty" jsonschema:"poll interval in seconds (default 3)"`
}

type graphQueryIn struct {
	Repo      string   `json:"repo" jsonschema:"canonical repo identity (owner/name) the graph was ingested for"`
	SHA       string   `json:"sha,omitempty" jsonschema:"revision pin (7..40 hex) — required unless RIG_EXPECTED_SHA is armed on the server"`
	Op        string   `json:"op,omitempty" jsonschema:"overview (default) | entity | search | routes | deps | callers | callees | impact | path | implementations | unresolved | context | dead-code | cycles | affected | diff"`
	Target    string   `json:"target,omitempty" jsonschema:"entity id (32-hex content hash) or exact name for entity/deps/callers/callees/impact/path/implementations/unresolved/context; search query for search (free text plus optional kind:/path:/language:/generated: filters)"`
	Limit     int      `json:"limit,omitempty" jsonschema:"row cap (default 40, max 200)"`
	Reverse   bool     `json:"reverse,omitempty" jsonschema:"deps only: incoming edges (blast radius)"`
	Depth     int      `json:"depth,omitempty" jsonschema:"impact: reverse BFS depth 1..5 (default 2); context: neighbourhood depth 1..2 (default 1); affected: reverse reachability depth 1..5 (default 1)"`
	To        string   `json:"to,omitempty" jsonschema:"path: destination entity id (32-hex content hash) or exact name; diff: the OTHER revision to compare against (7..40 hex)"`
	Kinds     []string `json:"kinds,omitempty" jsonschema:"optional allowlist: edge kinds for callers/callees/impact/path/implementations/context/cycles/affected; entity kinds for dead-code (replaces the entry-kind exclusion); empty = every kind/default policy"`
	Budget    int      `json:"budget,omitempty" jsonschema:"context only: character budget for the payload, 500..20000 (default 6000)"`
	Files     []string `json:"files,omitempty" jsonschema:"affected only: changed paths (e.g. git diff --name-only) — reverse reachability walks from the entities located in them"`
	TestsOnly bool     `json:"testsOnly,omitempty" jsonschema:"affected only: keep only test entities (kind test, else *_test.* or a test/tests path component)"`
}

type graphStatusIn struct {
	Repo string `json:"repo" jsonschema:"canonical repo identity (owner/name) to inspect"`
}

type graphDiffIn struct {
	Repo  string `json:"repo" jsonschema:"canonical repo identity (owner/name) the graph was ingested for"`
	SHA   string `json:"sha,omitempty" jsonschema:"the BASE revision pin (7..40 hex) — required unless RIG_EXPECTED_SHA is armed"`
	To    string `json:"to" jsonschema:"the OTHER revision to compare against (7..40 hex); both revisions must be ingested"`
	Limit int    `json:"limit,omitempty" jsonschema:"cap per list (default 40, max 200)"`
}

type graphGCIn struct {
	Repo   string `json:"repo,omitempty" jsonschema:"limit to one repo (canonical identity, scope slug, or slug fold); empty = every repo"`
	Keep   int    `json:"keep" jsonschema:"keep the newest N scopes per repo (required, 1..500) — a deployment decision value, never a kernel default"`
	DryRun bool   `json:"dryRun,omitempty" jsonschema:"print the plan, delete nothing (do this first)"`
}

type graphContextIn struct {
	Repo   string   `json:"repo" jsonschema:"canonical repo identity (owner/name) the graph was ingested for"`
	SHA    string   `json:"sha,omitempty" jsonschema:"revision pin (7..40 hex) — required unless RIG_EXPECTED_SHA is armed on the server"`
	Target string   `json:"target" jsonschema:"the subject entity: entity id (32-hex content hash) or exact name"`
	Depth  int      `json:"depth,omitempty" jsonschema:"neighbourhood depth 1..2 (default 1)"`
	Kinds  []string `json:"kinds,omitempty" jsonschema:"optional edge-kind allowlist; empty = every kind"`
	Budget int      `json:"budget,omitempty" jsonschema:"character budget for the payload: 500..20000 (default 6000)"`
}

// ---- tool outputs (thin wrappers where a named envelope helps) ----

type triggerOut struct {
	Workflow       string `json:"workflow"`
	Revision       string `json:"revision"`
	TriggerPending bool   `json:"triggerPending"`
}

func cmdMCP(ctx context.Context, args []string, stdout, stderr io.Writer, newCore coreFactory) int {
	var g globals
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	registerFlags(fs, &g)
	if _, err := parseInterleaved(fs, args); err != nil {
		return usageError(stderr, mcpUsage, "%v", err)
	}
	if fs.NArg() > 0 {
		return usageError(stderr, mcpUsage, "mcp takes no positional args")
	}
	core, err := buildCore(g, newCore)
	if err != nil {
		return fail(stderr, err)
	}
	if err := serveMCP(ctx, core, versionValue); err != nil {
		sayf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

// serveMCP registers the tools and blocks on the stdio transport.
func serveMCP(ctx context.Context, core *ops.Core, version string) error {
	return runMCP(ctx, core, version, &mcp.StdioTransport{})
}

// runMCP is the test seam: same registration over any transport
// (in-memory pairs in the roundtrip test).
func runMCP(ctx context.Context, core *ops.Core, version string, t mcp.Transport) error {
	return serverFor(core, version).Run(ctx, t)
}

// serverFor registers every tool on a fresh server — GENERATING the
// registrations from the surface registry (ADR-0025). The handler map
// must cover every capability; a missing entry fails loudly here (the
// conformance test pins coverage before this can ever run).
func serverFor(core *ops.Core, version string) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "harmostes", Version: version},
		&mcp.ServerOptions{Instructions: mcpServerInstructions})
	handlers := mcpHandlers(core)
	for _, c := range ops.Capabilities() {
		h, ok := handlers[c.MCPTool()]
		if !ok {
			panic("mcp: registry capability " + c.MCPTool() + " has no handler — implementations go hand in hand with the registry")
		}
		h(server)
	}
	return server
}

// mcpHandlers returns one registrar per registry capability, keyed by
// MCPTool name. Each binds the hand-written typed handler.
func mcpHandlers(core *ops.Core) map[string]func(*mcp.Server) {
	return map[string]func(*mcp.Server){
		"workflow_list": func(server *mcp.Server) {
			add(server, "workflow_list",
				"list Workflow instances (what runs) — name, template, mode, gate, trigger-pending",
				func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) ([]ops.WorkflowSummary, error) {
					return core.ListWorkflows(ctx)
				})
		},
		"workflow_get": func(server *mcp.Server) {
			add(server, "workflow_get",
				"one Workflow's status — gate, message, triggerPending, last processed revision",
				func(ctx context.Context, req *mcp.CallToolRequest, in nameIn) (*ops.WorkflowSummary, error) {
					return core.GetWorkflow(ctx, in.Name)
				})
		},
		"workflow_trigger": func(server *mcp.Server) {
			add(server, "workflow_trigger",
				"arm a manual trigger on a Workflow (the controller consumes the revision annotation and starts a run)",
				func(ctx context.Context, req *mcp.CallToolRequest, in nameIn) (triggerOut, error) {
					rev, err := core.TriggerWorkflow(ctx, in.Name)
					if err != nil {
						return triggerOut{}, err
					}
					return triggerOut{Workflow: in.Name, Revision: rev, TriggerPending: true}, nil
				})
		},
		"attempt_list": func(server *mcp.Server) {
			add(server, "attempt_list",
				"list Attempts (the canonical history, ADR-0005) — phase, objective, total runs, newest first",
				func(ctx context.Context, req *mcp.CallToolRequest, in attemptListIn) ([]ops.AttemptSummary, error) {
					return core.ListAttempts(ctx, in.Workflow)
				})
		},
		"attempt_get": func(server *mcp.Server) {
			add(server, "attempt_get",
				"one Attempt in full — recorded runs, node-result envelopes (the CR ledger tail), evidence count",
				func(ctx context.Context, req *mcp.CallToolRequest, in nameIn) (*ops.AttemptDetail, error) {
					return core.GetAttempt(ctx, in.Name)
				})
		},
		"attempt_logs": func(server *mcp.Server) {
			add(server, "attempt_logs",
				"a run's log tail — recycled pods return podGone=true with a pointer to the session store",
				func(ctx context.Context, req *mcp.CallToolRequest, in attemptLogsIn) (*ops.LogResult, error) {
					tail := in.Tail
					if tail == 0 && !hasJSONKey(req, "tail") {
						tail = 200
					}
					return core.AttemptLogs(ctx, in.Attempt, in.Run, tail)
				})
		},
		"attempt_wait": func(server *mcp.Server) {
			add(server, "attempt_wait",
				"block until an Attempt is terminal (validated|superseded|failed) — returns the final detail",
				func(ctx context.Context, req *mcp.CallToolRequest, in attemptWaitIn) (*ops.AttemptDetail, error) {
					return core.WaitAttempt(ctx, in.Name,
						secondsOrDefault(in.TimeoutSeconds, ops.DefaultWaitTimeout),
						secondsOrDefault(in.PollSeconds, ops.DefaultWaitPoll))
				})
		},
		"template_list": func(server *mcp.Server) {
			add(server, "template_list",
				"list WorkflowTemplates (what can run) — description, prepare/agent/deploy identity",
				func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) ([]ops.TemplateSummary, error) {
					return core.ListTemplates(ctx)
				})
		},
		"template_get": func(server *mcp.Server) {
			add(server, "template_get",
				"one WorkflowTemplate — description + the declared scope params (the instance-config surface)",
				func(ctx context.Context, req *mcp.CallToolRequest, in nameIn) (*ops.TemplateDetail, error) {
					return core.GetTemplate(ctx, in.Name)
				})
		},
		"graph_query": func(server *mcp.Server) {
			add(server, "graph_query",
				"SHA-pinned code-graph query over the Knowledge Store (the re-platformed rig surface): overview | entity | search | routes | deps | callers | callees | impact | path | implementations | unresolved | context (the bounded neighbourhood dossier — prefer the dedicated graph_context tool for context reads) | dead-code (entities with zero incoming relations, entry kinds route/test/file/module excluded unless kinds names them; rows carry reason=no-incoming-relations) | cycles (strongly connected components over the import/dependency relation family — derived from the snapshot's actual census when kinds is absent; each cycle lists its entities sorted by id) | affected (reverse reachability from changed files: files required, depth 1..5 default 1, testsOnly narrows to test entities via kind test or the *_test.* / test/ path fallback; seeds carry hops 0, reached entities hops 1..depth, edges are the BFS discovery edges) | diff (revision-to-revision set difference against `to`: added/removed entities and edges plus entity kind counts per side, each capped by limit; both revisions must be ingested). search accepts the shared search DSL: free text plus kind:/path:/language:/generated: filters (an unknown key refuses, never silently becomes text); generated/vendored matches are damped below non-generated ones and the parsed filters are echoed in `filters`. callers/callees are direct kind-filterable edges; impact is the reverse BFS (depth 1..5, default 2, returns affected entities with hops + discovery edges); path is the shortest directed route (needs to); implementations resolves implements/extends/overrides neighbours (empty + note when the snapshot has none). Edges carry their attributes (matched-route confidence/method/route, wire extras like target_origin, snapshot_id, target name); overview reports pendingRelationCount — edges whose target lives in another scope, parked instead of dropped (#1135) — and unresolved lists the parked edges touching one entity. The scope is derived by the importer's own identity function (codegraph-<repo>-<sha>), so a pin can only ever reach ITS revision's graph. Refusals: no store root (co-located access only), unpinned query, RIG_EXPECTED_SHA mismatch, unknown revision (lists the ingested ones)",
				func(ctx context.Context, req *mcp.CallToolRequest, in graphQueryIn) (*ops.GraphQueryResult, error) {
					return core.GraphQuery(ctx, ops.GraphQueryInput{
						Repo:      in.Repo,
						SHA:       in.SHA,
						Op:        in.Op,
						Target:    in.Target,
						Limit:     in.Limit,
						Reverse:   in.Reverse,
						Depth:     in.Depth,
						To:        in.To,
						Kinds:     in.Kinds,
						Budget:    in.Budget,
						Files:     in.Files,
						TestsOnly: in.TestsOnly,
					})
				})
		},
		"graph_context": func(server *mcp.Server) {
			add(server, "graph_context",
				"Bounded neighbourhood dossier for one code-graph entity: the subject plus its neighbours grouped by (direction, relation kind) — direction 'out' (edges leaving the subject) or 'in' (edges pointing at it) — inside a DETERMINISTIC character budget. The payload is measured as the canonical JSON length of the payload content (subject, groups, depth, truncation markers — the budget and usedChars echo fields are outside the measure); budget defaults to 6000 and accepts 500..20000 (out of range refuses). Truncation drops from the tail of the last group, then whole groups from the end (groups ordered by (direction, kind); entities inside a group by non-generated first, then name, then id); `truncated` + `truncatedReason` say why: 'budget' means items were dropped to fit, 'subject-exceeds-budget' means even the subject alone overruns and is returned anyway, marked. Entities carry file:line POINTERS into your own checkout — the store holds locations and descriptions, never source text, so read the file at the returned file:line; nothing here is source. depth 1..2 (default 1) expands the neighbourhood; kinds is an optional edge-kind allowlist. Same SHA-pin rules as graph_query (repo + sha; the scope is derived by the importer's identity function so a pin only ever reaches ITS revision's graph).",
				func(ctx context.Context, req *mcp.CallToolRequest, in graphContextIn) (*ops.GraphQueryResult, error) {
					return core.GraphQuery(ctx, ops.GraphQueryInput{
						Repo:   in.Repo,
						SHA:    in.SHA,
						Op:     ops.GraphOpContext,
						Target: in.Target,
						Depth:  in.Depth,
						Kinds:  in.Kinds,
						Budget: in.Budget,
					})
				})
		},
		"graph_status": func(server *mcp.Server) {
			add(server, "graph_status",
				"What is ingested for one repo in the Knowledge Store and what watches it: revisions (sha12 pin + full revision when the scope stamped it, scope name, entity/relation counts, ingested_repo stamp, import age) and the code-graph-template workflows whose config.repo matches (name, template, disabled, triggerPending, last attempt revision + phase). Start here when you do not know a <sha12> pin. An unknown repo answers empty with a note (never an error); cluster-side state (workflows/attempts) degrades to a note when unreachable.",
				func(ctx context.Context, req *mcp.CallToolRequest, in graphStatusIn) (*ops.GraphStatusResult, error) {
					return core.GraphStatus(ctx, in.Repo)
				})
		},
		"graph_diff": func(server *mcp.Server) {
			add(server, "graph_diff",
				"Revision-to-revision set difference of one repo's code graph: entities and edges present in `to` but not in `sha` (added) and present in `sha` but not in `to` (removed), with entity kind counts per side. Entity ids are content-hash identities — a move (same name, changed file) shows as remove + add, never a rename. Both revisions must be ingested (a miss refuses and lists the ingested revisions); the same pin/identity checks as graph_query apply to both. Lists are deterministic (entities by kind, name, id; edges by from, to, kind) and each is capped by `limit` with `truncated`.",
				func(ctx context.Context, req *mcp.CallToolRequest, in graphDiffIn) (*ops.GraphQueryResult, error) {
					return core.GraphQuery(ctx, ops.GraphQueryInput{
						Repo:  in.Repo,
						SHA:   in.SHA,
						Op:    ops.GraphOpDiff,
						To:    in.To,
						Limit: in.Limit,
					})
				})
		},
		"graph_gc": func(server *mcp.Server) {
			add(server, "graph_gc",
				"Knowledge Scope retention: keep the newest `keep` code-graph scopes per repo (ordered by import time — scope file mtime — then revision) and remove the rest. `keep` is REQUIRED (1..500) and is a deployment decision value (the k8s-config CronJob supplies it), never a kernel default. `dryRun: true` prints the plan and deletes nothing — do this first. A scope whose revision has an active (non-terminal) attempt is kept regardless of rank (`protected`). Refuses to plan over an unreadable scope and refuses a plan that would leave a repo with no scope. Returns each scope (scope, repo, revision, sizeBytes, importedAt, kept, removed, protected) + removed count + reclaimedBytes.",
				func(ctx context.Context, req *mcp.CallToolRequest, in graphGCIn) (*ops.GraphGCResult, error) {
					return core.GraphGC(ctx, ops.GraphGCInput{Repo: in.Repo, Keep: in.Keep, DryRun: in.DryRun})
				})
		},
		"connectionprofile_list": func(server *mcp.Server) {
			add(server, "connectionprofile_list",
				"list external-system profiles — host family, API/web base URL, auth transport",
				func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) ([]ops.ConnectionProfileSummary, error) {
					return core.ListConnectionProfiles(ctx)
				})
		},
		"connectionprofile_get": func(server *mcp.Server) {
			add(server, "connectionprofile_get",
				"one ConnectionProfile in full (secret NAMES only — contents stay in the store)",
				func(ctx context.Context, req *mcp.CallToolRequest, in nameIn) (*ops.ConnectionProfileSummary, error) {
					return core.GetConnectionProfile(ctx, in.Name)
				})
		},
		"agentprofile_list": func(server *mcp.Server) {
			add(server, "agentprofile_list",
				"list agent profiles — pinned harness, universal extension count, model windows",
				func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) ([]ops.AgentProfileSummary, error) {
					return core.ListAgentProfiles(ctx)
				})
		},
		"agentprofile_get": func(server *mcp.Server) {
			add(server, "agentprofile_get",
				"one AgentProfile in full",
				func(ctx context.Context, req *mcp.CallToolRequest, in nameIn) (*ops.AgentProfileSummary, error) {
					return core.GetAgentProfile(ctx, in.Name)
				})
		},
	}
}

// add registers one typed tool handler (the error path is the SDK's tool
// error result; output marshalling is automatic).
func add[In, Out any](server *mcp.Server, name, description string, h func(context.Context, *mcp.CallToolRequest, In) (Out, error)) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description},
		func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
			out, err := h(ctx, req, in)
			if err != nil {
				return nil, out, err
			}
			return nil, out, nil
		})
}

// hasJSONKey reports whether the client actually sent a key (distinguishing
// "tail omitted → default 200" from "tail: 0 → all lines").
func hasJSONKey(req *mcp.CallToolRequest, key string) bool {
	if len(req.Params.Arguments) == 0 {
		return false
	}
	var args map[string]any
	if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
		return false
	}
	_, present := args[key]
	return present
}

// mcpServerInstructions is the MCP server's Instructions field: the
// short truthful guide an MCP client surfaces to its agent. It names
// the tools, the SHA-pin rule, the co-located store (no network), that
// context returns file:line pointers not source, and the
// budget/truncation semantics.
const mcpServerInstructions = `Harmostes operations over MCP: Workflow / Attempt / WorkflowTemplate / ConnectionProfile / AgentProfile lifecycle plus the SHA-pinned code graph over the co-located Knowledge Store.

Code-graph tools:
- graph_status(repo) — what is ingested for a repo: revisions (sha12 pin + full revision when stamped, entity/relation counts, import age) and the code-graph workflows watching it (disabled / triggerPending / last attempt). Start here when you do not know a pin; an unknown repo answers empty with a note.
- graph_query(repo, sha, op, ...) — the SHA-pinned query: overview, entity, search (shared DSL: free text + kind:/path:/language:/generated: filters; unknown keys refuse), routes, deps, unresolved, callers, callees, impact, path, implementations, context, dead-code, cycles, affected, diff.
- graph_context(repo, sha, target, ...) — the bounded neighbourhood dossier: subject + neighbours grouped by (direction, kind), depth 1..2, deterministic character budget (default 6000, 500..20000, out of range refuses).
- graph_diff(repo, sha, to) — revision-to-revision set difference (added/removed entities + edges, kind counts).
- graph_gc(repo?, keep, dryRun) — scope retention; keep is a deployment decision value (k8s-config); run dryRun first.

Rules that cannot be waived:
- Pin a revision. The store serves one immutable scope per revision (codegraph-<slug>-<sha12>); a query never picks a revision for you. Pass a <sha12> from graph_status — or, inside an armed review session, the server injects RIG_EXPECTED_SHA for the reviewed repo and refuses mismatches.
- Co-located store only. The store root is the knowledge PVC mount (--knowledge-root / $HARMOSTES_KNOWLEDGE_DIR); SQLite is never reached over a network.
- Pointers, not source. Entities carry file:line into your own checkout; the store holds locations and descriptions, never source text. graph_context returns file:line pointers — read the file, nothing there is source.
- Budgets and truncation are explicit. graph_context enforces a deterministic character budget measured as the canonical JSON length of the payload content (echo fields excluded); items drop from the tail of the last group, then whole groups. truncated=true plus truncatedReason says why: "budget" (items dropped to fit) or "subject-exceeds-budget" (the subject alone overruns — returned anyway, marked). Other list ops cap with limit (default 40, max 200) and mark truncated.
- A miss is not evidence of absence. Only enola-indexed kinds are in the graph; empty answers carry a note naming what was searched (kinds, vocabulary) — read it before concluding nothing exists.`

func secondsOrDefault(n int, def time.Duration) time.Duration {
	if n <= 0 {
		return def
	}
	return time.Duration(n) * time.Second
}
