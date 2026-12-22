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
