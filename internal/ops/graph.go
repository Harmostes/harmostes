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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// Graph ops vocabulary (the rig verbs mapped onto the store graph shape).
const (
	GraphOpOverview   = "overview"   // kind census + relation census (the one-screen shape)
	GraphOpEntity     = "entity"     // one entity's dossier + its edges (rig: component)
	GraphOpSearch     = "search"     // FTS over entity names/descriptions (rig: search)
	GraphOpRoutes     = "routes"     // matched-route edges (the route map)
	GraphOpDeps       = "deps"       // one entity's edges, reverse = blast radius (rig: deps)
	GraphOpUnresolved = "unresolved" // one entity's PARKED edges (targets outside this scope)
)

// graphOps is the valid op set (validated exactly once, here).
var graphOps = map[string]bool{
	GraphOpOverview: true, GraphOpEntity: true, GraphOpSearch: true,
	GraphOpRoutes: true, GraphOpDeps: true, GraphOpUnresolved: true,
}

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

	Truncated bool `json:"truncated,omitempty"`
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

// GraphQuery runs one pinned code-graph query. Errors are refusals —
// worded so the caller can act (pin a revision, refine a search) rather
// than retry blind.
func (c *Core) GraphQuery(ctx context.Context, in GraphQueryInput) (*GraphQueryResult, error) {
	if c.knowledgeDir == "" {
		return nil, errors.New("graph query needs a co-located Knowledge Store — set HARMOSTES_KNOWLEDGE_DIR (the knowledge PVC mount) or --knowledge-root; SQLite is served where it lives, not over a network mount")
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
		return nil, fmt.Errorf("unknown op %q (registry: overview|entity|search|routes|deps|unresolved)", op)
	}
	limit := in.Limit
	if limit == 0 {
		limit = 40
	}
	if limit < 1 || limit > 200 {
		return nil, fmt.Errorf("limit must be 1..200 (got %d)", limit)
	}

	scope := codegraph.ScopeFor(in.Repo, sha12)
	scopePath := filepath.Join(c.knowledgeDir, scope+".db")
	if _, serr := os.Stat(scopePath); serr != nil {
		if !errors.Is(serr, os.ErrNotExist) {
			return nil, fmt.Errorf("code-graph scope %q exists but cannot be reached: %v", scope, serr)
		}
		// The one refusal with an answer attached: which revisions ARE
		// reachable for this repo slug. Indistinguishable-from-missing
		// is not good enough (the rig walk's r28 lesson).
		avail, aerr := graphRevisions(ctx, c.knowledgeDir, in.Repo)
		if aerr != nil || len(avail) == 0 {
			return nil, fmt.Errorf("no code-graph scope %q is ingested for repo %q at revision %s — run the code-graph workflow (push the revision, or trigger it) and query again", scope, in.Repo, sha12)
		}
		return nil, fmt.Errorf("no code-graph scope for repo %q at revision %s (would be %q) — ingested revisions: %s; pin one of those (serving another revision's graph is the staleness class this tool exists to refuse)", in.Repo, sha12, scope, strings.Join(avail, ", "))
	}
	st, err := store.OpenReadOnly(ctx, c.knowledgeDir, scope)
	if err != nil {
		// The path exists but will not open (perm-denied under a
		// non-root deployment, a directory landed at the scope path, I/O)
		// — surface the ACTUAL failure, never the "not ingested" guidance.
		return nil, fmt.Errorf("code-graph scope %q cannot be opened: %v", scope, err)
	}
	defer func() { _ = st.Close() }()

	// Identity verification (the slug-fold collision guard): the scope
	// NAME folds the repo and folds collide — my/org-widgets and
	// my-org/widgets derive the same scope. The importer stamps the
	// unfolded identity on every entity; one probe-read verifies it, so
	// a colliding caller gets a refusal naming the foreign identity
	// instead of a foreign graph with satisfied-looking provenance.
	if err := graphVerifyIdentity(ctx, st, in.Repo, scope); err != nil {
		return nil, err
	}

	out := &GraphQueryResult{Scope: scope, Repo: in.Repo, Revision: sha12, Op: op}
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
			return nil, errors.New("search needs a target (the term; FTS over entity names and descriptions)")
		}
		rows, err := st.SearchEntities(ctx, in.Target, limit+1)
		if err != nil {
			return nil, err
		}
		if len(rows) > limit {
			rows = rows[:limit]
			out.Truncated = true
		}
		out.Entities = graphEntities(rows)
	case GraphOpEntity, GraphOpDeps:
		if strings.TrimSpace(in.Target) == "" {
			return nil, fmt.Errorf("%s needs a target (an entity id — 32-hex content hash — or its exact name; op=search finds ids)", op)
		}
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
	}
	return out, nil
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
			return "", errors.New("sha is required — pin the revision (≥12 hex); the store serves graphs per revision and never picks one for you")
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

// graphEntitiesByID resolves edge endpoints into rows for an answer:
// sorted by id, deduplicated, missing endpoints skipped (a pending edge's
// target is outside the scope by definition; the store's FK makes any
// other miss unreachable, and tolerating it beats failing a whole answer
// over one dangling id).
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
