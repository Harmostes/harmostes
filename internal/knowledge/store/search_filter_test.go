package store

// search_filter_test.go — the shared search DSL (kind:/path:/language:/
// generated: + free text) and the filtered lexical search that serves
// the graph search op, CLI/MCP graph_query and the UI search box.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
)

func TestParseSearchQuery(t *testing.T) {
	// Bare text stays text.
	f, err := ParseSearchQuery("orders helper")
	if err != nil || f.Text != "orders helper" || f.hasFieldFilters() {
		t.Fatalf("bare text: got %+v err=%v", f, err)
	}
	// Every filter, keys case-insensitive, free text merged.
	f, err = ParseSearchQuery("KIND:route Path:services/ Language:GO generated:false listOrders")
	if err != nil {
		t.Fatalf("full query: %v", err)
	}
	if f.Kind != "route" || f.Path != "services/" || f.Language != "go" || f.Generated == nil || *f.Generated ||
		f.Text != "listOrders" {
		t.Fatalf("full query parsed %+v", f)
	}
	if got := f.Applied(); got["kind"] != "route" || got["path"] != "services/" || got["language"] != "go" || got["generated"] != "false" {
		t.Fatalf("Applied() = %v", got)
	}
	// Filter-only query: no text, no error.
	f, err = ParseSearchQuery("kind:symbol")
	if err != nil || f.Text != "" || f.Kind != "symbol" {
		t.Fatalf("filter-only: got %+v err=%v", f, err)
	}
	// A repeated identical filter is harmless.
	if _, err = ParseSearchQuery("kind:route kind:route"); err != nil {
		t.Fatalf("repeated identical filter: %v", err)
	}

	// Refusals: unknown key (typo must not become an FTS phrase), empty
	// value, bad generated value, conflicting duplicates.
	for _, tc := range []struct{ q, want string }{
		{"bogus:x", "unknown search filter"},
		{"kind:", "needs a value"},
		{"generated:maybe", "wants true or false"},
		{"kind:route kind:symbol", "conflicting kind"},
		{"language:go language:python", "conflicting language"},
		{"generated:true generated:false", "conflicting generated"},
		{"orders knd:route", "supported keys: kind, path, language, generated"},
		{"path:[", "invalid glob"},
		{"path:server/[", "invalid glob"},
	} {
		if _, err := ParseSearchQuery(tc.q); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ParseSearchQuery(%q): want refusal containing %q, got %v", tc.q, tc.want, err)
		}
	}
	// Quoted tokens are literal text: quotes stripped, never a filter key.
	for _, tc := range []struct{ q, want string }{
		{`"orders"`, "orders"},
		{`"http://x"`, "http://x"},
		{`kind:symbol "orders"`, "orders"},
	} {
		f, err := ParseSearchQuery(tc.q)
		if err != nil || f.Text != tc.want {
			t.Errorf("ParseSearchQuery(%q) = %+v err=%v, want Text %q", tc.q, f, err, tc.want)
		}
	}
	// Applied() with no filters is nil (not an empty map).
	if got := (SearchFilter{Text: "orders"}).Applied(); got != nil {
		t.Errorf("Applied() with no field filters = %v, want nil", got)
	}
}

func TestSearchPathMatch(t *testing.T) {
	for _, tc := range []struct {
		pattern, file string
		want          bool
	}{
		{"internal/graph", "internal/graph/executor.go", true},
		{"internal/graph/", "internal/graph/executor.go", true},
		{"internal/graph", "internal/graph", true},
		// component boundary: graph must never match graphql
		{"internal/graph", "internal/graphql/x.go", false},
		{"internal/graph/", "internal/graphql/x.go", false},
		// prefix only — a suffix is not a path filter
		{"graph", "internal/graph/x.go", false},
		// globs: path.Match, '*' does not cross '/'
		{"internal/graph/*", "internal/graph/executor.go", true},
		{"internal/graph/*", "internal/graph/sub/x.go", false},
		{"*.pb.go", "server/routes/orders.pb.go", false}, // '*' does not cross '/'
		{"server/*.pb.go", "server/orders.pb.go", true},
		// normalisation
		{"./internal/graph", "internal/graph/x.go", true},
		{"/internal/graph", "internal/graph/x.go", true},
		{"", "internal/graph/x.go", false},
		{"internal/graph", "", false},
	} {
		if got := SearchPathMatch(tc.pattern, tc.file); got != tc.want {
			t.Errorf("SearchPathMatch(%q, %q) = %v, want %v", tc.pattern, tc.file, got, tc.want)
		}
	}
}

// seedSearchScope seeds a codegraph-shaped scope: kinds, paths,
// languages and the importer's generated flag.
func seedSearchScope(t *testing.T) *ScopeStore {
	t.Helper()
	s := openTestScope(t)
	ents := []model.EntityWrite{
		{ID: "a-route", Kind: "route", Name: "/api/orders/list",
			Attributes: map[string]string{"file": "server/routes/orders.js", "language": "javascript"}},
		{ID: "b-symbol", Kind: "symbol", Name: "ordersHelper",
			Attributes: map[string]string{"file": "server/orders.go", "language": "go"}},
		{ID: "c-symbol-gen", Kind: "symbol", Name: "OrdersHelper",
			Attributes: map[string]string{"file": "server/orders.pb.go", "language": "go", "generated": "true"}},
		{ID: "d-module-vendor", Kind: "module", Name: "ordersLib",
			Attributes: map[string]string{"file": "vendor/orders/index.js", "language": "javascript", "generated": "true"}},
		{ID: "e-symbol-ts", Kind: "symbol", Name: "listOrders",
			Attributes: map[string]string{"file": "consumer/src/orders.ts", "language": "typescript"}},
		{ID: "f-symbol-serverless", Kind: "symbol", Name: "serverlessOrders",
			Attributes: map[string]string{"file": "serverless/orders.go", "language": "go"}},
		{ID: "g-symbol-hyphen", Kind: "symbol", Name: "well-known-orders",
			Attributes: map[string]string{"file": "server/orders-legacy.go", "language": "go"}},
	}
	for _, e := range ents {
		if err := s.UpsertEntity(context.Background(), model.EntityWrite{
			ID: e.ID, Kind: e.Kind, Name: e.Name, Attributes: e.Attributes, Provenance: testProv,
		}); err != nil {
			t.Fatalf("upsert %s: %v", e.ID, err)
		}
	}
	return s
}

func searchIDs(t *testing.T, s *ScopeStore, q string, limit int) []string {
	t.Helper()
	f, err := ParseSearchQuery(q)
	if err != nil {
		t.Fatalf("parse %q: %v", q, err)
	}
	rows, err := s.SearchEntitiesFiltered(context.Background(), f, limit)
	if err != nil {
		t.Fatalf("search %q: %v", q, err)
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

func containsID(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

func TestSearchEntitiesFilteredDamping(t *testing.T) {
	s := seedSearchScope(t)
	ctx := context.Background()

	// Free text "orders": every orders entity matches; the generated ones
	// (c, d) are damped BELOW every non-generated match even though their
	// names/descriptions can rank as well (stable partition).
	f, err := ParseSearchQuery("orders")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.SearchEntitiesFiltered(ctx, f, 20)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(rows) < 6 {
		t.Fatalf("search orders returned %d rows, want the six orders entities: %v", len(rows), searchIDs(t, s, "orders", 20))
	}
	seenGen := false
	for _, r := range rows {
		gen := IsGenerated(r)
		if gen {
			seenGen = true
		}
		if !gen && seenGen {
			t.Fatalf("non-generated %s ranked after a generated match — damping is not a partition", r.ID)
		}
	}
	if !seenGen {
		t.Fatal("the generated entities must still be returned (damped, not dropped)")
	}

	// Limit caps after damping: the top row can never be generated.
	rows, err = s.SearchEntitiesFiltered(ctx, SearchFilter{Text: "orders"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || IsGenerated(rows[0]) {
		t.Fatalf("limit 1 damping = %+v, want a non-generated row", rows)
	}
}

func TestSearchEntitiesFilteredFilters(t *testing.T) {
	s := seedSearchScope(t)
	ctx := context.Background()

	// kind: exact.
	if ids := searchIDs(t, s, "kind:route", 20); len(ids) != 1 || ids[0] != "a-route" {
		t.Fatalf("kind:route = %v, want [a-route]", ids)
	}
	// path: component boundary (server/ matches serverless/ NOT at all).
	ids := searchIDs(t, s, "path:server/", 20)
	if containsID(ids, "f-symbol-serverless") {
		t.Fatalf("path:server/ leaked serverless/entity: %v", ids)
	}
	for _, want := range []string{"a-route", "b-symbol", "c-symbol-gen", "g-symbol-hyphen"} {
		if !containsID(ids, want) {
			t.Errorf("path:server/ missing %s (got %v)", want, ids)
		}
	}
	// path: glob — '*' does not cross '/'.
	ids = searchIDs(t, s, "path:server/*.pb.go", 20)
	if len(ids) != 1 || ids[0] != "c-symbol-gen" {
		t.Fatalf("path:server/*.pb.go = %v, want [c-symbol-gen]", ids)
	}
	// language: case-insensitive exact.
	ids = searchIDs(t, s, "language:TYPESCRIPT", 20)
	if len(ids) != 1 || ids[0] != "e-symbol-ts" {
		t.Fatalf("language:typescript = %v, want [e-symbol-ts]", ids)
	}
	// generated:true / false partitions the scope.
	if ids = searchIDs(t, s, "generated:true", 20); len(ids) != 2 || !containsID(ids, "c-symbol-gen") || !containsID(ids, "d-module-vendor") {
		t.Fatalf("generated:true = %v, want c and d", ids)
	}
	if ids = searchIDs(t, s, "generated:false", 20); containsID(ids, "c-symbol-gen") || containsID(ids, "d-module-vendor") || !containsID(ids, "b-symbol") {
		t.Fatalf("generated:false = %v, want every non-generated row and no generated one", ids)
	}
	// Text + filters combine (kind + language + generated + text): the
	// LIKE sweep's substring hits (serverlessOrders) pass the same filters.
	ids = searchIDs(t, s, "kind:symbol language:go generated:false orders", 20)
	if len(ids) != 3 || !containsID(ids, "b-symbol") || !containsID(ids, "g-symbol-hyphen") || !containsID(ids, "f-symbol-serverless") {
		t.Fatalf("combined = %v, want b-symbol, g-symbol-hyphen and f-symbol-serverless", ids)
	}
	// A path filter on the same query drops the serverless entity (boundary).
	ids = searchIDs(t, s, "kind:symbol language:go generated:false path:server orders", 20)
	if len(ids) != 2 || !containsID(ids, "b-symbol") || !containsID(ids, "g-symbol-hyphen") {
		t.Fatalf("combined + path = %v, want b-symbol and g-symbol-hyphen", ids)
	}
	// LIKE fallback (hyphen is FTS syntax → sweep) keeps applying filters.
	ids = searchIDs(t, s, "kind:symbol well-known", 20)
	if len(ids) != 1 || ids[0] != "g-symbol-hyphen" {
		t.Fatalf("LIKE fallback + kind filter = %v, want [g-symbol-hyphen]", ids)
	}
	// A kind nothing matches is an empty answer, not an error.
	if ids = searchIDs(t, s, "kind:nosuch", 20); len(ids) != 0 {
		t.Fatalf("kind:nosuch = %v, want empty", ids)
	}
	// Empty query (no text, no filters) answers nothing.
	if rows, err := s.SearchEntitiesFiltered(ctx, SearchFilter{}, 20); err != nil || len(rows) != 0 {
		t.Fatalf("empty filter = %v err=%v, want empty", rows, err)
	}
	// Quoted literal terms search the same rows as unquoted terms.
	if ids := searchIDs(t, s, `"orders"`, 20); len(ids) != 7 {
		t.Fatalf(`quoted "orders" = %v, want all seven orders rows`, ids)
	}
	// SearchEntities stays the raw-text entry point (no DSL parsing).
	rows, err := s.SearchEntities(ctx, "orders", 20)
	if err != nil || len(rows) < 6 {
		t.Fatalf("SearchEntities(orders) = %d rows err=%v", len(rows), err)
	}
}

// TestSearchEntitiesUndampedExactName pins the exact-name lookup path:
// graphResolveEntity searches via SearchEntities and picks the first
// Name==target row, so generated entities must not be damped out of
// that small result window.
func TestSearchEntitiesUndampedExactName(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()
	upsert := func(id, name string, gen bool) {
		t.Helper()
		attrs := map[string]string{"file": "internal/pb/envelope.pb.go"}
		if gen {
			attrs["generated"] = "true"
		}
		if err := s.UpsertEntity(ctx, model.EntityWrite{
			ID: id, Kind: "symbol", Name: name, Attributes: attrs, Provenance: testProv,
		}); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}
	upsert("gen-envelope", "NodeResultEnvelope", true)
	for i := 0; i < 12; i++ {
		upsert(fmt.Sprintf("non-gen-%02d", i), fmt.Sprintf("NodeResultEnvelope%02d", i), false)
	}
	rows, err := s.SearchEntities(ctx, "NodeResultEnvelope", 10)
	if err != nil {
		t.Fatalf("SearchEntities: %v", err)
	}
	found := false
	for _, r := range rows {
		if r.ID == "gen-envelope" && r.Name == "NodeResultEnvelope" {
			found = true
		}
	}
	if !found {
		ids := make([]string, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		t.Fatalf("generated exact-name entity truncated out of SearchEntities(10): got %v", ids)
	}
}
