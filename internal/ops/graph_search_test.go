package ops

// graph_search_test.go — the search DSL on the code-graph read surface:
// the shared parser (kind:/path:/language:/generated:), the fixtures
// stamped generated flag, the filters echo and the unknown-key refusal.

import (
	"context"
	"strings"
	"testing"
)

func TestGraphQuerySearchFilters(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()
	search := func(q string) *GraphQueryResult {
		t.Helper()
		res, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpSearch, Target: q})
		if err != nil {
			t.Fatalf("search %q: %v", q, err)
		}
		return res
	}

	// Free text alone: no filters echoed.
	res := search("orders")
	if res.Filters != nil {
		t.Fatalf("plain text search echoed filters %v, want none", res.Filters)
	}

	// kind: narrows to the two fixture routes (text keeps matching the name).
	res = search("kind:route orders")
	if len(res.Entities) != 2 {
		t.Fatalf("kind:route orders = %d entities, want the two routes", len(res.Entities))
	}
	for _, e := range res.Entities {
		if e.Kind != "route" {
			t.Fatalf("kind:route returned a %s entity", e.Kind)
		}
	}
	if res.Filters["kind"] != "route" {
		t.Fatalf("filters echo = %v, want kind=route", res.Filters)
	}

	// A token with a slash degrades to the LIKE sweep and still filters.
	res = search("kind:route /api/orders/list")
	if len(res.Entities) != 2 {
		t.Fatalf("kind:route /api/orders/list = %d entities, want the two routes", len(res.Entities))
	}

	// kind:symbol + text resolves the one fixture symbol.
	res = search("kind:symbol listOrders")
	if len(res.Entities) != 1 || res.Entities[0].Name != "listOrdersThroughHelper" {
		t.Fatalf("kind:symbol listOrders = %+v, want the helper symbol", res.Entities)
	}

	// language: and path: select the consumer entities (the fixture's
	// typescript facts all live under consumer/).
	for _, q := range []string{"language:typescript", "path:consumer/"} {
		res = search(q)
		if len(res.Entities) != 3 {
			t.Fatalf("%s = %d entities, want the three consumer entities", q, len(res.Entities))
		}
		for _, e := range res.Entities {
			if !strings.HasPrefix(e.File, "consumer/") {
				t.Fatalf("%s returned %s (%s), want consumer/ facts only", q, e.Name, e.File)
			}
		}
	}
	if res = search("path:consumer/"); res.Filters["path"] != "consumer/" {
		t.Fatalf("path filter echo = %v", res.Filters)
	}

	// generated: the fixture's synthetic service is stamped generated at
	// import; true selects it, false excludes it.
	res = search("generated:true")
	if len(res.Entities) != 1 || res.Entities[0].Kind != "service" {
		t.Fatalf("generated:true = %+v, want the synthetic service", res.Entities)
	}
	if res.Filters["generated"] != "true" {
		t.Fatalf("generated filter echo = %v", res.Filters)
	}
	res = search("generated:false")
	if len(res.Entities) != 5 {
		t.Fatalf("generated:false = %d entities, want the five non-generated facts", len(res.Entities))
	}
	for _, e := range res.Entities {
		if e.Kind == "service" {
			t.Fatalf("generated:false leaked the synthetic service")
		}
	}

	// Unknown key: refusal naming the supported keys — never an FTS phrase.
	_, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpSearch, Target: "bogus:x"})
	wantErr(t, nil, err, "unknown search filter")
	wantErr(t, nil, err, "kind, path, language, generated")

	// A bad generated value refuses too.
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpSearch, Target: "generated:maybe"})
	wantErr(t, nil, err, "wants true or false")
}
