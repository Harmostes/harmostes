package store

// search_filter.go — the shared search DSL (kind:/path:/language:/
// generated: plus free text) and the filtered lexical search behind the
// code-graph search op, the CLI/MCP graph_query and the UI search box.
// One parser, one filter match, one ordering — the surfaces cannot
// drift (ADR-0024).
//
// The filter grammar is deliberately tiny and deterministic: whitespace-
// separated key:value tokens plus free-text words. Unknown keys refuse
// (a typo must not silently become an FTS phrase); every value reaches
// SQL only as a bound parameter, and the attribute filters are applied
// in Go on the scanned rows (the store's established read shape — no
// JSON SQL functions to depend on).

import (
	"context"
	"database/sql"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
)

// SearchFilterKeys is the supported filter-key set (the parser's
// allowlist and the refusal vocabulary).
var SearchFilterKeys = []string{"kind", "path", "language", "generated"}

// SearchFilter is one parsed search query. Text is the free-text part
// (FTS over entity names/descriptions); the four fields narrow it.
type SearchFilter struct {
	Text      string // free text (may be empty: a filter-only search)
	Kind      string // kind:<entity kind> — exact
	Path      string // path:<prefix or glob> — component-boundary prefix, or path.Match glob
	Language  string // language:<lang> — attribute "language", case-insensitive
	Generated *bool  // generated:true|false — the entity's generated/vendored flag
}

// ParseSearchQuery parses the shared search DSL. A token carrying a
// KNOWN key with an empty value, a generated: value that is not
// true/false, or two conflicting values for one key is an error naming
// the supported keys.
func ParseSearchQuery(q string) (SearchFilter, error) {
	var f SearchFilter
	var text []string
	keys := strings.Join(SearchFilterKeys, ", ")
	for _, tok := range strings.Fields(q) {
		// A quoted token is literal free text (quotes stripped): it
		// never parses as a filter key, so quoted terms containing ':'
		// search literally instead of tripping the unknown-key refusal.
		if len(tok) >= 2 && tok[0] == '"' && tok[len(tok)-1] == '"' {
			text = append(text, tok[1:len(tok)-1])
			continue
		}
		key, val, ok := strings.Cut(tok, ":")
		if !ok {
			text = append(text, tok)
			continue
		}
		lk := strings.ToLower(key)
		switch lk {
		case "kind", "path", "language", "generated":
		default:
			return SearchFilter{}, fmt.Errorf("unknown search filter %q — supported keys: %s (quote terms containing ':' as \"...\" or drop the colon)", key, keys)
		}
		if val == "" {
			return SearchFilter{}, fmt.Errorf("search filter %s: needs a value — supported keys: %s", lk, keys)
		}
		switch lk {
		case "kind":
			if f.Kind != "" && f.Kind != val {
				return SearchFilter{}, fmt.Errorf("conflicting kind: filters %q and %q", f.Kind, val)
			}
			f.Kind = val
		case "path":
			// A malformed glob must refuse, never silently match 0
			// rows: SearchPathMatch discards path.ErrBadPattern, so the
			// parser validates the pattern once, up front.
			if strings.ContainsAny(val, `*?[`) {
				if _, err := path.Match(val, ""); err != nil {
					return SearchFilter{}, fmt.Errorf("search filter path: invalid glob %q: %v", val, err)
				}
			}
			if f.Path != "" && f.Path != val {
				return SearchFilter{}, fmt.Errorf("conflicting path: filters %q and %q", f.Path, val)
			}
			f.Path = val
		case "language":
			lv := strings.ToLower(val)
			if f.Language != "" && f.Language != lv {
				return SearchFilter{}, fmt.Errorf("conflicting language: filters %q and %q", f.Language, lv)
			}
			f.Language = lv
		case "generated":
			b, err := strconv.ParseBool(strings.ToLower(val))
			if err != nil {
				return SearchFilter{}, fmt.Errorf("search filter generated: wants true or false (got %q)", val)
			}
			if f.Generated != nil && *f.Generated != b {
				return SearchFilter{}, fmt.Errorf("conflicting generated: filters (got %q)", val)
			}
			f.Generated = &b
		}
	}
	f.Text = strings.Join(text, " ")
	return f, nil
}

// Applied echoes the field filters that were set (the `filters` map on
// a query result — the caller sees what narrowed the answer). The free
// text is the query itself and is not echoed.
func (f SearchFilter) Applied() map[string]string {
	out := map[string]string{}
	if f.Kind != "" {
		out["kind"] = f.Kind
	}
	if f.Path != "" {
		out["path"] = f.Path
	}
	if f.Language != "" {
		out["language"] = f.Language
	}
	if f.Generated != nil {
		out["generated"] = strconv.FormatBool(*f.Generated)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// hasFieldFilters reports whether any key:value filter is set.
func (f SearchFilter) hasFieldFilters() bool {
	return f.Kind != "" || f.Path != "" || f.Language != "" || f.Generated != nil
}

// Matches reports whether one entity satisfies the filter's field
// constraints (Text is the search term, applied by the store query).
func (f SearchFilter) Matches(e model.Entity) bool {
	if f.Kind != "" && e.Kind != f.Kind {
		return false
	}
	if f.Language != "" && !strings.EqualFold(e.Attributes["language"], f.Language) {
		return false
	}
	if f.Generated != nil && IsGenerated(e) != *f.Generated {
		return false
	}
	if f.Path != "" && !SearchPathMatch(f.Path, e.Attributes["file"]) {
		return false
	}
	return true
}

// IsGenerated reports whether an entity carries the importer's
// generated/ambient flag (the "generated" attribute set at import).
func IsGenerated(e model.Entity) bool { return e.Attributes["generated"] == "true" }

// SearchPathMatch reports whether an entity's file matches a path:
// filter. A pattern with glob metacharacters is a path.Match pattern
// ('*' does not cross '/'); otherwise it is a path PREFIX on component
// boundaries — "internal/graph" matches internal/graph/x.go and never
// internal/graphql/x.go.
func SearchPathMatch(pattern, file string) bool {
	pattern = cleanSearchPath(pattern)
	file = cleanSearchPath(file)
	if pattern == "" || file == "" {
		return false
	}
	if strings.ContainsAny(pattern, `*?[`) {
		ok, err := path.Match(pattern, file)
		return err == nil && ok
	}
	prefix := strings.TrimSuffix(pattern, "/")
	if file == prefix {
		return true
	}
	return strings.HasPrefix(file, prefix+"/")
}

func cleanSearchPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	return p
}

// SearchEntities is the unfiltered lexical search (no DSL) used by
// exact-name resolution and the pre-DSL callers: FTS5 ranks exact
// tokens, a LIKE sweep merges in substring/camelCase hits (the rig
// contract, ADR-0009 as amended — "envelope" must find
// "NodeResultEnvelope"). It is deliberately UN-DAMPED: a generated
// entity named exactly like the target must stay reachable for
// graphResolveEntity (damping is a DSL-result ranking choice, not an
// exact-lookup filter). Callers that accept user-typed query grammar
// (the graph search op, the UI search box) parse it with
// ParseSearchQuery and call SearchEntitiesFiltered.
func (s *ScopeStore) SearchEntities(ctx context.Context, query string, limit int) ([]model.Entity, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	seen := map[string]bool{}
	var out []model.Entity

	if matchable(query) {
		rows, err := s.db.QueryContext(ctx,
			`SELECT e.id, e.kind, e.name, e.description, e.attributes_json, e.created_at, e.updated_at
			 FROM entities e JOIN entities_fts f ON f.entity_id = e.id
			 WHERE entities_fts MATCH ? ORDER BY rank LIMIT ?`, query, limit)
		if err != nil {
			return nil, fmt.Errorf("knowledge/store: search entities: %w", err)
		}
		got, err := collectEntities(rows, seen)
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("knowledge/store: search entities: %w", err)
		}
		out = append(out, got...)
	}
	// The LIKE sweep: every token as a substring, case-insensitive.
	// LIKE has no default escape character — '%' and '_' are wildcards —
	// so tokens are escaped and ESCAPE '\' declared; otherwise a query
	// token like "well_known" over-matches ("wellXknown thing").
	for _, tok := range strings.Fields(query) {
		pat := "%" + escapeLike(tok) + "%"
		rows, err := s.db.QueryContext(ctx,
			`SELECT id, kind, name, description, attributes_json, created_at, updated_at
			 FROM entities WHERE name LIKE ? ESCAPE '\' OR description LIKE ? ESCAPE '\' ORDER BY name LIMIT ?`,
			pat, pat, limit)
		if err != nil {
			return nil, fmt.Errorf("knowledge/store: search entities (sweep): %w", err)
		}
		got, err := collectEntities(rows, seen)
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("knowledge/store: search entities (sweep): %w", err)
		}
		out = append(out, got...)
		if len(out) >= limit {
			break
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// SearchEntitiesFiltered is the lexical search behind the shared DSL.
// Ranking is deterministic: the FTS tier is ordered by (rank, id), the
// LIKE sweep and a filter-only scan by (name, id); the damping is a
// STABLE PARTITION that puts every non-generated match before every
// generated/vendored one while each group keeps its relevance order.
func (s *ScopeStore) SearchEntitiesFiltered(ctx context.Context, f SearchFilter, limit int) ([]model.Entity, error) {
	f.Text = strings.TrimSpace(f.Text)
	if limit <= 0 {
		limit = 20
	}
	if f.Text == "" && !f.hasFieldFilters() {
		return nil, nil
	}
	seen := map[string]bool{}
	var out []model.Entity

	if f.Text != "" {
		if matchable(f.Text) {
			rows, err := s.db.QueryContext(ctx,
				`SELECT e.id, e.kind, e.name, e.description, e.attributes_json, e.created_at, e.updated_at
				 FROM entities e JOIN entities_fts ON entities_fts.entity_id = e.id
				 WHERE entities_fts MATCH ? ORDER BY rank, e.id`, f.Text)
			if err != nil {
				return nil, fmt.Errorf("knowledge/store: search entities: %w", err)
			}
			got, err := collectFiltered(rows, seen, f)
			_ = rows.Close()
			if err != nil {
				return nil, fmt.Errorf("knowledge/store: search entities: %w", err)
			}
			out = append(out, got...)
		}
		// The LIKE sweep: every token as a substring, case-insensitive.
		// LIKE has no default escape character — '%' and '_' are wildcards —
		// so tokens are escaped and ESCAPE '\' declared; otherwise a query
		// token like "well_known" over-matches ("wellXknown thing").
		for _, tok := range strings.Fields(f.Text) {
			pat := "%" + escapeLike(tok) + "%"
			rows, err := s.db.QueryContext(ctx,
				`SELECT id, kind, name, description, attributes_json, created_at, updated_at
				 FROM entities WHERE name LIKE ? ESCAPE '\' OR description LIKE ? ESCAPE '\' ORDER BY name, id`,
				pat, pat)
			if err != nil {
				return nil, fmt.Errorf("knowledge/store: search entities (sweep): %w", err)
			}
			got, err := collectFiltered(rows, seen, f)
			_ = rows.Close()
			if err != nil {
				return nil, fmt.Errorf("knowledge/store: search entities (sweep): %w", err)
			}
			out = append(out, got...)
		}
	} else {
		// Filter-only search: scan entities in (name, id) order.
		rows, err := s.db.QueryContext(ctx,
			`SELECT id, kind, name, description, attributes_json, created_at, updated_at
			 FROM entities ORDER BY name, id`)
		if err != nil {
			return nil, fmt.Errorf("knowledge/store: search entities: %w", err)
		}
		got, err := collectFiltered(rows, seen, f)
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("knowledge/store: search entities: %w", err)
		}
		out = append(out, got...)
	}

	// Damping: generated/vendored results never outrank non-generated
	// ones; each group keeps its relevance order (stable partition).
	sort.SliceStable(out, func(i, j int) bool {
		gi, gj := IsGenerated(out[i]), IsGenerated(out[j])
		return !gi && gj
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// collectFiltered scans search rows, keeping only entities the filter
// accepts (a rejected row still counts as seen — it cannot match by any
// path). Shape mirrors collectEntities in store.go.
func collectFiltered(rows *sql.Rows, seen map[string]bool, f SearchFilter) ([]model.Entity, error) {
	var out []model.Entity
	for rows.Next() {
		var e model.Entity
		var attrs, created, updated string
		if err := rows.Scan(&e.ID, &e.Kind, &e.Name, &e.Description, &attrs, &created, &updated); err != nil {
			return nil, err
		}
		if seen[e.ID] {
			continue
		}
		seen[e.ID] = true
		var err error
		if e.Attributes, err = unmarshalAttributes(attrs); err != nil {
			return nil, err
		}
		if !f.Matches(e) {
			continue
		}
		if e.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
			return nil, fmt.Errorf("created_at: %w", err)
		}
		if e.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated); err != nil {
			return nil, fmt.Errorf("updated_at: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// escapeLike escapes the LIKE wildcards and the escape character
// itself for use with `ESCAPE '\'`.
func escapeLike(tok string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(tok)
}

// matchable reports whether a query is safe to hand to FTS5 MATCH as-is
// (plain barewords and spaces). Anything with FTS query syntax goes
// straight to the LIKE sweep — honest degradation, not an error. Note
// the hyphen is deliberately absent: `-` is FTS5 query syntax (a
// bareword followed by `-other` parses as a column filter and fails
// the match with a SQL error), so "e-mail" must degrade to the sweep.
func matchable(q string) bool {
	for _, r := range q {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == ' ', r == '_':
		default:
			return false
		}
	}
	return strings.TrimSpace(q) != ""
}
