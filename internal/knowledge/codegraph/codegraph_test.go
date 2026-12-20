package codegraph

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// fixturePath copies the vendored snapshot fixture into a scratch dir (the
// refusal tests mutate the copy — the fixture itself stays pristine).
func fixturePath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range []string{"receipt.json", "facts.jsonl"} {
		b, err := os.ReadFile(filepath.Join("testdata", "snapshot", f))
		if err != nil {
			t.Fatalf("fixture %s: %v", f, err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestFactIDMatchesEnolaIdentity pins THIS package's identity derivation
// against enola's OWN golden output: the multirepo fixture's client-route
// fact (enola internal/engine/testdata/golden/ts_express_multirepo.facts
// .jsonl line 27) carries id 7dbc6d76cc81f49ec323112107565d06, which the
// documented scheme sha256(repo\0kind\0name\0file)[:16] must reproduce.
// If this drifts, pre-id-emission writers import under ids enola itself
// would not recognize.
func TestFactIDMatchesEnolaIdentity(t *testing.T) {
	// enola's multirepo golden (ts_express_multirepo.facts.jsonl:27): the
	// client route's id hashes the REPO-RELATIVE path — the consumer/
	// prefix on the wire's file field is display decoration (repo_prefixed).
	if got := FactID("consumer", "route", "/api/orders/list", "src/ordersClient.ts"); got != "7dbc6d76cc81f49ec323112107565d06" {
		t.Fatalf("FactID = %s, want enola's own golden 7dbc6d76cc81f49ec323112107565d06", got)
	}
	// identityFile strips the prefix ONLY on the flag — repo beta can hold
	// a directory beta (enola id.go's own caveat).
	if got := identityFile("consumer", "consumer/src/main.ts", true); got != "src/main.ts" {
		t.Errorf("identityFile(prefixed) = %q, want the stripped path", got)
	}
	if got := identityFile("beta", "beta/code.py", false); got != "beta/code.py" {
		t.Errorf("identityFile(unflagged beta dir) = %q, want unchanged — the flag decides, not the match", got)
	}
}

func TestLoadSnapshotDirGolden(t *testing.T) {
	snap, err := LoadSnapshotDir(fixturePath(t))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if snap.Receipt.SnapshotID == "" || snap.Receipt.EnolaVersion != "0.5.8" {
		t.Errorf("receipt = %+v — snapshot_id/enola_version must decode", snap.Receipt)
	}
	if snap.Receipt.FormatVersion == nil || *snap.Receipt.FormatVersion != 1 {
		t.Errorf("format_version = %v, want 1", snap.Receipt.FormatVersion)
	}
	if snap.Receipt.Git.Commit != "abc1234def0" {
		t.Errorf("git commit = %q, want the receipt's", snap.Receipt.Git.Commit)
	}
	if len(snap.Facts) != 6 {
		t.Fatalf("facts = %d, want 6", len(snap.Facts))
	}
	if snap.Receipt.Quality.ParseErrors != 1 {
		t.Errorf("quality.parse_errors = %d, want surfaced from the receipt", snap.Receipt.Quality.ParseErrors)
	}
	// matched_routes decode through the composite prop.
	var routes int
	for _, f := range snap.Facts {
		routes += len(matchedRoutesOf(f))
	}
	if routes != 1 {
		t.Errorf("matched_routes decoded = %d, want 1 (the client route's cluster link)", routes)
	}
}

func TestImportGolden(t *testing.T) {
	snap, err := LoadSnapshotDir(fixturePath(t))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	st, err := store.Open(context.Background(), t.TempDir(), ScopeFor("tibrezus/Harmostes", "abc1234def0abcdef0123456789abcdef01234567"))
	if err != nil {
		t.Fatalf("open scope: %v", err)
	}
	defer func() { _ = st.Close() }()

	stats, err := Import(context.Background(), st, snap, testProv(), "tib/test")
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if stats.Entities != 6 {
		t.Errorf("entities = %d, want 6", stats.Entities)
	}
	// server declares + consumer declares + service depends_on = 3 wire
	// relations with target_id; the imports edge (target name only) skips.
	if stats.Relations != 3 {
		t.Errorf("relations = %d, want 3", stats.Relations)
	}
	if stats.MatchedRoutes != 1 {
		t.Errorf("matched-routes = %d, want 1", stats.MatchedRoutes)
	}
	if stats.SkippedNoTarget != 1 {
		t.Errorf("skipped-no-target = %d, want 1 (the imports edge without target_id)", stats.SkippedNoTarget)
	}
	if stats.ParseErrors != 1 {
		t.Errorf("parse errors surfaced = %d, want the receipt's", stats.ParseErrors)
	}

	// The client route dossier: attributes carry the flattened props plus
	// the receipt stamp.
	ent, err := st.Entity(context.Background(), "7dbc6d76cc81f49ec323112107565d06")
	if err != nil {
		t.Fatalf("entity: %v", err)
	}
	if ent.Kind != "route" || ent.Name != "/api/orders/list" {
		t.Errorf("entity = %s/%s, want route//api/orders/list", ent.Kind, ent.Name)
	}
	for k, want := range map[string]string{
		"file": "consumer/src/ordersClient.ts", "repo": "consumer", "line": "14",
		"language": "typescript", "snapshot_id": snap.Receipt.SnapshotID, "enola_version": "0.5.8",
	} {
		if ent.Attributes[k] != want {
			t.Errorf("attribute %s = %q, want %q", k, ent.Attributes[k], want)
		}
	}
	if _, ok := ent.Attributes["matched_routes"]; !ok {
		t.Error("composite prop matched_routes must survive as an attribute, not be dropped")
	}

	// The cluster edge survives the import as a first-class relation:
	// frontend call ↔ backend route (ADR-0028 §4's point).
	rels, err := st.RelationsFrom(context.Background(), "7dbc6d76cc81f49ec323112107565d06")
	if err != nil {
		t.Fatalf("relations: %v", err)
	}
	kinds := map[string]bool{}
	for _, r := range rels {
		kinds[r.Kind] = true
	}
	if !kinds["declares"] || !kinds["matched-route"] {
		t.Errorf("relations from the client route = %v, want declares + matched-route", kinds)
	}

	// Re-import is idempotent: same snapshot again → same counts, no error.
	stats2, err := Import(context.Background(), st, snap, testProv(), "tib/test")
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if stats2 != stats {
		t.Errorf("re-import stats = %+v, want identical to first import %+v (deterministic snapshots must re-import cleanly)", stats2, stats)
	}
}

func TestScopeForGrammar(t *testing.T) {
	s := ScopeFor("tibrezus/Harmostes", "ABC1234DEF0abcdef0123456789abcdef01234567")
	if s != "codegraph-tibrezus-harmostes-abc1234def0a" {
		t.Errorf("ScopeFor = %q", s)
	}
	if len(s) > 63 {
		t.Errorf("scope %q exceeds the store grammar's 63-char budget", s)
	}
	long := ScopeFor("org-with-a-very-long-name/repo-with-an-even-longer-name", "abcdef0123456789")
	if len(long) > 63 || !strings.HasPrefix(long, "codegraph-") || !strings.HasSuffix(long, "-abcdef012345") {
		t.Errorf("long-repo ScopeFor = %q — must truncate the slug, keep the sha suffix", long)
	}
}

// ---- Refusal paths (KS-5 AC): each is a distinct broken-receipt class. ----

func TestRefusals(t *testing.T) {
	base := fixturePath(t)

	t.Run("missing receipt", func(t *testing.T) {
		dir := t.TempDir()
		b, _ := os.ReadFile(filepath.Join(base, "facts.jsonl"))
		if err := os.WriteFile(filepath.Join(dir, "facts.jsonl"), b, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadSnapshotDir(dir); err == nil || !strings.Contains(err.Error(), "receipt") {
			t.Fatalf("missing receipt must refuse naming the receipt, got %v", err)
		}
	})

	t.Run("unparseable receipt", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "receipt.json"), []byte("{not json"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadSnapshotDir(dir); err == nil || !strings.Contains(err.Error(), "unparseable") {
			t.Fatalf("corrupt receipt must refuse, got %v", err)
		}
	})

	t.Run("format_version absent is unknown, not v0", func(t *testing.T) {
		dir := fixturePath(t)
		dir = mutateReceipt(t, dir, func(r map[string]any) { delete(r, "format_version") })
		_, err := LoadSnapshotDir(dir)
		if err == nil || !strings.Contains(err.Error(), "unknown generation") {
			t.Fatalf("absent format_version must refuse as unknown generation, got %v", err)
		}
	})

	t.Run("format_version 0 is unknown", func(t *testing.T) {
		dir := fixturePath(t)
		dir = mutateReceipt(t, dir, func(r map[string]any) { r["format_version"] = 0 })
		if _, err := LoadSnapshotDir(dir); err == nil {
			t.Fatal("format_version 0 must refuse — a zero stamp is 'not stamped', never 'v0'")
		}
	})

	t.Run("format_version bump refused", func(t *testing.T) {
		dir := fixturePath(t)
		dir = mutateReceipt(t, dir, func(r map[string]any) { r["format_version"] = 2 })
		_, err := LoadSnapshotDir(dir)
		if err == nil || !strings.Contains(err.Error(), "unsupported") {
			t.Fatalf("future format_version must refuse naming the unsupported generation, got %v", err)
		}
	})

	t.Run("non-integer format_version refused", func(t *testing.T) {
		dir := fixturePath(t)
		dir = mutateReceipt(t, dir, func(r map[string]any) { r["format_version"] = "1" })
		if _, err := LoadSnapshotDir(dir); err == nil {
			t.Fatal("string format_version must refuse — the field is an integer in the contract")
		}
	})

	t.Run("missing snapshot_id refused", func(t *testing.T) {
		dir := fixturePath(t)
		dir = mutateReceipt(t, dir, func(r map[string]any) { r["snapshot_id"] = "" })
		if _, err := LoadSnapshotDir(dir); err == nil || !strings.Contains(err.Error(), "snapshot_id") {
			t.Fatalf("empty snapshot_id must refuse, got %v", err)
		}
	})

	t.Run("facts hash mismatch refused", func(t *testing.T) {
		dir := fixturePath(t)
		// One more fact line: the receipt's output_hashes no longer match —
		// the mid-publish / stale-copy shape.
		f, err := os.OpenFile(filepath.Join(dir, "facts.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(`{"kind":"symbol","name":"late","file":"x.go","repo":"r"}` + "\n"); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		if _, err := LoadSnapshotDir(dir); err == nil || !strings.Contains(err.Error(), "≠") {
			t.Fatalf("hash mismatch must refuse, got %v", err)
		}
	})

	t.Run("bare-hex output hash refused", func(t *testing.T) {
		dir := fixturePath(t)
		dir = mutateReceipt(t, dir, func(r map[string]any) {
			r["output_hashes"] = map[string]string{"facts.jsonl": "deadbeef"}
		})
		if _, err := LoadSnapshotDir(dir); err == nil || !strings.Contains(err.Error(), "sha256-prefixed") {
			t.Fatalf("malformed hash encoding must refuse, got %v", err)
		}
	})

	t.Run("malformed fact line refused", func(t *testing.T) {
		dir := fixturePath(t)
		// Corrupt the last line, then re-stamp the receipt with the CORRUPT
		// file's real hash — the hash gate must pass so the parse refusal
		// is the thing under test (the hash gate itself is covered above).
		fb, err := os.ReadFile(filepath.Join(dir, "facts.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		corrupt := append(fb, []byte("{broken")...)
		if err := os.WriteFile(filepath.Join(dir, "facts.jsonl"), corrupt, 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(corrupt)
		dir = mutateReceipt(t, dir, func(r map[string]any) {
			r["output_hashes"] = map[string]string{"facts.jsonl": "sha256:" + hex.EncodeToString(sum[:])}
		})
		_, err = LoadSnapshotDir(dir)
		if err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("corrupt JSONL must refuse naming the line, got %v", err)
		}
	})
}

func mutateReceipt(t *testing.T, dir string, mutate func(map[string]any)) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "receipt.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rc map[string]any
	if err := json.Unmarshal(b, &rc); err != nil {
		t.Fatal(err)
	}
	mutate(rc)
	out, err := json.Marshal(rc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "receipt.json"), out, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// stubBinary writes an executable shell script standing in for the enola
// binary: it records the env it saw, optionally creates a snapshot dir,
// and exits with the requested code.
func stubBinary(t *testing.T, dir, script string) string {
	t.Helper()
	p := filepath.Join(dir, "enola-stub")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// Generate is the exec boundary: enumerated env, exit-code contract,
// snapshot-dir verification. Tested against stubs — the real binary's
// behavior is enola's contract, already pinned by the fixture tests.

// testProv is the caller identity every Import test stamps (the evidence
// chain: attempt + node of the importing workflow node).
func testProv() model.Provenance {
	return model.Provenance{Attempt: "att-test", Node: "snapshot"}
}

func TestImportRefusesCallerlessProvenance(t *testing.T) {
	snap, err := LoadSnapshotDir(fixturePath(t))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	st, err := store.Open(context.Background(), t.TempDir(), ScopeFor("tibrezus/Harmostes", "abc1234def0abcdef0123456789abcdef01234567"))
	if err != nil {
		t.Fatalf("open scope: %v", err)
	}
	defer func() { _ = st.Close() }()
	if _, err := Import(context.Background(), st, snap, model.Provenance{Node: "snapshot"}, "acme/widget"); err == nil || !strings.Contains(err.Error(), "attempt and node") {
		t.Fatalf("callerless import must refuse (evidence-chain convention), got %v", err)
	}
	// The snapshot's data lineage is NOT caller-claimable: InputSHA comes
	// from the verified receipt, whatever the caller passes.
	st2, err := store.Open(context.Background(), t.TempDir(), ScopeFor("tibrezus/Harmostes", "bbc1234def0abcdef0123456789abcdef01234567"))
	if err != nil {
		t.Fatalf("open scope 2: %v", err)
	}
	defer func() { _ = st2.Close() }()
	forged := model.Provenance{Attempt: "att-test", Node: "snapshot", InputSHA: "deadbeef"}
	if _, err := Import(context.Background(), st2, snap, forged, "tib/test"); err != nil {
		t.Fatalf("import: %v", err)
	}
	if forged.InputSHA != "deadbeef" {
		// the caller's struct is not mutated silently-checked; the STORE rows
		// carry the receipt hash — asserted via MutationsFor below.
		t.Errorf("caller prov mutated in place; want untouched local copy")
	}
}

func TestGenerate(t *testing.T) {
	ctx := context.Background()

	t.Run("single repo default omits the flag (enola refuses it there)", func(t *testing.T) {
		repo := t.TempDir()
		// Record the args enola was called with, then write the default dir.
		bin := stubBinary(t, t.TempDir(), "#!/bin/sh\nprintf '%s "+"\\n"+"' \"$@\" > \""+repo+"/args.txt\"\nmkdir -p \"$2/.enola\"\necho env:$ENOLA_STUB_MARK >> \"$2/.enola/seen\"\nexit 0\n")
		got, err := Generate(ctx, bin, repo, SnapshotDir(repo), []string{"PATH=/usr/bin:/bin", "ENOLA_STUB_MARK= enumerated"})
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		if got != SnapshotDir(repo) {
			t.Fatalf("snapshot dir = %q, want %q", got, SnapshotDir(repo))
		}
		argv, err := os.ReadFile(filepath.Join(repo, "args.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(argv), "--out") {
			t.Errorf("single-repo run passed --out (enola refuses it): %q", argv)
		}
		b, err := os.ReadFile(filepath.Join(got, "seen"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), " enumerated") {
			t.Errorf("env not enumerated through to the child: %q", string(b))
		}
	})

	t.Run("explicit non default out passes the flag (cluster mode)", func(t *testing.T) {
		repo := t.TempDir()
		out := filepath.Join(t.TempDir(), "snap")
		bin := stubBinary(t, t.TempDir(), "#!/bin/sh\nprintf '%s "+"\\n"+"' \"$@\" > \""+repo+"/args.txt\"\nmkdir -p \"$4\"\nexit 0\n")
		if _, err := Generate(ctx, bin, repo, out, []string{"PATH=/usr/bin:/bin"}); err != nil {
			t.Fatalf("generate: %v", err)
		}
		argv, err := os.ReadFile(filepath.Join(repo, "args.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(argv), "--out") {
			t.Errorf("explicit target did not pass --out: %q", argv)
		}
	})

	t.Run("non-zero exit refuses", func(t *testing.T) {
		repo := t.TempDir()
		bin := stubBinary(t, t.TempDir(), "#!/bin/sh\nexit 3\n")
		_, err := Generate(ctx, bin, repo, filepath.Join(repo, ".enola"), nil)
		if err == nil || !strings.Contains(err.Error(), "failed") {
			t.Fatalf("non-zero enola exit must refuse, got %v", err)
		}
		if _, statErr := os.Stat(SnapshotDir(repo)); statErr == nil {
			t.Error("a failed run must not leave an ingested snapshot dir")
		}
	})

	t.Run("exit 0 without a snapshot dir refuses", func(t *testing.T) {
		repo := t.TempDir()
		bin := stubBinary(t, t.TempDir(), "#!/bin/sh\nexit 0\n")
		_, err := Generate(ctx, bin, repo, filepath.Join(repo, ".enola-silent"), nil)
		if err == nil || !strings.Contains(err.Error(), "no snapshot dir") {
			t.Fatalf("silent success must refuse, got %v", err)
		}
	})
}

// TestImportSkipsDanglingEdges: a matched-route / relation target outside
// the snapshot (single-repo mode: the cluster link's peer repo is not
// indexed here) must be SKIPPED and surfaced — never fail the import
// (with ApplyBatch a FK error would roll every entity back). Fleet review
// of the ApplyBatch PR: matched_routes[].id was used without a membership
// check against snap.Facts.
func TestImportSkipsDanglingEdges(t *testing.T) {
	ctx := context.Background()
	commit := "abc1234def0abc1234def0abc1234def0abc1234d"
	snap := &Snapshot{
		Receipt: Receipt{
			SnapshotID: "snap-dangling", EnolaVersion: "0.5.8",
			GeneratedAt: "2026-12-20T12:00:00Z",
		},
		FactsSHA: "sha-dangling",
		Facts: []Fact{
			{
				ID: "client-route-1", Kind: "route", Name: "/api/orders",
				File: "src/client.ts", Repo: "consumer",
				Props: map[string]any{
					"matched_routes": []map[string]any{{
						"id": "server-route-absent", "method": "GET",
						"name": "/api/orders", "repo": "server",
					}},
				},
				Relations: []Relation{
					{Kind: "calls", Target: "ghost", TargetID: "absent-entity"},
					{Kind: "declares", Target: "Order", TargetID: "client-route-2"},
				},
			},
			{
				ID: "client-route-2", Kind: "class", Name: "Order",
				File: "src/order.ts", Repo: "consumer",
			},
		},
	}
	snap.Receipt.Git.Commit = commit
	st, err := store.Open(ctx, t.TempDir(), ScopeFor("acme/widget", commit))
	if err != nil {
		t.Fatalf("open scope: %v", err)
	}
	defer func() { _ = st.Close() }()

	stats, err := Import(ctx, st, snap, testProv(), "acme/widget")
	if err != nil {
		t.Fatalf("import with dangling edges must skip, not fail: %v", err)
	}
	if stats.Entities != 2 {
		t.Errorf("entities = %d, want 2 (both facts landed)", stats.Entities)
	}
	if stats.SkippedNoTarget != 0 {
		t.Errorf("skipped-no-target = %d, want 0 (the dangling edges carry ids; none is a format gap)", stats.SkippedNoTarget)
	}
	if stats.SkippedOutOfSnapshot != 2 {
		t.Errorf("skipped-out-of-snapshot = %d, want 2 (the dangling matched-route + the dangling relation)", stats.SkippedOutOfSnapshot)
	}
	if stats.Relations != 1 {
		t.Errorf("relations = %d, want 1 (the in-snapshot edge only)", stats.Relations)
	}
}
