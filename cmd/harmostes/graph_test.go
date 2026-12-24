package main

// graph_test.go — the CLI flag wiring for the multi-hop graph ops
// (--depth/--to/--kinds): flags parse through the noun dispatcher into
// GraphQueryInput and reach a real fixture store.

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
	"github.com/Harmostes/harmostes/internal/ops"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func graphCLIFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	snap, err := codegraph.LoadSnapshotDir(filepath.Join("..", "..", "internal", "knowledge", "codegraph", "testdata", "snapshot"))
	if err != nil {
		t.Fatalf("load fixture snapshot: %v", err)
	}
	const repo, sha = "acme/widget", "abc1234def0"
	st, err := store.Open(context.Background(), dir, codegraph.ScopeFor(repo, sha))
	if err != nil {
		t.Fatalf("open scope: %v", err)
	}
	if _, err := codegraph.Import(context.Background(), st, snap, model.Provenance{Attempt: "att-fixture", Node: "snapshot"}, repo); err != nil {
		t.Fatalf("import fixture: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestGraphQueryCLIFlags(t *testing.T) {
	dir := graphCLIFixture(t)
	factory := func(cfg ops.Config) (*ops.Core, error) {
		return ops.NewWithClientAndKnowledge(nil, "fleet", nil, cfg.KnowledgeDir), nil
	}
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(context.Background(), args, &out, &errb, factory)
		return code, out.String(), errb.String()
	}
	const (
		serverModule = "5a91f0d2c29a914dcf2dff3e828df834"
		clientRoute  = "7dbc6d76cc81f49ec323112107565d06"
	)

	// --depth reaches impact: depth 1 stops at the direct callers
	// (server route + service), not the depth-2 client route.
	code, stdout, stderr := run("graph", "query", "acme/widget", "abc1234def0", "impact",
		"--target", serverModule, "--depth", "1", "--knowledge-root", dir, "-o", "json")
	if code != 0 {
		t.Fatalf("graph query impact: code=%d stderr=%q", code, stderr)
	}
	var res ops.GraphQueryResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("json: %v (%q)", err, stdout)
	}
	if len(res.Entities) != 2 {
		t.Fatalf("impact --depth 1 entities = %+v, want the two direct callers", res.Entities)
	}
	for _, e := range res.Entities {
		if e.Hops != 1 {
			t.Fatalf("impact --depth 1 entity %s hops = %d, want 1 (depth must reach the op)", e.Name, e.Hops)
		}
	}

	// --kinds narrows the walk to depends_on: only the service.
	code, stdout, stderr = run("graph", "query", "acme/widget", "abc1234def0", "impact",
		"--target", serverModule, "--depth", "1", "--kinds", "depends_on",
		"--knowledge-root", dir, "-o", "json")
	if code != 0 {
		t.Fatalf("graph query impact kinds: code=%d stderr=%q", code, stderr)
	}
	res = ops.GraphQueryResult{}
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("json: %v (%q)", err, stdout)
	}
	if len(res.Entities) != 1 || res.Entities[0].Kind != "service" {
		t.Fatalf("impact --kinds depends_on entities = %+v, want the service only", res.Entities)
	}

	// --to reaches path; the table register renders the steps.
	code, stdout, stderr = run("graph", "query", "acme/widget", "abc1234def0", "path",
		"--target", clientRoute, "--to", serverModule, "--knowledge-root", dir)
	if code != 0 {
		t.Fatalf("graph query path: code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "--matched-route-->") || !strings.Contains(stdout, "--declares-->") {
		t.Fatalf("path table missing steps: %q", stdout)
	}

	// --kinds excludes the only route: honest no-path note in the table.
	code, stdout, stderr = run("graph", "query", "acme/widget", "abc1234def0", "path",
		"--target", clientRoute, "--to", serverModule, "--kinds", "declares", "--knowledge-root", dir)
	if code != 0 {
		t.Fatalf("path kind filtered: code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "note: no directed path") {
		t.Fatalf("path kind filtered table missing note: %q", stdout)
	}

	// --to missing is a refusal, not an empty answer.
	code, _, stderr = run("graph", "query", "acme/widget", "abc1234def0", "path",
		"--target", clientRoute, "--knowledge-root", dir)
	if code == 0 || !strings.Contains(stderr, "destination") {
		t.Fatalf("path without --to: code=%d stderr=%q", code, stderr)
	}
}

// TestMCPGraphQueryMultiHop: the MCP schema carries depth/to/kinds and the
// handler forwards them to the same ops function the CLI uses (one
// implementation, two transports).
func TestMCPGraphQueryMultiHop(t *testing.T) {
	dir := graphCLIFixture(t)
	core := ops.NewWithClientAndKnowledge(nil, "fleet", nil, dir)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server := serverFor(core, versionValue)
	go func() { _ = server.Run(ctx, serverTransport) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	sess, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	const (
		serverModule = "5a91f0d2c29a914dcf2dff3e828df834"
		clientRoute  = "7dbc6d76cc81f49ec323112107565d06"
	)

	// depth 1 stops at the two direct callers (depth 2 would add the client route).
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "graph_query", Arguments: map[string]any{
		"repo": "acme/widget", "sha": "abc1234def0", "op": "impact",
		"target": serverModule, "depth": 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("graph_query impact errored: %s", firstText(t, res))
	}
	var out ops.GraphQueryResult
	if err := json.Unmarshal([]byte(firstText(t, res)), &out); err != nil {
		t.Fatalf("graph_query output must be JSON: %v (%s)", err, firstText(t, res))
	}
	if len(out.Entities) != 2 {
		t.Fatalf("impact via MCP = %+v, want the two direct callers (depth must reach the op)", out.Entities)
	}
	for _, e := range out.Entities {
		if e.Hops != 1 {
			t.Fatalf("impact via MCP entity %s hops = %d, want 1", e.Name, e.Hops)
		}
	}

	// kinds narrows the walk to depends_on: only the service.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{Name: "graph_query", Arguments: map[string]any{
		"repo": "acme/widget", "sha": "abc1234def0", "op": "impact",
		"target": serverModule, "depth": 1, "kinds": []string{"depends_on"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("graph_query impact kinds errored: %s", firstText(t, res))
	}
	out = ops.GraphQueryResult{}
	if err := json.Unmarshal([]byte(firstText(t, res)), &out); err != nil {
		t.Fatalf("graph_query output must be JSON: %v (%s)", err, firstText(t, res))
	}
	if len(out.Entities) != 1 || out.Entities[0].Kind != "service" {
		t.Fatalf("impact via MCP kinds = %+v, want the service only (kinds must reach the op)", out.Entities)
	}

	res, err = sess.CallTool(ctx, &mcp.CallToolParams{Name: "graph_query", Arguments: map[string]any{
		"repo": "acme/widget", "sha": "abc1234def0", "op": "path",
		"target": clientRoute, "to": serverModule,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("graph_query path errored: %s", firstText(t, res))
	}
	out = ops.GraphQueryResult{}
	if err := json.Unmarshal([]byte(firstText(t, res)), &out); err != nil {
		t.Fatalf("graph_query path output must be JSON: %v (%s)", err, firstText(t, res))
	}
	if len(out.Steps) != 2 || out.Steps[0].Kind != "matched-route" || out.Steps[1].Kind != "declares" {
		t.Fatalf("path via MCP steps = %+v, want matched-route then declares (to must reach the op)", out.Steps)
	}
}

// TestGraphContextCLIAndMCP: the context dossier reaches the CLI verb,
// the `graph query ... context` form, and both MCP tools (graph_context
// and graph_query op=context) — one ops implementation behind all of
// them.
func TestGraphContextCLIAndMCP(t *testing.T) {
	dir := graphCLIFixture(t)
	factory := func(cfg ops.Config) (*ops.Core, error) {
		return ops.NewWithClientAndKnowledge(nil, "fleet", nil, cfg.KnowledgeDir), nil
	}
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(context.Background(), args, &out, &errb, factory)
		return code, out.String(), errb.String()
	}
	const (
		serverModule = "5a91f0d2c29a914dcf2dff3e828df834"
	)

	// graph context <repo> <sha> <target> — the dedicated CLI verb.
	code, stdout, stderr := run("graph", "context", "acme/widget", "abc1234def0", serverModule,
		"--knowledge-root", dir, "-o", "json")
	if code != 0 {
		t.Fatalf("graph context: code=%d stderr=%q", code, stderr)
	}
	var res ops.GraphQueryResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("json: %v (%q)", err, stdout)
	}
	if res.Op != "context" || res.Context == nil || res.Context.Subject == nil || res.Context.Subject.ID != serverModule {
		t.Fatalf("graph context payload = %+v", res.Context)
	}
	if len(res.Context.Groups) != 2 {
		t.Fatalf("groups = %+v, want in/declares + in/depends_on", res.Context.Groups)
	}

	// Missing positionals is a usage error, not a query.
	code, _, stderr = run("graph", "context", "acme/widget", "abc1234def0")
	if code != 2 || !strings.Contains(stderr, "graph context needs <repo> <sha> <target>") {
		t.Fatalf("graph context usage: code=%d stderr=%q", code, stderr)
	}

	// graph query ... context --budget reaches the op (and refuses out of range).
	code, stdout, stderr = run("graph", "query", "acme/widget", "abc1234def0", "context", serverModule,
		"--budget", "20000", "--knowledge-root", dir, "-o", "json")
	if code != 0 {
		t.Fatalf("graph query context: code=%d stderr=%q", code, stderr)
	}
	res = ops.GraphQueryResult{}
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("json: %v (%q)", err, stdout)
	}
	if res.Context == nil || res.Context.Budget != 20000 {
		t.Fatalf("--budget did not reach the op: %+v", res.Context)
	}
	code, _, stderr = run("graph", "query", "acme/widget", "abc1234def0", "context", serverModule,
		"--budget", "100", "--knowledge-root", dir)
	if code == 0 || !strings.Contains(stderr, "budget must be 500..20000") {
		t.Fatalf("--budget out of range: code=%d stderr=%q", code, stderr)
	}

	// CLI context table renders the dossier (not just JSON).
	code, stdout, stderr = run("graph", "context", "acme/widget", "abc1234def0", serverModule, "--knowledge-root", dir)
	if code != 0 {
		t.Fatalf("graph context table: code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "in declares:") || !strings.Contains(stdout, "budget ") {
		t.Fatalf("context table = %q", stdout)
	}

	core := ops.NewWithClientAndKnowledge(nil, "fleet", nil, dir)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server := serverFor(core, versionValue)
	go func() { _ = server.Run(ctx, serverTransport) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	sess, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	// graph_context: the dedicated tool carries the dossier contract.
	resp, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "graph_context", Arguments: map[string]any{
		"repo": "acme/widget", "sha": "abc1234def0", "target": serverModule, "budget": 20000,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.IsError {
		t.Fatalf("graph_context errored: %s", firstText(t, resp))
	}
	res = ops.GraphQueryResult{}
	if err := json.Unmarshal([]byte(firstText(t, resp)), &res); err != nil {
		t.Fatalf("graph_context output must be JSON: %v (%s)", err, firstText(t, resp))
	}
	if res.Context == nil || res.Context.Subject == nil || res.Context.Budget != 20000 {
		t.Fatalf("graph_context via MCP = %+v", res.Context)
	}
	// budget refusal surfaces as a tool error naming the range.
	resp, err = sess.CallTool(ctx, &mcp.CallToolParams{Name: "graph_context", Arguments: map[string]any{
		"repo": "acme/widget", "sha": "abc1234def0", "target": serverModule, "budget": 100,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.IsError || !strings.Contains(firstText(t, resp), "budget must be 500..20000") {
		t.Fatalf("graph_context bad budget: isError=%v text=%s", resp.IsError, firstText(t, resp))
	}
	// graph_query op=context with budget still works (one implementation).
	resp, err = sess.CallTool(ctx, &mcp.CallToolParams{Name: "graph_query", Arguments: map[string]any{
		"repo": "acme/widget", "sha": "abc1234def0", "op": "context", "target": serverModule, "budget": 20000,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.IsError {
		t.Fatalf("graph_query context errored: %s", firstText(t, resp))
	}
	res = ops.GraphQueryResult{}
	if err := json.Unmarshal([]byte(firstText(t, resp)), &res); err != nil {
		t.Fatalf("graph_query context output must be JSON: %v (%s)", err, firstText(t, resp))
	}
	if res.Context == nil || res.Context.Budget != 20000 {
		t.Fatalf("graph_query context budget did not reach the op: %+v", res.Context)
	}
}

// cyclicCLIScope writes a tiny scope carrying one imports cycle so the
// analytics ops (and --fail) can be driven from the CLI.
func cyclicCLIScope(t *testing.T, repo string) string {
	t.Helper()
	dir := t.TempDir()
	prov := model.Provenance{
		Attempt: "att-fixture", Node: "snapshot", InputSHA: "fixture",
		At: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
	}
	st, err := store.Open(context.Background(), dir, codegraph.ScopeFor(repo, "abc1234def0"))
	if err != nil {
		t.Fatalf("open scope: %v", err)
	}
	for _, id := range []string{"cyc-a", "cyc-b"} {
		if err := st.UpsertEntity(context.Background(), model.EntityWrite{
			ID: id, Kind: "module", Name: id,
			Attributes: map[string]string{"ingested_repo": repo, "file": id + ".go"},
			Provenance: prov,
		}); err != nil {
			t.Fatalf("upsert entity %s: %v", id, err)
		}
	}
	for _, r := range []model.RelationWrite{
		{FromID: "cyc-a", ToID: "cyc-b", Kind: "imports"},
		{FromID: "cyc-b", ToID: "cyc-a", Kind: "imports"},
	} {
		r.Provenance = prov
		if err := st.UpsertRelation(context.Background(), r); err != nil {
			t.Fatalf("upsert relation: %v", err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestGraphAnalyticsCLIAndMCP: dead-code / cycles / affected and their
// flags (--files, --tests-only, --fail) reach the ops from the CLI and
// the MCP schema carries files/testsOnly.
func TestGraphAnalyticsCLIAndMCP(t *testing.T) {
	dir := graphCLIFixture(t)
	factory := func(cfg ops.Config) (*ops.Core, error) {
		return ops.NewWithClientAndKnowledge(nil, "fleet", nil, cfg.KnowledgeDir), nil
	}
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(context.Background(), args, &out, &errb, factory)
		return code, out.String(), errb.String()
	}

	// dead-code: the fixture's unreferenced symbol + service.
	code, stdout, stderr := run("graph", "query", "acme/widget", "abc1234def0", "dead-code",
		"--knowledge-root", dir, "-o", "json")
	if code != 0 {
		t.Fatalf("dead-code: code=%d stderr=%q", code, stderr)
	}
	var res ops.GraphQueryResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("json: %v (%q)", err, stdout)
	}
	gotIDs := map[string]bool{}
	for _, e := range res.Entities {
		gotIDs[e.ID] = true
		if e.Reason != "no-incoming-relations" {
			t.Fatalf("dead-code entity %s reason=%q", e.ID, e.Reason)
		}
	}
	if !gotIDs["b1e0c0de000000000000000000000001"] || !gotIDs["93a081dc80c2b3cc331d876d1fa3a485"] {
		t.Fatalf("dead-code ids = %v, want the unreferenced symbol + service", gotIDs)
	}
	if gotIDs["2a2a91789efbf3a7e13fc413aa8ba909"] {
		t.Fatal("dead-code included an unreferenced route (entry kind must be excluded)")
	}

	// affected --files reaches the op; depth 1 stops at direct peers.
	code, stdout, stderr = run("graph", "query", "acme/widget", "abc1234def0", "affected",
		"--files", "server/src/index.js", "--knowledge-root", dir, "-o", "json")
	if code != 0 {
		t.Fatalf("affected: code=%d stderr=%q", code, stderr)
	}
	res = ops.GraphQueryResult{}
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("json: %v (%q)", err, stdout)
	}
	if len(res.Entities) != 3 {
		t.Fatalf("affected depth 1 entities = %+v, want seed + two direct reverse peers", res.Entities)
	}
	// affected without --files refuses.
	code, _, stderr = run("graph", "query", "acme/widget", "abc1234def0", "affected", "--knowledge-root", dir)
	if code == 0 || !strings.Contains(stderr, "affected needs files") {
		t.Fatalf("affected without files: code=%d stderr=%q", code, stderr)
	}
	// --tests-only keeps none of these non-test entities (empty, code 0).
	code, stdout, stderr = run("graph", "query", "acme/widget", "abc1234def0", "affected",
		"--files", "server/src/index.js", "--tests-only", "--knowledge-root", dir, "-o", "json")
	if code != 0 {
		t.Fatalf("affected tests-only: code=%d stderr=%q", code, stderr)
	}
	res = ops.GraphQueryResult{}
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("json: %v (%q)", err, stdout)
	}
	if len(res.Entities) != 0 {
		t.Fatalf("affected --tests-only kept %+v, want none (no test entities in this fixture)", res.Entities)
	}

	// cycles + --fail: exit 1 names the cycles on stderr, output still printed.
	cycDir := cyclicCLIScope(t, "acme/cyc")
	code, stdout, stderr = run("graph", "query", "acme/cyc", "abc1234def0", "cycles",
		"--knowledge-root", cycDir, "--fail")
	if code != 1 {
		t.Fatalf("cycles --fail: code=%d, want 1; stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "cycle:") || !strings.Contains(stderr, "cycles: 1 found") {
		t.Fatalf("cycles --fail output stdout=%q stderr=%q", stdout, stderr)
	}
	code, _, _ = run("graph", "query", "acme/cyc", "abc1234def0", "cycles", "--knowledge-root", cycDir)
	if code != 0 {
		t.Fatalf("cycles without --fail: code=%d, want 0", code)
	}

	// MCP: schema carries files/testsOnly, ops answer through graph_query.
	core := ops.NewWithClientAndKnowledge(nil, "fleet", nil, dir)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server := serverFor(core, versionValue)
	go func() { _ = server.Run(ctx, serverTransport) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	sess, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	resp, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "graph_query", Arguments: map[string]any{
		"repo": "acme/widget", "sha": "abc1234def0", "op": "affected",
		"files": []string{"server/src/index.js"}, "testsOnly": true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.IsError {
		t.Fatalf("graph_query affected errored: %s", firstText(t, resp))
	}
	res = ops.GraphQueryResult{}
	if err := json.Unmarshal([]byte(firstText(t, resp)), &res); err != nil {
		t.Fatalf("graph_query affected must return JSON: %v (%s)", err, firstText(t, resp))
	}
	if len(res.Entities) != 0 {
		t.Fatalf("affected testsOnly via MCP = %+v, want none", res.Entities)
	}
	resp, err = sess.CallTool(ctx, &mcp.CallToolParams{Name: "graph_query", Arguments: map[string]any{
		"repo": "acme/cyc", "sha": "abc1234def0", "op": "cycles",
	}})
	// acme/cyc lives in a different store root here — it must refuse with the
	// unknown-revision refusal (the schema accepted the op), not fail the transport.
	if err != nil {
		t.Fatal(err)
	}
	if !resp.IsError {
		t.Fatalf("cycles for an un-ingested repo should refuse, got %s", firstText(t, resp))
	}
	resp, err = sess.CallTool(ctx, &mcp.CallToolParams{Name: "graph_query", Arguments: map[string]any{
		"repo": "acme/widget", "sha": "abc1234def0", "op": "dead-code",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.IsError {
		t.Fatalf("graph_query dead-code errored: %s", firstText(t, resp))
	}
	res = ops.GraphQueryResult{}
	if err := json.Unmarshal([]byte(firstText(t, resp)), &res); err != nil {
		t.Fatalf("graph_query dead-code must return JSON: %v (%s)", err, firstText(t, resp))
	}
	if len(res.Entities) != 2 {
		t.Fatalf("dead-code via MCP = %d entities, want 2", len(res.Entities))
	}
}

// twoRevCLIScope writes one repo at two ingested revisions (A -> B adds
// one symbol) so `graph diff` and `graph gc` can be driven from the CLI.
func twoRevCLIScope(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	prov := model.Provenance{
		Attempt: "att-fixture", Node: "snapshot", InputSHA: "fixture",
		At: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
	}
	const repo = "acme/two"
	write := func(sha string, ids ...string) {
		st, err := store.Open(context.Background(), dir, codegraph.ScopeFor(repo, sha))
		if err != nil {
			t.Fatalf("open scope %s: %v", sha, err)
		}
		for _, id := range ids {
			if err := st.UpsertEntity(context.Background(), model.EntityWrite{
				ID: id, Kind: "symbol", Name: id,
				Attributes: map[string]string{"ingested_repo": repo, "file": id + ".go"},
				Provenance: prov,
			}); err != nil {
				t.Fatalf("upsert entity %s: %v", id, err)
			}
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
	write("aaaa11111111", "keep-sym", "old-sym")
	write("bbbb22222222", "keep-sym", "new-sym")
	return dir
}

// TestGraphDiffAndGCCLIAndMCP: graph diff / graph gc reach the ops from
// the CLI and both MCP tools are registered and answer.
func TestGraphDiffAndGCCLIAndMCP(t *testing.T) {
	t.Setenv("HARMOSTES_KNOWLEDGE_RETENTION_KEEP", "")
	factory := func(cfg ops.Config) (*ops.Core, error) {
		return ops.NewWithClientAndKnowledge(nil, "fleet", nil, cfg.KnowledgeDir), nil
	}
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(context.Background(), args, &out, &errb, factory)
		return code, out.String(), errb.String()
	}
	dir := twoRevCLIScope(t)

	// graph diff <repo> <shaA> <shaB>: added/removed sets in table form.
	code, stdout, stderr := run("graph", "diff", "acme/two", "aaaa11111111", "bbbb22222222",
		"--knowledge-root", dir)
	if code != 0 {
		t.Fatalf("graph diff: code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "diff aaaa11111111 -> bbbb22222222") ||
		!strings.Contains(stdout, "+ symbol new-sym") || !strings.Contains(stdout, "- symbol old-sym") {
		t.Fatalf("graph diff table = %q", stdout)
	}
	// JSON carries the diff payload.
	code, stdout, stderr = run("graph", "diff", "acme/two", "aaaa11111111", "bbbb22222222",
		"--knowledge-root", dir, "-o", "json")
	if code != 0 {
		t.Fatalf("graph diff json: code=%d stderr=%q", code, stderr)
	}
	var res ops.GraphQueryResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("json: %v (%q)", err, stdout)
	}
	if res.Diff == nil || len(res.Diff.AddedEntities) != 1 || res.Diff.AddedEntities[0].ID != "new-sym" {
		t.Fatalf("graph diff payload = %+v", res.Diff)
	}
	// Missing positionals → usage error.
	code, _, stderr = run("graph", "diff", "acme/two", "aaaa11111111")
	if code != 2 || !strings.Contains(stderr, "graph diff needs <repo> <shaA> <shaB>") {
		t.Fatalf("graph diff usage: code=%d stderr=%q", code, stderr)
	}

	// graph gc: --keep is required (no flag, no env → refuse).
	code, _, stderr = run("graph", "gc", "--knowledge-root", dir)
	if code == 0 || !strings.Contains(stderr, "keep is required") {
		t.Fatalf("graph gc without keep: code=%d stderr=%q", code, stderr)
	}
	// Dry run plans the removal and deletes nothing.
	code, stdout, stderr = run("graph", "gc", "--keep", "1", "--dry-run", "--knowledge-root", dir)
	if code != 0 {
		t.Fatalf("graph gc dry-run: code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "gc would remove scope=codegraph-acme-two-aaaa11111111") ||
		!strings.Contains(stdout, "gc plan:") {
		t.Fatalf("graph gc dry-run output = %q", stdout)
	}
	// MCP: graph_diff + graph_gc are registered and answer.
	core := ops.NewWithClientAndKnowledge(nil, "fleet", nil, dir)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server := serverFor(core, versionValue)
	go func() { _ = server.Run(ctx, serverTransport) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	sess, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	resp, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "graph_diff", Arguments: map[string]any{
		"repo": "acme/two", "sha": "aaaa11111111", "to": "bbbb22222222",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.IsError {
		t.Fatalf("graph_diff errored: %s", firstText(t, resp))
	}
	res = ops.GraphQueryResult{}
	if err := json.Unmarshal([]byte(firstText(t, resp)), &res); err != nil {
		t.Fatalf("graph_diff output must be JSON: %v (%s)", err, firstText(t, resp))
	}
	if res.Diff == nil || res.Diff.To != "bbbb22222222" {
		t.Fatalf("graph_diff via MCP = %+v", res.Diff)
	}
	// graph_gc dry-run over the remaining single scope keeps it.
	resp, err = sess.CallTool(ctx, &mcp.CallToolParams{Name: "graph_gc", Arguments: map[string]any{
		"keep": 2, "dryRun": true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.IsError {
		t.Fatalf("graph_gc errored: %s", firstText(t, resp))
	}
	var gc ops.GraphGCResult
	if err := json.Unmarshal([]byte(firstText(t, resp)), &gc); err != nil {
		t.Fatalf("graph_gc output must be JSON: %v (%s)", err, firstText(t, resp))
	}
	if !gc.DryRun || gc.Keep != 2 || len(gc.Scopes) != 2 {
		t.Fatalf("graph_gc via MCP = %+v", gc)
	}

	// Real run (keep via the env var, the k8s-config path) removes the old scope.
	t.Setenv("HARMOSTES_KNOWLEDGE_RETENTION_KEEP", "1")
	code, stdout, stderr = run("graph", "gc", "--knowledge-root", dir)
	if code != 0 {
		t.Fatalf("graph gc: code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "gc removed scope=codegraph-acme-two-aaaa11111111") {
		t.Fatalf("graph gc output = %q", stdout)
	}
}

// TestGraphStatusCLIAndMCP: `graph status <repo>` answers from the store
// (the cluster half degrades to a note when no client is wired) and the
// graph_status MCP tool is registered and serves the same result.
func TestGraphStatusCLIAndMCP(t *testing.T) {
	dir := graphCLIFixture(t)
	factory := func(cfg ops.Config) (*ops.Core, error) {
		return ops.NewWithClientAndKnowledge(nil, "fleet", nil, cfg.KnowledgeDir), nil
	}
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(context.Background(), args, &out, &errb, factory)
		return code, out.String(), errb.String()
	}

	code, stdout, stderr := run("graph", "status", "acme/widget", "--knowledge-root", dir, "-o", "json")
	if code != 0 {
		t.Fatalf("graph status: code=%d stderr=%q", code, stderr)
	}
	var res ops.GraphStatusResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("json: %v (%q)", err, stdout)
	}
	if res.Repo != "acme/widget" || len(res.Revisions) != 1 {
		t.Fatalf("graph status = %+v", res)
	}
	if res.Revisions[0].Revision != "abc1234def0" || res.Revisions[0].Entities == 0 {
		t.Fatalf("revision row = %+v", res.Revisions[0])
	}
	if !strings.Contains(res.Note, "workflow state unavailable") {
		t.Fatalf("note = %q, want the degraded-cluster note", res.Note)
	}

	code, stdout, stderr = run("graph", "status", "acme/widget", "--knowledge-root", dir)
	if code != 0 {
		t.Fatalf("graph status table: code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "repo acme/widget") || !strings.Contains(stdout, "stamped=acme/widget") {
		t.Fatalf("graph status table = %q", stdout)
	}

	code, _, stderr = run("graph", "status", "--knowledge-root", dir)
	if code != 2 || !strings.Contains(stderr, "graph status needs <repo>") {
		t.Fatalf("graph status usage: code=%d stderr=%q", code, stderr)
	}

	// MCP: graph_status registered and answers.
	core := ops.NewWithClientAndKnowledge(nil, "fleet", nil, dir)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server := serverFor(core, versionValue)
	go func() { _ = server.Run(ctx, serverTransport) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	sess, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	resp, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "graph_status", Arguments: map[string]any{
		"repo": "acme/widget",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.IsError {
		t.Fatalf("graph_status errored: %s", firstText(t, resp))
	}
	res = ops.GraphStatusResult{}
	if err := json.Unmarshal([]byte(firstText(t, resp)), &res); err != nil {
		t.Fatalf("graph_status output must be JSON: %v (%s)", err, firstText(t, resp))
	}
	if len(res.Revisions) != 1 || res.Revisions[0].Revision != "abc1234def0" {
		t.Fatalf("graph_status via MCP = %+v", res)
	}
}
