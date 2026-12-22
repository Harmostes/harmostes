package ops

// graph.go — the SHA-pinned code-graph query (KS-8, ADR-0028 §4): the
// re-platformed rig query surface. One ops function serves both
// transports (CLI `graph query`, MCP `graph_query`) — their answers
// cannot drift (ADR-0024).
//
// The contract this must preserve from the rig-query extension
// (extensions/rig-query): SHA pinning with refusals. The store serves
// graphs PER REVISION (scope codegraph-<slug>-<sha12>, derived by the
// importer's own ScopeFor — write and read cannot drift), so "another
// revision's graph" is unrepresentable BY CONSTRUCTION; what remains
// enforceable at the query layer is the PIN itself: an unarmed caller
// must name the revision, and an armed server (RIG_EXPECTED_SHA, the
// review-session freshness env the worker already injects) refuses
// mismatched or — under RIG_REQUIRE_SHA — absent pins. The vocabulary
// (mismatch | unchecked) carries over unchanged.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// Graph ops vocabulary (the rig verbs mapped onto the store graph shape).
const (
	GraphOpOverview        = "overview"        // kind census + relation census (the one-screen shape)
	GraphOpEntity          = "entity"          // one entity's dossier + its edges (rig: component)
	GraphOpSearch          = "search"          // FTS over entity names/descriptions (rig: search)
	GraphOpRoutes          = "routes"          // matched-route edges (the route map)
	GraphOpDeps            = "deps"            // one entity's edges, reverse = blast radius (rig: deps)
	GraphOpCallers         = "callers"         // incoming edges of one entity, kind-filterable
	GraphOpCallees         = "callees"         // outgoing edges of one entity, kind-filterable
	GraphOpImpact          = "impact"          // reverse BFS up to depth — the blast radius
	GraphOpPath            = "path"            // shortest directed path Target -> To
	GraphOpImplementations = "implementations" // implements/extends/overrides neighbours
	GraphOpUnresolved      = "unresolved"      // one entity's PARKED edges (targets outside this scope)
	GraphOpContext         = "context"         // bounded neighbourhood dossier (subject + grouped neighbours)
	GraphOpDeadCode        = "dead-code"       // entities with zero incoming relations (entry kinds excluded)
	GraphOpCycles          = "cycles"          // strongly connected components over the import/dependency kinds
	GraphOpAffected        = "affected"        // reverse reachability from changed files (which entities a diff touches)
	GraphOpDiff            = "diff"            // revision-to-revision set difference (entities + edges added/removed)
)

// graphOps is the valid op set (validated exactly once, here).
var graphOps = map[string]bool{
	GraphOpOverview: true, GraphOpEntity: true, GraphOpSearch: true,
	GraphOpRoutes: true, GraphOpDeps: true,
	GraphOpCallers: true, GraphOpCallees: true, GraphOpImpact: true,
	GraphOpPath: true, GraphOpImplementations: true,
	GraphOpUnresolved: true,
	GraphOpContext:    true,
	GraphOpDeadCode:   true,
	GraphOpCycles:     true,
	GraphOpAffected:   true,
	GraphOpDiff:       true,
}

// graphTargetOps are the ops that address one entity by Target (search
// takes a term instead and words its own refusal). One guard serves them
// all — a missing target is a caller error, never an empty answer.
var graphTargetOps = map[string]bool{
	GraphOpEntity: true, GraphOpDeps: true,
	GraphOpCallers: true, GraphOpCallees: true, GraphOpImpact: true,
	GraphOpPath: true, GraphOpImplementations: true,
	GraphOpUnresolved: true,
	GraphOpContext:    true,
}

// graphOpList is the registry line in the unknown-op refusal.
const graphOpList = "overview|entity|search|routes|deps|callers|callees|impact|path|implementations|unresolved|context|dead-code|cycles|affected|diff"

const (
	graphDepthDefault = 2 // impact's default BFS depth
	graphDepthMax     = 5 // the ceiling — beyond this the answer stops being a radius
)

// The context op's bounded dossier: a deterministic character budget on
// the payload CONTENT (the canonical JSON length of subject, groups,
// depth and truncation markers — the budget and usedChars echo fields
// are outside the measure). A budget outside the range is a caller
// error, not a silently clamped answer.
const (
	graphContextBudgetDefault = 6000
	graphContextBudgetMin     = 500
	graphContextBudgetMax     = 20000
	graphContextDepthDefault  = 1
	graphContextDepthMax      = 2
)

// TruncatedReason values for op=context. "budget" = items were dropped
// from the tail to fit; "subject-exceeds-budget" = even the subject
// alone overruns — returned anyway, marked (the caller sees why).
const (
	graphContextReasonBudget  = "budget"
	graphContextReasonSubject = "subject-exceeds-budget"
)

// Dead-code entry-point kinds (entity kinds enola emits for roots):
// these are unreferenced by design and never reported by op=dead-code
// unless the caller's Kinds filter names them explicitly. Documented
// and testable — the list is policy, not a query accident.
var graphDeadCodeEntryKinds = []string{"route", "test", "file", "module"}

// graphCycleKindCandidates is the import/dependency relation family
// op=cycles walks when the caller gives no Kinds allowlist: the
// candidates are intersected with the snapshot's ACTUAL relation census
// (a vocabulary this snapshot does not carry is never assumed).
var graphCycleKindCandidates = []string{"imports", "import", "depends_on", "depends", "dependency", "dependencies"}

const (
	graphAffectedDepthDefault = 1
	graphAffectedDepthMax     = 5
)

// graphImplementationKinds is the type-relation vocabulary
// implementations resolves (matched case-insensitively). A snapshot that
// carries NONE of them gets an honest empty answer with a Note — never a
// fabricated match.
var graphImplementationKinds = []string{"implements", "extends", "overrides"}

// GraphQueryInput is one pinned query. Repo is required; SHA is required
// unless the server has RIG_EXPECTED_SHA armed (it then supplies the
// pin — and under RIG_REQUIRE_SHA=1 refuses to). Limit caps row-shaped
// ops (default 40, 1..200).
type GraphQueryInput struct {
	Repo    string
	SHA     string
	Op      string
	Target  string
	Limit   int
	Reverse bool
	// Depth bounds multi-hop traversal: impact (default 2, 1..5),
	// context (default 1, 1..2) and affected (default 1, 1..5).
	Depth int
	// To is the destination for path (an entity id or exact name) or,
	// for diff, the OTHER revision to compare against (a sha, 7..40 hex).
	To string
	// Kinds is an optional allowlist: edge kinds for callers, callees,
	// impact, path, implementations, context, cycles and affected;
	// entity kinds for dead-code (replaces the entry-kind exclusion);
	// empty = every kind / the default policy.
	Kinds []string
	// Budget is the context op's character budget for its payload:
	// default 6000, 500..20000 (refused out of range).
	Budget int
	// Files is the changed-path list for op=affected (e.g. from
	// `git diff --name-only`): the walk seeds at entities whose `file`
	// is one of these paths.
	Files []string
	// TestsOnly narrows op=affected to test entities (kind `test`, or
	// the path fallback `_test.` / a `test/`/`tests/` component).
	TestsOnly bool
}

// GraphQueryResult echoes the identity it served (scope + revision —
// provenance is agent-visible and cannot read as satisfied) plus the
// op's payload. Row fields are flattened from the store's attributes
// (the importer writes file/line/end_line/repo per entity).
type GraphQueryResult struct {
	Scope    string `json:"scope"`
	Repo     string `json:"repo"`
	Revision string `json:"revision"`
	Op       string `json:"op"`

	// overview
	KindCounts         map[string]int `json:"kindCounts,omitempty"`
	RelationKindCounts map[string]int `json:"relationKindCounts,omitempty"`
	// PendingRelationCount is the overview's unresolved-edge line: edges
	// this scope parks because their target lives in another scope.
	PendingRelationCount int `json:"pendingRelationCount,omitempty"`

	// entity / search
	Entity   *GraphEntity  `json:"entity,omitempty"`
	Entities []GraphEntity `json:"entities,omitempty"`
	Edges    []GraphEdge   `json:"edges,omitempty"`

	// path: the ordered edges of the shortest route (From -> To); the
	// Entities list then carries the same nodes in path order.
	Steps []GraphStep `json:"steps,omitempty"`
	// Note is the honest qualifier on an answer that is legitimately
	// empty or bounded (no path under the searched kinds, a snapshot with
	// no type relations, an empty path).
	Note string `json:"note,omitempty"`
	// search: the parsed key:value filters that narrowed the answer
	// (kind/path/language/generated) — the caller sees what was applied.
	Filters map[string]string `json:"filters,omitempty"`
	// context: the bounded neighbourhood dossier (op=context).
	Context *GraphContext `json:"context,omitempty"`
	// cycles: the strongly connected components op=cycles found (each
	// carrying its entities sorted by id; components sorted by smallest
	// entity id, then size).
	Cycles []GraphCycle `json:"cycles,omitempty"`
	// diff: the revision-to-revision set difference (op=diff).
	Diff *GraphDiff `json:"diff,omitempty"`

	Truncated bool `json:"truncated,omitempty"`
}

// GraphCycle is one strongly connected component of the relation kinds
// op=cycles walked: more than one entity, or a single entity with a
// self-edge.
type GraphCycle struct {
	Entities []GraphEntity `json:"entities"`
}

// GraphDiff is the revision-to-revision set difference op=diff returns.
// Entity ids are content-hash identities, so an added entity is a
// genuinely new identity; a move (same name, changed file) shows as
// remove + add — never a rename. Each list is sorted deterministically
// (entities by kind, name, id; edges by from, to, kind) and capped by
// limit with truncated. AddedCounts/RemovedCounts are entity kind
// counts for the two sides.
type GraphDiff struct {
	From            string         `json:"from"`
	To              string         `json:"to"`
	AddedEntities   []GraphEntity  `json:"addedEntities,omitempty"`
	RemovedEntities []GraphEntity  `json:"removedEntities,omitempty"`
	AddedEdges      []GraphEdge    `json:"addedEdges,omitempty"`
	RemovedEdges    []GraphEdge    `json:"removedEdges,omitempty"`
	AddedCounts     map[string]int `json:"addedCounts,omitempty"`
	RemovedCounts   map[string]int `json:"removedCounts,omitempty"`
}

// GraphContext is the bounded neighbourhood dossier op=context returns.
// Entities carry file:line POINTERS into the caller's own checkout — the
// store holds locations and descriptions, never source text, so there
// is nothing to slice here (and nothing pretended).
type GraphContext struct {
	Subject *GraphEntity   `json:"subject,omitempty"`
	Groups  []ContextGroup `json:"groups,omitempty"`
	Depth   int            `json:"depth"`
	Budget  int            `json:"budget"`
	// UsedChars is the canonical JSON length of the payload content — the
	// subject, the groups, the depth and the truncation markers — which is
	// the exact measure the budget is enforced on. The budget/usedChars
	// echo fields themselves are outside the measure (a self-referential
	// count would shift with its own digit width).
	UsedChars       int    `json:"usedChars"`
	Truncated       bool   `json:"truncated,omitempty"`
	TruncatedReason string `json:"truncatedReason,omitempty"`
}

// ContextGroup is one (direction, relation kind) bucket of the
// neighbourhood: direction "out" (edges leaving the subject) or "in"
// (edges pointing at it), the relation kind, the peer entities sorted
// (non-generated first, name, id) and their edges. Groups are ordered by
// (direction, kind); truncation drops from the tail of the last group,
// then whole groups from the end.
type ContextGroup struct {
	Direction string        `json:"direction"`
	Kind      string        `json:"kind"`
	Entities  []GraphEntity `json:"entities"`
	Edges     []GraphEdge   `json:"edges,omitempty"`
}

// GraphStep is one edge on a path answer, in traversal order.
type GraphStep struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
}

// GraphEntity is one node of the code graph. File/Line are the primary
// location attributes (enola's facts carry them; the importer flattens
// them into the entity's attributes).
type GraphEntity struct {
	ID          string            `json:"id"`
	Kind        string            `json:"kind"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	File        string            `json:"file,omitempty"`
	Line        int               `json:"line,omitempty"`
	Attributes  map[string]string `json:"attributes,omitempty"`
	// Hops is the distance from the impact/affected seed (set by
	// op=impact and op=affected: 1 = directly affected, 2 = affected
	// through one intermediary; 0 = the seed itself, omitted).
	Hops int `json:"hops,omitempty"`
	// Reason carries the op's per-entity qualifier (op=dead-code sets
	// "no-incoming-relations" — the caller sees why a row is on the
	// list, not just that it is).
	Reason string `json:"reason,omitempty"`
}

// GraphEdge is one edge, rendered with its endpoints' ids (the ids are
// content-hash identities — resolvable via op=entity) and its attributes
// (the evidence the importer recorded: matched-route confidence/method/
// route, wire extras like target_origin, snapshot_id, target name).
type GraphEdge struct {
	From       string            `json:"from"`
	To         string            `json:"to"`
	Kind       string            `json:"kind"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// graphQueryEnvSHA is the seam tests use to arm the pin without
// mutating process state.
var graphQueryEnvSHA = os.Getenv

// The refusal wording lives in ONE place per cause (exact-string tests
// pin these): each carries the next step that actually exists.
const (
	graphRefusalNoStore    = "graph query needs a co-located Knowledge Store — set HARMOSTES_KNOWLEDGE_DIR (the knowledge PVC mount) or --knowledge-root; SQLite is served where it lives, not over a network mount"
	graphRefusalUnpinned   = "sha is required — pin the revision (≥12 hex); the store serves graphs per revision and never picks one for you; `graph_status` lists the ingested revisions and their <sha12> pins"
	graphRefusalNoIngest   = "no code-graph scope %q is ingested for repo %q at revision %s — run the code-graph workflow (push the revision, or trigger it) and query again; `graph_status %s` shows whether a workflow watches the repo"
	graphRefusalUnknownRev = "no code-graph scope for repo %q at revision %s (would be %q) — ingested revisions: %s; pin one of those — see `graph_status` for the repo's ingested revisions and watching workflow (serving another revision's graph is the staleness class this tool exists to refuse)"
)

// GraphQuery runs one pinned code-graph query. Errors are refusals —
// worded so the caller can act (pin a revision, refine a search) rather
// than retry blind.
func (c *Core) GraphQuery(ctx context.Context, in GraphQueryInput) (*GraphQueryResult, error) {
	if c.knowledgeDir == "" {
		return nil, errors.New(graphRefusalNoStore)
	}
	if in.Repo == "" {
		return nil, errors.New("repo is required — the canonical repo identity (owner/name) the graph was ingested for")
	}

	// The SHA-pin contract (the RIG_EXPECTED_SHA analog). One place;
	// every caller — CLI, MCP — gets the same refusals.
	sha12, err := graphPin(in.Repo, in.SHA)
	if err != nil {
		return nil, err
	}

	op := in.Op
	if op == "" {
		op = GraphOpOverview
	}
	if !graphOps[op] {
		return nil, fmt.Errorf("unknown op %q (registry: %s)", op, graphOpList)
	}
	limit := in.Limit
	if limit == 0 {
		limit = 40
	}
	if limit < 1 || limit > 200 {
		return nil, fmt.Errorf("limit must be 1..200 (got %d)", limit)
	}

	// Multi-hop inputs are validated once, here: the depth ceiling and
	// the path destination are caller errors, not empty answers.
	depth := in.Depth
	budget := in.Budget
	if op == GraphOpImpact {
		if depth == 0 {
			depth = graphDepthDefault
		}
		if depth < 1 || depth > graphDepthMax {
			return nil, fmt.Errorf("depth must be 1..%d (got %d)", graphDepthMax, depth)
		}
	}
	if op == GraphOpContext {
		if depth == 0 {
			depth = graphContextDepthDefault
		}
		if depth < 1 || depth > graphContextDepthMax {
			return nil, fmt.Errorf("depth must be 1..%d for op %s (got %d)", graphContextDepthMax, op, depth)
		}
		if budget == 0 {
			budget = graphContextBudgetDefault
		}
		if budget < graphContextBudgetMin || budget > graphContextBudgetMax {
			return nil, fmt.Errorf("budget must be %d..%d (got %d)", graphContextBudgetMin, graphContextBudgetMax, budget)
		}
	}
	if op == GraphOpDiff && strings.TrimSpace(in.To) == "" {
		return nil, errors.New("diff needs a destination revision (to) — the other revision to compare against (a sha, 7..40 hex); graph status lists the ingested revisions")
	}
	if op == GraphOpAffected {
		if depth == 0 {
			depth = graphAffectedDepthDefault
		}
		if depth < 1 || depth > graphAffectedDepthMax {
			return nil, fmt.Errorf("depth must be 1..%d for op %s (got %d)", graphAffectedDepthMax, op, depth)
		}
		files := graphFileSet(in.Files)
		if len(files) == 0 {
			return nil, errors.New("affected needs files — the changed paths (e.g. git diff --name-only) in the files input; it walks reverse reachability from the entities located in them")
		}
	}
	kinds := graphKindSet(in.Kinds)

	scope := codegraph.ScopeFor(in.Repo, sha12)
	st, err := graphOpenScope(ctx, c.knowledgeDir, in.Repo, sha12)
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()

	out := &GraphQueryResult{Scope: scope, Repo: in.Repo, Revision: sha12, Op: op}
	if graphTargetOps[op] && strings.TrimSpace(in.Target) == "" {
		return nil, fmt.Errorf("%s needs a target (an entity id — 32-hex content hash — or its exact name; op=search finds ids)", op)
	}
	switch op {
	case GraphOpOverview:
		if out.KindCounts, err = st.EntityKindCounts(ctx); err != nil {
			return nil, err
		}
		if out.RelationKindCounts, err = st.RelationKindCounts(ctx); err != nil {
			return nil, err
		}
		if out.PendingRelationCount, err = st.PendingRelationCount(ctx); err != nil {
			return nil, err
		}
	case GraphOpSearch:
		if strings.TrimSpace(in.Target) == "" {
			return nil, errors.New("search needs a target (the query — free text plus optional kind:/path:/language:/generated: filters; FTS over entity names and descriptions)")
		}
		// The shared search DSL: parsed once here, the same parser the UI
		// search box calls; an unknown key: refuses instead of silently
		// becoming an FTS phrase.
		filter, err := store.ParseSearchQuery(in.Target)
		if err != nil {
			return nil, err
		}
		rows, err := st.SearchEntitiesFiltered(ctx, filter, limit+1)
		if err != nil {
			return nil, err
		}
		if len(rows) > limit {
			rows = rows[:limit]
			out.Truncated = true
		}
		out.Entities = graphEntities(rows)
		out.Filters = filter.Applied()
	case GraphOpEntity, GraphOpDeps:
		e, err := graphResolveEntity(ctx, st, in.Target)
		if err != nil {
			return nil, err
		}
		out.Entity = e
		var rels []model.Relation
		if in.Reverse {
			rels, err = st.RelationsTo(ctx, e.ID)
		} else {
			rels, err = st.RelationsFrom(ctx, e.ID)
		}
		if err != nil {
			return nil, err
		}
		if len(rels) > limit {
			rels = rels[:limit]
			out.Truncated = true
		}
		out.Edges = graphEdges(rels)
	case GraphOpUnresolved:
		if strings.TrimSpace(in.Target) == "" {
			return nil, errors.New("unresolved needs a target (an entity id — 32-hex content hash — or its exact name; op=search finds ids)")
		}
		e, err := graphResolveEntity(ctx, st, in.Target)
		if err != nil {
			return nil, err
		}
		out.Entity = e
		rels, err := st.PendingRelationsFor(ctx, e.ID)
		if err != nil {
			return nil, err
		}
		if len(rels) > limit {
			rels = rels[:limit]
			out.Truncated = true
		}
		out.Edges = graphEdges(rels)
		ids := make([]string, 0, len(rels))
		for _, r := range rels {
			if r.FromID == e.ID {
				ids = append(ids, r.ToID)
			} else {
				ids = append(ids, r.FromID)
			}
		}
		if out.Entities, err = graphEntitiesByID(ctx, st, ids); err != nil {
			return nil, err
		}
	case GraphOpRoutes:
		rels, err := st.RelationsByKind(ctx, "matched-route", limit+1)
		if err != nil {
			return nil, err
		}
		if len(rels) > limit {
			rels = rels[:limit]
			out.Truncated = true
		}
		out.Edges = graphEdges(rels)
	case GraphOpCallers, GraphOpCallees:
		if err := graphQueryNeighbors(ctx, st, out, in.Target, op == GraphOpCallers, limit, kinds); err != nil {
			return nil, err
		}
	case GraphOpImpact:
		if err := graphQueryImpact(ctx, st, out, in.Target, depth, limit, kinds); err != nil {
			return nil, err
		}
	case GraphOpPath:
		if strings.TrimSpace(in.To) == "" {
			return nil, errors.New("path needs a destination (to) — an entity id (32-hex content hash) or its exact name; op=search finds ids")
		}
		if err := graphQueryPath(ctx, st, out, in.Target, in.To, kinds); err != nil {
			return nil, err
		}
	case GraphOpImplementations:
		if err := graphQueryImplementations(ctx, st, out, in.Target, limit, kinds); err != nil {
			return nil, err
		}
	case GraphOpContext:
		if err := graphQueryContext(ctx, st, out, in.Target, depth, budget, kinds); err != nil {
			return nil, err
		}
	case GraphOpDeadCode:
		if err := graphQueryDeadCode(ctx, st, out, limit, kinds); err != nil {
			return nil, err
		}
	case GraphOpCycles:
		if err := graphQueryCycles(ctx, st, out, kinds); err != nil {
			return nil, err
		}
	case GraphOpAffected:
		if err := graphQueryAffected(ctx, st, out, in.Files, depth, limit, kinds, in.TestsOnly); err != nil {
			return nil, err
		}
	case GraphOpDiff:
		if err := graphQueryDiff(ctx, c.knowledgeDir, st, out, in.Repo, sha12, in.To, limit); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// graphKindSet normalizes an edge-kind allowlist (case-insensitive); nil
// means "every kind".
func graphKindSet(kinds []string) map[string]bool {
	set := map[string]bool{}
	for _, k := range kinds {
		if k = strings.ToLower(strings.TrimSpace(k)); k != "" {
			set[k] = true
		}
	}
	if len(set) == 0 {
		return nil
	}
	return set
}

func graphKindAllowed(set map[string]bool, kind string) bool {
	return set == nil || set[strings.ToLower(kind)]
}

func graphFilterRels(rels []model.Relation, set map[string]bool) []model.Relation {
	if set == nil {
		return rels
	}
	out := make([]model.Relation, 0, len(rels))
	for _, r := range rels {
		if graphKindAllowed(set, r.Kind) {
			out = append(out, r)
		}
	}
	return out
}

// graphKindLabel names the kinds a refusal/note searched.
func graphKindLabel(set map[string]bool) string {
	if set == nil {
		return "all relation kinds"
	}
	ks := make([]string, 0, len(set))
	for k := range set {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, ", ")
}

// graphSortEdges orders an edge list deterministically (From, To, Kind).
func graphSortEdges(edges []GraphEdge) []GraphEdge {
	sort.SliceStable(edges, func(i, j int) bool {
		if edges[i].From != edges[j].From {
			return edges[i].From < edges[j].From
		}
		if edges[i].To != edges[j].To {
			return edges[i].To < edges[j].To
		}
		return edges[i].Kind < edges[j].Kind
	})
	return edges
}

// graphEntitiesByID resolves edge endpoints into rows for an answer:
// sorted by id and deduplicated (traversals reach an endpoint several
// times and the answer must be stable). A missing endpoint is skipped —
// the store's FK makes this unreachable, and tolerating it beats failing
// a whole answer over one dangling id.
func graphEntitiesByID(ctx context.Context, st *store.ScopeStore, ids []string) ([]GraphEntity, error) {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	out := make([]GraphEntity, 0, len(sorted))
	var prev string
	for _, id := range sorted {
		if id == "" || id == prev {
			continue
		}
		prev = id
		e, err := st.Entity(ctx, id)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return nil, err
		}
		out = append(out, graphEntity(e))
	}
	return out, nil
}

// graphQueryNeighbors serves callers (incoming) and callees (outgoing):
// the target entity's direct edges, kind-filtered, capped by limit, with
// the neighbour entities attached (resolved from the edges kept, sorted
// by id — a capped edge list never resolves neighbours it did not return).
func graphQueryNeighbors(ctx context.Context, st *store.ScopeStore, out *GraphQueryResult, target string, incoming bool, limit int, kinds map[string]bool) error {
	e, err := graphResolveEntity(ctx, st, target)
	if err != nil {
		return err
	}
	out.Entity = e
	var rels []model.Relation
	if incoming {
		rels, err = st.RelationsTo(ctx, e.ID)
	} else {
		rels, err = st.RelationsFrom(ctx, e.ID)
	}
	if err != nil {
		return err
	}
	rels = graphFilterRels(rels, kinds)
	if len(rels) > limit {
		rels = rels[:limit]
		out.Truncated = true
	}
	out.Edges = graphEdges(rels)
	ids := make([]string, 0, len(rels))
	for _, r := range rels {
		if incoming {
			ids = append(ids, r.FromID)
		} else {
			ids = append(ids, r.ToID)
		}
	}
	out.Entities, err = graphEntitiesByID(ctx, st, ids)
	return err
}

// graphQueryImpact is the reverse BFS (the blast radius): everything that
// can reach the target through incoming edges, level by level, up to
// depth. The answer is the BFS discovery tree — each affected entity is
// reported once at its shortest distance (Hops) with the edge that first
// reached it — so the output is bounded by limit and deterministic:
// levels are expanded in discovery order, each node's incoming edges are
// walked in (from_id, kind) order, and the final rows are sorted by
// (hops, id). The target itself is not in Entities (it is Entity).
func graphQueryImpact(ctx context.Context, st *store.ScopeStore, out *GraphQueryResult, target string, depth, limit int, kinds map[string]bool) error {
	e, err := graphResolveEntity(ctx, st, target)
	if err != nil {
		return err
	}
	out.Entity = e

	type node struct {
		id   string
		hops int
	}
	visited := map[string]int{e.ID: 0}
	var affected []string
	var tree []GraphEdge

	queue := []node{{id: e.ID, hops: 0}}
	capped := false
	for len(queue) > 0 && !capped {
		cur := queue[0]
		queue = queue[1:]
		if cur.hops >= depth {
			continue
		}
		rels, err := st.RelationsTo(ctx, cur.id)
		if err != nil {
			return err
		}
		rels = graphFilterRels(rels, kinds)
		sort.SliceStable(rels, func(i, j int) bool {
			if rels[i].FromID != rels[j].FromID {
				return rels[i].FromID < rels[j].FromID
			}
			return rels[i].Kind < rels[j].Kind
		})
		for _, r := range rels {
			if _, seen := visited[r.FromID]; seen {
				continue
			}
			if len(affected) >= limit {
				out.Truncated = true
				capped = true
				break
			}
			visited[r.FromID] = cur.hops + 1
			affected = append(affected, r.FromID)
			tree = append(tree, GraphEdge{From: r.FromID, To: r.ToID, Kind: r.Kind})
			if cur.hops+1 < depth {
				queue = append(queue, node{id: r.FromID, hops: cur.hops + 1})
			}
		}
	}

	ents, err := graphEntitiesByID(ctx, st, affected)
	if err != nil {
		return err
	}
	for i := range ents {
		ents[i].Hops = visited[ents[i].ID]
	}
	sort.SliceStable(ents, func(i, j int) bool {
		if ents[i].Hops != ents[j].Hops {
			return ents[i].Hops < ents[j].Hops
		}
		return ents[i].ID < ents[j].ID
	})
	out.Entities = ents
	out.Edges = graphSortEdges(tree)
	return nil
}

// graphQueryPath finds the shortest DIRECTED path from target to to over
// the allowed relation kinds (BFS over outgoing edges). Ties are broken
// deterministically: each node's edges are walked in (to_id, kind)
// order, so the lexicographically smallest endpoint sequence wins. A
// missing path is an honest answer (empty Steps + a Note naming the
// kinds searched), not an error. limit does not cap a path — a half-path
// would be a wrong answer; the walk stops the first time it reaches to.
func graphQueryPath(ctx context.Context, st *store.ScopeStore, out *GraphQueryResult, target, to string, kinds map[string]bool) error {
	from, err := graphResolveEntity(ctx, st, target)
	if err != nil {
		return err
	}
	dest, err := graphResolveEntity(ctx, st, to)
	if err != nil {
		return err
	}
	if from.ID == dest.ID {
		out.Entities = []GraphEntity{*from}
		out.Note = fmt.Sprintf("%s is both ends — the path is empty", from.Name)
		return nil
	}
	type parent struct {
		prev string
		edge GraphEdge
	}
	parents := map[string]parent{}
	visited := map[string]bool{from.ID: true}
	queue := []string{from.ID}
	found := false
	for len(queue) > 0 && !found {
		id := queue[0]
		queue = queue[1:]
		rels, err := st.RelationsFrom(ctx, id)
		if err != nil {
			return err
		}
		rels = graphFilterRels(rels, kinds)
		sort.SliceStable(rels, func(i, j int) bool {
			if rels[i].ToID != rels[j].ToID {
				return rels[i].ToID < rels[j].ToID
			}
			return rels[i].Kind < rels[j].Kind
		})
		for _, r := range rels {
			if visited[r.ToID] {
				continue
			}
			visited[r.ToID] = true
			parents[r.ToID] = parent{prev: id, edge: GraphEdge{From: r.FromID, To: r.ToID, Kind: r.Kind}}
			if r.ToID == dest.ID {
				found = true
				break
			}
			queue = append(queue, r.ToID)
		}
	}
	if !found {
		out.Entity = from
		out.Note = fmt.Sprintf("no directed path from %q to %q in this revision (kinds searched: %s)", from.Name, dest.Name, graphKindLabel(kinds))
		return nil
	}

	var steps []GraphStep
	pathIDs := []string{dest.ID}
	cur := dest.ID
	for cur != from.ID {
		p := parents[cur]
		steps = append(steps, GraphStep{From: p.edge.From, To: p.edge.To, Kind: p.edge.Kind})
		cur = p.prev
		pathIDs = append(pathIDs, cur)
	}
	for i, j := 0, len(steps)-1; i < j; i, j = i+1, j-1 {
		steps[i], steps[j] = steps[j], steps[i]
	}
	for i, j := 0, len(pathIDs)-1; i < j; i, j = i+1, j-1 {
		pathIDs[i], pathIDs[j] = pathIDs[j], pathIDs[i]
	}
	ents := make([]GraphEntity, 0, len(pathIDs))
	for _, id := range pathIDs {
		e, err := st.Entity(ctx, id)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return err
		}
		ents = append(ents, graphEntity(e))
	}
	out.Steps = steps
	out.Entities = ents
	return nil
}

// graphQueryImplementations resolves the type-relation neighbours of an
// entity (implements | extends | overrides, either direction — a struct
// points at its interface, an interface is pointed at by its
// implementations). When the snapshot's relation vocabulary carries none
// of those kinds the answer is an honest empty result with a Note naming
// the kinds that do exist — never a fabricated match. A caller-provided
// Kinds filter narrows the set further.
func graphQueryImplementations(ctx context.Context, st *store.ScopeStore, out *GraphQueryResult, target string, limit int, kinds map[string]bool) error {
	e, err := graphResolveEntity(ctx, st, target)
	if err != nil {
		return err
	}
	out.Entity = e
	counts, err := st.RelationKindCounts(ctx)
	if err != nil {
		return err
	}
	present := map[string]bool{}
	for _, k := range graphImplementationKinds {
		if counts[k] > 0 {
			present[strings.ToLower(k)] = true
		}
	}
	if len(present) == 0 {
		out.Note = fmt.Sprintf("this snapshot has no %s relations (relation kinds present: %s) — nothing to resolve",
			strings.Join(graphImplementationKinds, "/"), graphKindLabelFromCounts(counts))
		return nil
	}
	search := present
	if kinds != nil {
		search = map[string]bool{}
		for k := range present {
			if kinds[k] {
				search[k] = true
			}
		}
		if len(search) == 0 {
			out.Note = fmt.Sprintf("the kinds filter (%s) excludes the type relations present in this snapshot (%s)", graphKindLabel(kinds), graphKindLabel(present))
			return nil
		}
	}

	from, err := st.RelationsFrom(ctx, e.ID)
	if err != nil {
		return err
	}
	to, err := st.RelationsTo(ctx, e.ID)
	if err != nil {
		return err
	}
	rels := make([]model.Relation, 0, len(from)+len(to))
	seen := map[string]bool{}
	for _, r := range append(graphFilterRels(from, search), graphFilterRels(to, search)...) {
		key := r.FromID + "\x00" + r.ToID + "\x00" + r.Kind
		if seen[key] {
			continue
		}
		seen[key] = true
		rels = append(rels, r)
	}
	sort.SliceStable(rels, func(i, j int) bool {
		if rels[i].FromID != rels[j].FromID {
			return rels[i].FromID < rels[j].FromID
		}
		if rels[i].ToID != rels[j].ToID {
			return rels[i].ToID < rels[j].ToID
		}
		return rels[i].Kind < rels[j].Kind
	})
	if len(rels) > limit {
		rels = rels[:limit]
		out.Truncated = true
	}
	out.Edges = graphEdges(rels)
	ids := make([]string, 0, len(rels))
	for _, r := range rels {
		if r.FromID == e.ID {
			ids = append(ids, r.ToID)
		} else {
			ids = append(ids, r.FromID)
		}
	}
	out.Entities, err = graphEntitiesByID(ctx, st, ids)
	return err
}

// graphQueryContext serves the bounded neighbourhood dossier (op=context):
// the subject entity plus its neighbours up to depth (1 default, 2 max),
// grouped by (direction, relation kind), fitted into a deterministic
// character budget. Ordering is fixed — groups by (direction, kind),
// entities within a group by (non-generated first, name, id), edges by
// (from, to, kind) — so the same store state yields identical JSON
// bytes. No ranking model is invented: the graph's own edges order the
// answer. Truncation drops from the tail of the last group, then whole
// groups from the end; the payload is never split mid-entity. When the
// subject alone overruns the budget it is returned anyway with
// TruncatedReason="subject-exceeds-budget".
func graphQueryContext(ctx context.Context, st *store.ScopeStore, out *GraphQueryResult, target string, depth, budget int, kinds map[string]bool) error {
	subject, err := graphResolveEntity(ctx, st, target)
	if err != nil {
		return err
	}

	type groupKey struct{ dir, kind string }
	type bucket struct {
		peers map[string]bool
		edges map[string]GraphEdge
	}
	buckets := map[groupKey]*bucket{}
	hops := map[string]int{subject.ID: 0}

	type node struct {
		id   string
		hops int
	}
	queue := []node{{id: subject.ID}}
	seen := map[string]bool{subject.ID: true}

	add := func(dir, peerID string, e GraphEdge) {
		if peerID == subject.ID {
			return
		}
		k := groupKey{dir, e.Kind}
		b := buckets[k]
		if b == nil {
			b = &bucket{peers: map[string]bool{}, edges: map[string]GraphEdge{}}
			buckets[k] = b
		}
		b.peers[peerID] = true
		b.edges[e.From+"\x00"+e.To+"\x00"+e.Kind] = e
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.hops >= depth {
			continue
		}
		from, err := st.RelationsFrom(ctx, cur.id)
		if err != nil {
			return err
		}
		to, err := st.RelationsTo(ctx, cur.id)
		if err != nil {
			return err
		}
		from = graphFilterRels(from, kinds)
		to = graphFilterRels(to, kinds)
		sort.SliceStable(from, func(i, j int) bool {
			if from[i].ToID != from[j].ToID {
				return from[i].ToID < from[j].ToID
			}
			return from[i].Kind < from[j].Kind
		})
		sort.SliceStable(to, func(i, j int) bool {
			if to[i].FromID != to[j].FromID {
				return to[i].FromID < to[j].FromID
			}
			return to[i].Kind < to[j].Kind
		})
		visit := func(peerID string) {
			if seen[peerID] {
				return
			}
			seen[peerID] = true
			hops[peerID] = cur.hops + 1
			if cur.hops+1 < depth {
				queue = append(queue, node{id: peerID, hops: cur.hops + 1})
			}
		}
		for _, r := range from {
			add("out", r.ToID, GraphEdge{From: r.FromID, To: r.ToID, Kind: r.Kind, Attributes: r.Attributes})
			visit(r.ToID)
		}
		for _, r := range to {
			add("in", r.FromID, GraphEdge{From: r.FromID, To: r.ToID, Kind: r.Kind, Attributes: r.Attributes})
			visit(r.FromID)
		}
	}

	keys := make([]groupKey, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].dir != keys[j].dir {
			return keys[i].dir < keys[j].dir
		}
		return keys[i].kind < keys[j].kind
	})

	groups := make([]ContextGroup, 0, len(keys))
	for _, k := range keys {
		b := buckets[k]
		ids := make([]string, 0, len(b.peers))
		for id := range b.peers {
			ids = append(ids, id)
		}
		ents, err := graphEntitiesByID(ctx, st, ids)
		if err != nil {
			return err
		}
		for i := range ents {
			ents[i].Hops = hops[ents[i].ID]
		}
		sort.SliceStable(ents, func(i, j int) bool {
			gi, gj := graphEntityGenerated(ents[i]), graphEntityGenerated(ents[j])
			if gi != gj {
				return !gi // non-generated first
			}
			if ents[i].Name != ents[j].Name {
				return ents[i].Name < ents[j].Name
			}
			return ents[i].ID < ents[j].ID
		})
		edges := make([]GraphEdge, 0, len(b.edges))
		for _, e := range b.edges {
			edges = append(edges, e)
		}
		edges = graphSortEdges(edges)
		groups = append(groups, ContextGroup{Direction: k.dir, Kind: k.kind, Entities: ents, Edges: edges})
	}

	gc := &GraphContext{Subject: subject, Groups: groups, Depth: depth, Budget: budget}
	for {
		gc.UsedChars = graphContextPayloadLen(gc)
		if gc.UsedChars <= budget {
			break
		}
		if !graphContextDropTail(gc) {
			gc.Truncated = true
			gc.TruncatedReason = graphContextReasonSubject
			break
		}
		gc.Truncated = true
		gc.TruncatedReason = graphContextReasonBudget
	}
	gc.UsedChars = graphContextPayloadLen(gc)
	out.Context = gc
	out.Truncated = gc.Truncated
	return nil
}

// graphContextPayloadLen is the canonical JSON length of the context
// payload content (subject, groups, depth, truncation markers) — the
// measure the budget is enforced on. The budget/usedChars echo fields
// are deliberately outside it: counting them would make the number shift
// with its own digit width.
func graphContextPayloadLen(gc *GraphContext) int {
	payload := struct {
		Subject         *GraphEntity   `json:"subject,omitempty"`
		Groups          []ContextGroup `json:"groups,omitempty"`
		Depth           int            `json:"depth"`
		Truncated       bool           `json:"truncated,omitempty"`
		TruncatedReason string         `json:"truncatedReason,omitempty"`
	}{
		Subject:         gc.Subject,
		Groups:          gc.Groups,
		Depth:           gc.Depth,
		Truncated:       gc.Truncated,
		TruncatedReason: gc.TruncatedReason,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return 0
	}
	return len(b)
}

// graphContextDropTail removes the lowest-ranked item still in the
// dossier: the last entity of the last group (with the edges that
// pointed at it); an emptied group is removed whole — a group header is
// never left without an item. Reports whether anything was dropped.
func graphContextDropTail(gc *GraphContext) bool {
	for i := len(gc.Groups) - 1; i >= 0; i-- {
		g := &gc.Groups[i]
		if len(g.Entities) == 0 {
			continue
		}
		last := g.Entities[len(g.Entities)-1]
		g.Entities = g.Entities[:len(g.Entities)-1]
		kept := make([]GraphEdge, 0, len(g.Edges))
		for _, e := range g.Edges {
			peer := e.To
			if g.Direction == "in" {
				peer = e.From
			}
			if peer == last.ID {
				continue
			}
			kept = append(kept, e)
		}
		g.Edges = kept
		if len(g.Entities) == 0 {
			gc.Groups = append(gc.Groups[:i], gc.Groups[i+1:]...)
		}
		return true
	}
	return false
}

// graphEntityGenerated reports the deterministic generated flag the
// importer stamped on an entity (search damping reuses the semantics).
func graphEntityGenerated(e GraphEntity) bool {
	return strings.EqualFold(e.Attributes["generated"], "true")
}

// graphFileSet normalizes a changed-path list (trimmed, slashes
// unified, leading ./ stripped) into a lookup set; empty entries drop.
func graphFileSet(files []string) map[string]bool {
	set := map[string]bool{}
	for _, f := range files {
		f = strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(f)), "./")
		if f != "" {
			set[f] = true
		}
	}
	return set
}

// graphQueryDeadCode serves op=dead-code: entities that are the target
// of NO relation, ordered (kind, name, id), each carrying the reason
// "no-incoming-relations". Entry-point kinds (route, test, file, module)
// are excluded by default because an unreferenced root is normal; a
// caller Kinds filter REPLACES that policy (pass kind:module to see
// unreferenced modules). limit caps rows; truncated marks the cut.
func graphQueryDeadCode(ctx context.Context, st *store.ScopeStore, out *GraphQueryResult, limit int, kinds map[string]bool) error {
	all, err := st.EntitiesWithoutIncoming(ctx)
	if err != nil {
		return err
	}
	rows := make([]GraphEntity, 0, len(all))
	for _, e := range all {
		if kinds != nil {
			if !graphKindAllowed(kinds, e.Kind) {
				continue
			}
		} else if graphEntryKind(e.Kind) {
			continue
		}
		g := graphEntity(e)
		g.Reason = "no-incoming-relations"
		rows = append(rows, g)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Kind != rows[j].Kind {
			return rows[i].Kind < rows[j].Kind
		}
		if rows[i].Name != rows[j].Name {
			return rows[i].Name < rows[j].Name
		}
		return rows[i].ID < rows[j].ID
	})
	if len(rows) > limit {
		rows = rows[:limit]
		out.Truncated = true
	}
	out.Entities = rows
	return nil
}

// graphEntryKind reports whether an entity kind is a dead-code entry
// point (excluded from op=dead-code unless the caller's Kinds filter
// asks for it).
func graphEntryKind(kind string) bool {
	for _, k := range graphDeadCodeEntryKinds {
		if strings.EqualFold(k, kind) {
			return true
		}
	}
	return false
}

// graphQueryCycles serves op=cycles: strongly connected components over
// the relation kinds walked. With no caller Kinds allowlist the
// import/dependency family is derived from the snapshot's ACTUAL
// relation census (never assumed); a census carrying none of the
// candidates answers empty with a Note naming the kinds that do exist.
// A component counts when it holds more than one entity or a self-edge;
// cycles sort by (smallest entity id, size), entities inside a cycle by
// id — the same graph always yields the same answer.
func graphQueryCycles(ctx context.Context, st *store.ScopeStore, out *GraphQueryResult, kinds map[string]bool) error {
	effective := kinds
	if effective == nil {
		counts, err := st.RelationKindCounts(ctx)
		if err != nil {
			return err
		}
		effective = map[string]bool{}
		for _, k := range graphCycleKindCandidates {
			if counts[k] > 0 {
				effective[strings.ToLower(k)] = true
			}
		}
		if len(effective) == 0 {
			out.Note = fmt.Sprintf("this snapshot has no import/dependency relations (candidates: %s; relation kinds present: %s) — no cycles to report",
				strings.Join(graphCycleKindCandidates, "/"), graphKindLabelFromCounts(counts))
			return nil
		}
	}
	rels, err := st.AllRelations(ctx)
	if err != nil {
		return err
	}
	adj := map[string][]string{}
	selfLoop := map[string]bool{}
	nodes := map[string]bool{}
	for _, r := range rels {
		if !graphKindAllowed(effective, r.Kind) {
			continue
		}
		adj[r.FromID] = append(adj[r.FromID], r.ToID)
		nodes[r.FromID] = true
		nodes[r.ToID] = true
		if r.FromID == r.ToID {
			selfLoop[r.FromID] = true
		}
	}
	for from := range adj {
		sort.Strings(adj[from])
	}
	ids := make([]string, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	var comps [][]string
	for _, comp := range graphSCCs(adj, ids) {
		if len(comp) > 1 || (len(comp) == 1 && selfLoop[comp[0]]) {
			sort.Strings(comp)
			comps = append(comps, comp)
		}
	}
	sort.Slice(comps, func(i, j int) bool {
		if comps[i][0] != comps[j][0] {
			return comps[i][0] < comps[j][0]
		}
		if len(comps[i]) != len(comps[j]) {
			return len(comps[i]) < len(comps[j])
		}
		for k := range comps[i] {
			if comps[i][k] != comps[j][k] {
				return comps[i][k] < comps[j][k]
			}
		}
		return false
	})
	out.Cycles = make([]GraphCycle, 0, len(comps))
	for _, comp := range comps {
		ents, err := graphEntitiesByID(ctx, st, comp)
		if err != nil {
			return err
		}
		out.Cycles = append(out.Cycles, GraphCycle{Entities: ents})
	}
	return nil
}

// graphSCCs is Tarjan's strongly connected components over the
// adjacency map (nodes supplied sorted; adjacency lists pre-sorted) —
// the partition is unique regardless of traversal order, and callers
// sort the components' members so the output is deterministic.
func graphSCCs(adj map[string][]string, nodes []string) [][]string {
	index := 0
	indices := map[string]int{}
	lowlink := map[string]int{}
	onStack := map[string]bool{}
	var stack []string
	var comps [][]string
	var strongconnect func(v string)
	strongconnect = func(v string) {
		indices[v] = index
		lowlink[v] = index
		index++
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range adj[v] {
			if _, ok := indices[w]; !ok {
				strongconnect(w)
				if lowlink[w] < lowlink[v] {
					lowlink[v] = lowlink[w]
				}
			} else if onStack[w] && indices[w] < lowlink[v] {
				lowlink[v] = indices[w]
			}
		}
		if lowlink[v] == indices[v] {
			var comp []string
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp = append(comp, w)
				if w == v {
					break
				}
			}
			comps = append(comps, comp)
		}
	}
	for _, n := range nodes {
		if _, ok := indices[n]; !ok {
			strongconnect(n)
		}
	}
	return comps
}

// graphQueryAffected serves op=affected: the entities a changed-file
// set touches. Seeds are entities whose `file` attribute is one of the
// given paths (Hops 0); the walk expands by REVERSE reachability (who
// points at what changed) up to depth (default 1, max 5), kinds
// filterable, capped by limit with truncated. Edges are the BFS
// discovery edges. TestsOnly narrows the result to test entities
// (kind `test` when present, else the path fallback `_test.` / a
// `test|tests` path component). Unknown paths are an empty answer, not
// an error.
func graphQueryAffected(ctx context.Context, st *store.ScopeStore, out *GraphQueryResult, files []string, depth, limit int, kinds map[string]bool, testsOnly bool) error {
	want := graphFileSet(files)
	withFile, err := st.EntitiesWithAttribute(ctx, "file")
	if err != nil {
		return err
	}
	var seedIDs []string
	for _, e := range withFile {
		if want[strings.TrimPrefix(e.Attributes["file"], "./")] {
			seedIDs = append(seedIDs, e.ID)
		}
	}
	sort.Strings(seedIDs)

	type node struct {
		id   string
		hops int
	}
	hops := map[string]int{}
	ids := make([]string, 0, limit)
	var queue []node
	var edges []GraphEdge
	truncated := false
	for _, id := range seedIDs {
		if len(ids) >= limit {
			truncated = true
			break
		}
		hops[id] = 0
		ids = append(ids, id)
		queue = append(queue, node{id: id})
	}
	for len(queue) > 0 && !truncated {
		cur := queue[0]
		queue = queue[1:]
		if cur.hops >= depth {
			continue
		}
		rels, err := st.RelationsTo(ctx, cur.id)
		if err != nil {
			return err
		}
		rels = graphFilterRels(rels, kinds)
		sort.SliceStable(rels, func(i, j int) bool {
			if rels[i].FromID != rels[j].FromID {
				return rels[i].FromID < rels[j].FromID
			}
			return rels[i].Kind < rels[j].Kind
		})
		for _, r := range rels {
			if _, seen := hops[r.FromID]; seen {
				continue
			}
			if len(ids) >= limit {
				truncated = true
				break
			}
			hops[r.FromID] = cur.hops + 1
			ids = append(ids, r.FromID)
			edges = append(edges, GraphEdge{From: r.FromID, To: r.ToID, Kind: r.Kind, Attributes: r.Attributes})
			if cur.hops+1 < depth {
				queue = append(queue, node{id: r.FromID, hops: cur.hops + 1})
			}
		}
	}

	ents, err := graphEntitiesByID(ctx, st, ids)
	if err != nil {
		return err
	}
	for i := range ents {
		ents[i].Hops = hops[ents[i].ID]
	}
	if testsOnly {
		kept := make([]GraphEntity, 0, len(ents))
		for _, e := range ents {
			if graphIsTestEntity(e) {
				kept = append(kept, e)
			}
		}
		ents = kept
	}
	sort.SliceStable(ents, func(i, j int) bool {
		if ents[i].Hops != ents[j].Hops {
			return ents[i].Hops < ents[j].Hops
		}
		return ents[i].ID < ents[j].ID
	})
	out.Entities = ents
	out.Edges = graphSortEdges(edges)
	out.Truncated = truncated
	return nil
}

// graphIsTestEntity classifies a test entity deterministically: the
// enola census kind `test` when present, falling back to the path shape
// — the file base name carrying `_test.` or a `test`/`tests` path
// component.
func graphIsTestEntity(e GraphEntity) bool {
	if strings.EqualFold(e.Kind, "test") {
		return true
	}
	file := filepath.ToSlash(e.File)
	if file == "" {
		return false
	}
	if strings.Contains(path.Base(file), "_test.") {
		return true
	}
	for _, comp := range strings.Split(path.Dir(file), "/") {
		if strings.EqualFold(comp, "test") || strings.EqualFold(comp, "tests") {
			return true
		}
	}
	return false
}

// graphKindLabelFromCounts names the relation kinds a snapshot actually
// carries (sorted).
func graphKindLabelFromCounts(counts map[string]int) string {
	ks := make([]string, 0, len(counts))
	for k := range counts {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, ", ")
}

// graphPin enforces the pin contract and normalizes to the 12-hex scope
// identity (ScopeFor's own shortening; the 12-hex prefix IS the scope
// key). Vocabulary carried over from the rig-query extension: mismatch
// | unchecked. The arming is REPO-SCOPED (KS-8 review): RIG_EXPECTED_SHA
// is injected by the worker next to RIG_EXPECTED_REPO (the reviewed
// repo), and it governs only that repo's queries — every other repo
// falls back to caller-pin-required, so an armed review session does
// not dead-end cross-repo reach (the caller cannot un-arm a server env;
// a foreign reviewed revision is not an answer either).
func graphPin(repo, sha string) (string, error) {
	armed := normalizeSHAPrefix(graphQueryEnvSHA("RIG_EXPECTED_SHA"))
	armedRepo := graphQueryEnvSHA("RIG_EXPECTED_REPO")
	if armed != "" && armedRepo != "" && armedRepo != repo {
		armed = "" // the arming governs another repo; this query pins for itself
	}
	require := graphQueryEnvSHA("RIG_REQUIRE_SHA") == "1"
	sha = strings.ToLower(strings.TrimSpace(sha))

	if armed == "" {
		if sha == "" {
			return "", errors.New(graphRefusalUnpinned)
		}
		return sha12OrRefuse(sha)
	}
	if sha == "" {
		if require {
			return "", errors.New("no sha reached this query (rig sha_state=unchecked): this server demands a verified graph (RIG_REQUIRE_SHA=1) but RIG_EXPECTED_SHA's pin was not used — pass sha explicitly")
		}
		return sha12OrRefuse(armed)
	}
	if armed != "" && !graphPrefixMatch(armed, sha) {
		return "", fmt.Errorf("graph sha: %s (rig sha_state=mismatch) — refusing: this query pins another revision than the armed RIG_EXPECTED_SHA (which governs repo %q only); other revisions of THIS repo cannot be served armed — run the reviewed revision or query from an unarmed server", sha, armedRepo)
	}
	return sha12OrRefuse(sha)
}

// sha12OrRefuse validates a pin and returns the scope identity. The
// floor is ≥7 hex (the rig-query stamp floor — the proven vocabulary);
// the identity itself is codegraph.ShortSHA — the WRITE side's own
// folding, so a caller pin can never derive a scope the importer would
// have named differently (short receipts, 12-truncation, one function).
func sha12OrRefuse(sha string) (string, error) {
	if len(sha) < 7 {
		return "", fmt.Errorf("sha %q is shorter than the pin floor (7 hex; full 40 is fine) — a pin must identify a revision", sha)
	}
	for _, r := range sha {
		isHex := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')
		if !isHex {
			return "", fmt.Errorf("sha %q is not hex — the pin is a git revision (7..40 hex chars)", sha)
		}
	}
	return codegraph.ShortSHA(sha), nil
}

// normalizeSHAPrefix lowercases and strips a leading "v" (tags).
func normalizeSHAPrefix(sha string) string {
	sha = strings.ToLower(strings.TrimSpace(sha))
	sha = strings.TrimPrefix(sha, "v")
	return sha
}

// graphPrefixMatch reports prefix-compatibility in either direction (a
// 12-hex caller pin under a 40-hex armed pin and vice versa).
func graphPrefixMatch(a, b string) bool {
	short, long := a, b
	if len(short) > len(long) {
		short, long = long, short
	}
	return strings.HasPrefix(long, short)
}

// graphOpenScope opens one revision's scope read-only after the same
// checks every op needs: the scope file must exist (a miss REFUSES and
// lists the ingested revisions — indistinguishable-from-missing is not
// good enough), it must open (the ACTUAL failure, never the
// "not ingested" guidance), and its entities must prove whose graph it
// is (the slug-fold collision guard: slice names fold, the importer
// stamps the unfolded identity).
func graphOpenScope(ctx context.Context, dir, repo, sha12 string) (*store.ScopeStore, error) {
	scope := codegraph.ScopeFor(repo, sha12)
	scopePath := filepath.Join(dir, scope+".db")
	if _, err := os.Stat(scopePath); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("code-graph scope %q exists but cannot be reached: %v", scope, err)
		}
		avail, aerr := graphRevisions(ctx, dir, repo)
		if aerr != nil || len(avail) == 0 {
			return nil, fmt.Errorf(graphRefusalNoIngest, scope, repo, sha12, repo)
		}
		return nil, fmt.Errorf(graphRefusalUnknownRev, repo, sha12, scope, strings.Join(avail, ", "))
	}
	st, err := store.OpenReadOnly(ctx, dir, scope)
	if err != nil {
		return nil, fmt.Errorf("code-graph scope %q cannot be opened: %v", scope, err)
	}
	if err := graphVerifyIdentity(ctx, st, repo, scope); err != nil {
		_ = st.Close()
		return nil, err
	}
	return st, nil
}

// graphQueryDiff serves op=diff: the pure set difference between two
// ingested revisions of one repo (the store holds one immutable scope
// per SHA, so "what changed in the graph" is entities/edges present in
// one scope and absent in the other). Entity identities are content
// hashes — a move shows as remove + add. Both scopes are opened through
// the same checks as every op (pin, existence with the ingested list,
// identity stamp). Each list is sorted and capped by limit; truncated
// marks any cut.
func graphQueryDiff(ctx context.Context, dir string, a *store.ScopeStore, out *GraphQueryResult, repo, sha12A, to string, limit int) error {
	sha12B, err := sha12OrRefuse(normalizeSHAPrefix(to))
	if err != nil {
		return fmt.Errorf("diff destination: %w", err)
	}
	b, err := graphOpenScope(ctx, dir, repo, sha12B)
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()

	diff := &GraphDiff{From: sha12A, To: sha12B}
	out.Diff = diff
	if sha12B == sha12A {
		return nil
	}
	entsA, err := a.AllEntities(ctx)
	if err != nil {
		return err
	}
	entsB, err := b.AllEntities(ctx)
	if err != nil {
		return err
	}
	relsA, err := a.AllRelations(ctx)
	if err != nil {
		return err
	}
	relsB, err := b.AllRelations(ctx)
	if err != nil {
		return err
	}

	byID := func(ents []model.Entity) map[string]model.Entity {
		m := make(map[string]model.Entity, len(ents))
		for _, e := range ents {
			m[e.ID] = e
		}
		return m
	}
	setA, setB := byID(entsA), byID(entsB)
	edgeKey := func(e GraphEdge) string { return e.From + "\x00" + e.To + "\x00" + e.Kind }
	edgesByKind := func(rels []model.Relation) map[string]GraphEdge {
		m := make(map[string]GraphEdge, len(rels))
		for _, e := range graphEdges(rels) {
			m[edgeKey(e)] = e
		}
		return m
	}
	relA, relB := edgesByKind(relsA), edgesByKind(relsB)

	addedCounts, removedCounts := map[string]int{}, map[string]int{}
	for _, e := range entsB {
		if _, ok := setA[e.ID]; ok {
			continue
		}
		diff.AddedEntities = append(diff.AddedEntities, graphEntity(e))
		addedCounts[e.Kind]++
	}
	for _, e := range entsA {
		if _, ok := setB[e.ID]; ok {
			continue
		}
		diff.RemovedEntities = append(diff.RemovedEntities, graphEntity(e))
		removedCounts[e.Kind]++
	}
	for k, e := range relB {
		if _, ok := relA[k]; !ok {
			diff.AddedEdges = append(diff.AddedEdges, e)
		}
	}
	for k, e := range relA {
		if _, ok := relB[k]; !ok {
			diff.RemovedEdges = append(diff.RemovedEdges, e)
		}
	}

	sortGraphEntities := func(ents []GraphEntity) []GraphEntity {
		sort.SliceStable(ents, func(i, j int) bool {
			if ents[i].Kind != ents[j].Kind {
				return ents[i].Kind < ents[j].Kind
			}
			if ents[i].Name != ents[j].Name {
				return ents[i].Name < ents[j].Name
			}
			return ents[i].ID < ents[j].ID
		})
		return ents
	}
	diff.AddedEntities = sortGraphEntities(diff.AddedEntities)
	diff.RemovedEntities = sortGraphEntities(diff.RemovedEntities)
	diff.AddedEdges = graphSortEdges(diff.AddedEdges)
	diff.RemovedEdges = graphSortEdges(diff.RemovedEdges)
	if len(addedCounts) > 0 {
		diff.AddedCounts = addedCounts
	}
	if len(removedCounts) > 0 {
		diff.RemovedCounts = removedCounts
	}

	capList := func(n int) int {
		if n > limit {
			out.Truncated = true
			return limit
		}
		return n
	}
	diff.AddedEntities = diff.AddedEntities[:capList(len(diff.AddedEntities))]
	diff.RemovedEntities = diff.RemovedEntities[:capList(len(diff.RemovedEntities))]
	diff.AddedEdges = diff.AddedEdges[:capList(len(diff.AddedEdges))]
	diff.RemovedEdges = diff.RemovedEdges[:capList(len(diff.RemovedEdges))]
	return nil
}

// graphRevisions lists the ingested revisions for one repo slug, newest
// (lexically last) first, capped.
func graphRevisions(ctx context.Context, dir, repo string) ([]string, error) {
	scopes, err := store.Scopes(ctx, dir)
	if err != nil {
		return nil, err
	}
	prefix := "codegraph-" + codegraph.SlugFor(repo) + "-"
	var out []string
	for _, s := range scopes {
		if strings.HasPrefix(s, prefix) {
			out = append(out, strings.TrimPrefix(s, prefix))
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(out)))
	if len(out) > 10 {
		out = out[:10]
	}
	return out, nil
}

// graphResolveEntity resolves a target by exact id first, then by exact
// name among a small search — a miss names what WAS found (the agent
// refines, not retries blind).
func graphResolveEntity(ctx context.Context, st *store.ScopeStore, target string) (*GraphEntity, error) {
	e, err := st.Entity(ctx, target)
	if err == nil {
		g := graphEntity(e)
		return &g, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	rows, serr := st.SearchEntities(ctx, target, 10)
	if serr != nil {
		return nil, serr
	}
	for _, r := range rows {
		if r.Name == target {
			g := graphEntity(r)
			return &g, nil
		}
	}
	hint := "no matches"
	if len(rows) > 0 {
		names := make([]string, 0, len(rows))
		for _, r := range rows {
			names = append(names, r.Name)
		}
		hint = "near matches: " + strings.Join(names, ", ")
	}
	return nil, fmt.Errorf("no entity %q in this graph by id or exact name (%s) — op=search finds ids", target, hint)
}

// graphEntity flattens one store entity into the row shape (file/line
// from the importer's attributes; non-integer line tolerates as absent).
func graphEntity(e model.Entity) GraphEntity {
	g := GraphEntity{ID: e.ID, Kind: e.Kind, Name: e.Name, Description: e.Description, Attributes: e.Attributes}
	g.File = e.Attributes["file"]
	if n, ok := atoiSafe(e.Attributes["line"]); ok {
		g.Line = n
	}
	return g
}

func graphEntities(rows []model.Entity) []GraphEntity {
	out := make([]GraphEntity, 0, len(rows))
	for _, r := range rows {
		out = append(out, graphEntity(r))
	}
	return out
}

func graphEdges(rels []model.Relation) []GraphEdge {
	out := make([]GraphEdge, 0, len(rels))
	for _, r := range rels {
		out = append(out, GraphEdge{From: r.FromID, To: r.ToID, Kind: r.Kind, Attributes: r.Attributes})
	}
	return out
}

// atoiSafe parses a non-negative integer attribute; garbage is absence
// (the importer flattens whatever enola emitted — line is best-effort).
func atoiSafe(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
		n = n*10 + int(r-'0')
	}
	return n, true
}

// graphVerifyIdentity checks the ingested identity stamp against the
// caller's repo (one probe-read; the importer stamps ALL entities with
// the same value, so any one row answers for the scope). Legacy scopes —
// pre-stamping, ingested before the read surface existed — fail closed:
// they cannot prove whose graph they are, so they cannot answer.
func graphVerifyIdentity(ctx context.Context, st *store.ScopeStore, repo, scope string) error {
	rows, err := st.Entities(ctx, 1)
	if err != nil {
		return fmt.Errorf("code-graph scope %q is unreadable: %w", scope, err)
	}
	if len(rows) == 0 {
		return fmt.Errorf("code-graph scope %q holds no entities — the executor refuses empty graphs at import, so this scope predates that gate or was written out-of-band; re-run the code-graph workflow for this revision", scope)
	}
	stamped := rows[0].Attributes["ingested_repo"]
	if stamped == "" {
		return fmt.Errorf("code-graph scope %q predates identity stamping (no ingested_repo on its entities) — re-run the code-graph workflow for this revision to query it (an unstamped scope cannot prove whose graph it is, and scope-name folds collide)", scope)
	}
	if stamped != repo {
		return fmt.Errorf("code-graph scope %q is the graph of repo %q, not %q — the scope name folds both (%q); pin the repo you mean (the ingested revisions live under %q)", scope, stamped, repo, codegraph.SlugFor(repo), codegraph.SlugFor(stamped))
	}
	return nil
}
