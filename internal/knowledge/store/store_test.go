package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
)

// KS-1 acceptance criteria, exercised against the real engine (house
// rule: don't mock what you own): a scope round-trips; conflicts are
// adjudicated with recorded why; decisions survive re-ingestion;
// provenance lands on every mutation.

var (
	ingestAt = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	testProv = model.Provenance{
		Attempt:  "wiki-maintenance/abc123",
		Node:     "wiki-import",
		InputSHA: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		At:       ingestAt,
	}
)

func openTestScope(t *testing.T) *ScopeStore {
	t.Helper()
	s, err := Open(context.Background(), t.TempDir(), "wiki-harmostes")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	// Deterministic clock: no reliance on wall time inside assertions.
	s.now = func() time.Time { return ingestAt }
	return s
}

func mustUpsertEntity(t *testing.T, s *ScopeStore, id, kind, name, description string, prov model.Provenance) {
	t.Helper()
	err := s.UpsertEntity(context.Background(), model.EntityWrite{
		ID: id, Kind: kind, Name: name, Description: description,
		Attributes: map[string]string{"source": "wiki"}, Provenance: prov,
	})
	if err != nil {
		t.Fatalf("upsert entity %s: %v", id, err)
	}
}

func mustAddFact(t *testing.T, s *ScopeStore, w model.FactWrite) AddFactResult {
	t.Helper()
	res, err := s.AddFact(context.Background(), w)
	if err != nil {
		t.Fatalf("add fact %s/%s=%s: %v", w.SubjectID, w.Predicate, w.Object, err)
	}
	return res
}

func pageProv(ref string, at time.Time) model.Provenance {
	p := testProv
	p.InputSHA = "sha-" + ref
	p.At = at
	return p
}

// TestJournalModeIsDelete pins the journal mode against regressions:
// WAL is a known hazard on network filesystems (it needs a shared mmap
// of the -shm file, which juicefs does not provide), and the sealed
// store has no reader/writer concurrency requirement to trade for it.
func TestJournalModeIsDelete(t *testing.T) {
	s := openTestScope(t)
	var mode string
	if err := s.db.QueryRowContext(context.Background(), `PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatalf("read journal_mode: %v", err)
	}
	if mode != "delete" {
		t.Fatalf("journal_mode = %q, want delete (network-FS-safe; juicefs provides no WAL shared-memory mmap)", mode)
	}
}

// TestConcurrentWritersOnOneScopeSerialize is the load-bearing
// multi-writer test: scopes are cross-workflow (the knowledge mount has
// no SubPath), so two separate opens over the SAME file mirror two
// Attempt Jobs. BEGIN IMMEDIATE + busy_timeout + the bounded busy
// retry must serialize them — zero errors, both fact sets present.
func TestConcurrentWritersOnOneScopeSerialize(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s0, err := Open(ctx, dir, "wiki-harmostes")
	if err != nil {
		t.Fatalf("open writer 0: %v", err)
	}
	t.Cleanup(func() { _ = s0.Close() })
	// AddFact requires the subject to exist (import order is entities
	// first) — one shared subject, then the writers race on facts only.
	mustUpsertEntity(t, s0, "wiki/Home", "page", "Home", "The wiki root page.", testProv)
	s1, err := Open(ctx, dir, "wiki-harmostes")
	if err != nil {
		t.Fatalf("open writer 1: %v", err)
	}
	t.Cleanup(func() { _ = s1.Close() })

	const perWriter = 25
	stores := []*ScopeStore{s0, s1}
	errs := make(chan error, len(stores)*perWriter)
	var wg sync.WaitGroup
	for w, s := range stores {
		wg.Add(1)
		go func(w int, s *ScopeStore) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				// Distinct predicate and object per write: every fact is a
				// first on its subject+predicate — no dedup refresh, no
				// conflict adjudication, pure concurrent-write contention.
				id := strconv.Itoa(w) + "-" + strconv.Itoa(i)
				_, err := s.AddFact(ctx, model.FactWrite{
					SubjectID: "wiki/Home", Predicate: "stores-" + id, Object: "value-" + id,
					Origin: model.OriginWiki, SourceRef: "concurrent",
					EffectiveAt: ingestAt, Provenance: pageProv("concurrent-"+id, ingestAt),
				})
				if err != nil {
					errs <- err
				}
			}
		}(w, s)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent write failed: %v", err)
	}
	st, err := s0.Stats(ctx)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if st.FactsCurrent != int64(len(stores)*perWriter) {
		t.Fatalf("facts current = %d, want %d — a writer lost facts", st.FactsCurrent, len(stores)*perWriter)
	}
}

// #1129: two importers opening a brand-new scope concurrently both see
// user_version 0 before either migrates. The migration must re-read the
// version under the write lock so the loser stands down instead of replaying
// CREATE TABLE and failing "table entities already exists".
func TestConcurrentFirstOpenMigratesOnce(t *testing.T) {
	ctx := context.Background()
	for iter := 0; iter < 10; iter++ {
		dir := t.TempDir()
		const n = 8
		start := make(chan struct{})
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			go func() {
				<-start
				s, err := Open(ctx, dir, "wiki-harmostes")
				if err == nil {
					_ = s.Close()
				}
				errs <- err
			}()
		}
		close(start)
		for i := 0; i < n; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("iter %d: concurrent first Open failed: %v", iter, err)
			}
		}
	}
}

// #1129: open-time PRAGMAs retry SQLITE_BUSY with the bounded backoff, and
// non-busy errors return immediately (no wasted retries).
func TestRetryBusy(t *testing.T) {
	ctx := context.Background()
	busy := errors.New("The database file is locked (SQLITE_BUSY)")
	calls := 0
	if err := retryBusy(ctx, func() error {
		calls++
		if calls < 3 {
			return busy
		}
		return nil
	}); err != nil {
		t.Fatalf("retryBusy on transient busy: %v", err)
	}
	if calls != 3 {
		t.Fatalf("busy retries = %d, want 3", calls)
	}
	calls = 0
	nonBusy := errors.New("syntax error")
	if err := retryBusy(ctx, func() error { calls++; return nonBusy }); !errors.Is(err, nonBusy) {
		t.Fatalf("non-busy error = %v, want passthrough", err)
	}
	if calls != 1 {
		t.Fatalf("non-busy attempts = %d, want 1 (no retry)", calls)
	}
	calls = 0
	if err := retryBusy(ctx, func() error { calls++; return busy }); !isBusy(err) {
		t.Fatalf("exhausted busy error = %v, want the busy error", err)
	}
	if calls != busyRetries {
		t.Fatalf("exhausted attempts = %d, want %d", calls, busyRetries)
	}
}

func TestScopeRoundTrip(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()

	mustUpsertEntity(t, s, "wiki/Home", "page", "Home", "The wiki root page.", testProv)
	mustUpsertEntity(t, s, "wiki/Architecture", "page", "Architecture", "How the kernel fits together.", testProv)
	mustUpsertEntity(t, s, "concept/attempt", "concept", "Attempt", "One run of a workflow.", testProv)

	err := s.UpsertRelation(ctx, model.RelationWrite{
		FromID: "wiki/Home", ToID: "concept/attempt", Kind: "explains",
		Description: "Home introduces attempts.", Provenance: testProv,
	})
	if err != nil {
		t.Fatalf("upsert relation: %v", err)
	}

	mustAddFact(t, s, model.FactWrite{
		SubjectID: "wiki/Home", Predicate: "deployed-on", Object: "talos",
		Origin: model.OriginWiki, SourceRef: "wiki/Home.md", EffectiveAt: ingestAt, Provenance: testProv,
	})

	// Read back: entity with attributes.
	e, err := s.Entity(ctx, "wiki/Home")
	if err != nil {
		t.Fatalf("entity: %v", err)
	}
	if e.Kind != "page" || e.Name != "Home" || e.Attributes["source"] != "wiki" {
		t.Fatalf("entity round-trip mismatch: %+v", e)
	}

	// Read back: relation.
	rels, err := s.RelationsFrom(ctx, "wiki/Home")
	if err != nil {
		t.Fatalf("relations: %v", err)
	}
	if len(rels) != 1 || rels[0].ToID != "concept/attempt" || rels[0].Kind != "explains" {
		t.Fatalf("relation round-trip mismatch: %+v", rels)
	}
	if rels[0].Provenance.Attempt != testProv.Attempt {
		t.Fatalf("relation provenance lost: %+v", rels[0].Provenance)
	}

	// Read back: fact with status and provenance.
	facts, err := s.FactsFor(ctx, "wiki/Home")
	if err != nil {
		t.Fatalf("facts: %v", err)
	}
	if len(facts) != 1 || facts[0].Object != "talos" || facts[0].Status != model.StatusCurrent {
		t.Fatalf("fact round-trip mismatch: %+v", facts)
	}
	if facts[0].Provenance.Node != testProv.Node || facts[0].Provenance.InputSHA != testProv.InputSHA {
		t.Fatalf("fact provenance lost: %+v", facts[0].Provenance)
	}

	// Re-open the same file: the migration is idempotent, data persists.
	path := s.path
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	s2, err := Open(ctx, dirOf(path), "wiki-harmostes")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s2.Close() }()
	e2, err := s2.Entity(ctx, "wiki/Architecture")
	if err != nil {
		t.Fatalf("reopen entity: %v", err)
	}
	if e2.Name != "Architecture" {
		t.Fatalf("data lost across reopen: %+v", e2)
	}
}

func dirOf(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			return path[:i]
		}
	}
	return "."
}

func TestOpenRejectsBadScopeNames(t *testing.T) {
	for _, name := range []string{"", "Wiki", "has space", "../escape", "a/b"} {
		if s, err := Open(context.Background(), t.TempDir(), name); err == nil {
			_ = s.Close()
			t.Fatalf("scope %q must be rejected", name)
		}
	}
}

func TestProvenanceIsRequiredPerMutation(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()

	// No provenance: every write path refuses.
	if err := s.UpsertEntity(ctx, model.EntityWrite{ID: "x", Kind: "page", Name: "X"}); err == nil {
		t.Fatal("entity without provenance must fail")
	}
	if _, err := s.AddFact(ctx, model.FactWrite{
		SubjectID: "x", Predicate: "p", Object: "o", Origin: model.OriginWiki, Provenance: model.Provenance{Attempt: "a", Node: "n", At: ingestAt},
	}); err == nil {
		t.Fatal("fact without inputSHA must fail")
	}
	// Facts require an existing subject.
	mustUpsertEntity(t, s, "wiki/A", "page", "A", "", testProv)
	if _, err := s.AddFact(ctx, model.FactWrite{
		SubjectID: "wiki/missing", Predicate: "p", Object: "o", Origin: model.OriginWiki, Provenance: testProv,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("fact on missing subject: want ErrNotFound, got %v", err)
	}

	// Provenance present: every mutation is logged with attempt/node/sha.
	mustAddFact(t, s, model.FactWrite{
		SubjectID: "wiki/A", Predicate: "runs-on", Object: "talos",
		Origin: model.OriginWiki, SourceRef: "wiki/A.md", EffectiveAt: ingestAt, Provenance: testProv,
	})
	var attempt, node, sha string
	if err := s.db.QueryRowContext(ctx,
		`SELECT attempt, node, input_sha FROM mutations WHERE kind = 'fact.add'`).
		Scan(&attempt, &node, &sha); err != nil {
		t.Fatalf("mutation log: %v", err)
	}
	if attempt != testProv.Attempt || node != testProv.Node || sha != testProv.InputSHA {
		t.Fatalf("mutation log missing provenance: %s/%s/%s", attempt, node, sha)
	}
}

func TestConflictSurvivalEndToEnd(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()
	mustUpsertEntity(t, s, "wiki/Cilium", "page", "Cilium", "CNI.", testProv)

	// 1. An enriched claim lands, then the wiki (human authority) says
	//    otherwise: wiki wins by origin-rank, loser annotated, decision
	//    recorded.
	mustAddFact(t, s, model.FactWrite{
		SubjectID: "wiki/Cilium", Predicate: "default-NAT-mode", Object: "always",
		Origin: model.OriginEnriched, SourceRef: "agent-enrich", EffectiveAt: ingestAt, Provenance: testProv,
	})
	wiki := mustAddFact(t, s, model.FactWrite{
		SubjectID: "wiki/Cilium", Predicate: "default-NAT-mode", Object: "never",
		Origin: model.OriginWiki, SourceRef: "wiki/Cilium.md", EffectiveAt: ingestAt, Provenance: testProv,
	})
	if wiki.Resolution.Rule != "origin-rank" || !wiki.Resolution.IncomingIsWinner {
		t.Fatalf("wiki must win by origin-rank: %+v", wiki.Resolution)
	}
	facts, _ := s.FactsFor(ctx, "wiki/Cilium")
	if len(facts) != 2 {
		t.Fatalf("both facts stay (never delete): %d", len(facts))
	}
	for _, f := range facts {
		if f.Object == "always" && (f.Status != model.StatusSuperseded || f.SupersededBy != wiki.FactID) {
			t.Fatalf("loser must point at winner: %+v", f)
		}
		if f.Object == "never" && f.Status != model.StatusCurrent {
			t.Fatalf("winner must be current: %+v", f)
		}
	}
	rec, err := s.DecisionRecord(ctx, "wiki/Cilium", "default-NAT-mode")
	if err != nil || rec == nil || rec.AcceptedFactID != wiki.FactID || rec.Rule != "origin-rank" {
		t.Fatalf("decision record: %+v err=%v", rec, err)
	}

	// 2. The same wiki fact re-imports (identical): refresh, no new row,
	//    decision untouched.
	refresh := mustAddFact(t, s, model.FactWrite{
		SubjectID: "wiki/Cilium", Predicate: "default-NAT-mode", Object: "never",
		Origin: model.OriginWiki, SourceRef: "wiki/Cilium.md", EffectiveAt: ingestAt, Provenance: pageProv("Cilium-r2", ingestAt),
	})
	if refresh.Action != "refreshed" || refresh.FactID != wiki.FactID {
		t.Fatalf("identical re-import must refresh: %+v", refresh)
	}
	rec2, _ := s.DecisionRecord(ctx, "wiki/Cilium", "default-NAT-mode")
	if rec2.AcceptedFactID != rec.AcceptedFactID {
		t.Fatalf("decision must survive re-ingestion: %+v -> %+v", rec, rec2)
	}

	// 3. A new enriched claim competes: listed beside the standing
	//    decision, never pre-rejected (AC port).
	beside := mustAddFact(t, s, model.FactWrite{
		SubjectID: "wiki/Cilium", Predicate: "default-NAT-mode", Object: "strict",
		Origin: model.OriginEnriched, SourceRef: "agent-enrich-2", EffectiveAt: ingestAt, Provenance: testProv,
	})
	if beside.Resolution.Rule != "beside-decision" || beside.Resolution.IncomingStatus != model.StatusConflicting {
		t.Fatalf("want beside-decision: %+v", beside.Resolution)
	}
	rec3, _ := s.DecisionRecord(ctx, "wiki/Cilium", "default-NAT-mode")
	if rec3.AcceptedFactID != wiki.FactID {
		t.Fatalf("standing decision must survive the beside claim: %+v", rec3)
	}
	foundBeside := false
	for _, id := range rec3.CompetitorIDs {
		if id == beside.FactID {
			foundBeside = true
		}
	}
	if !foundBeside {
		t.Fatalf("beside claim must be listed on the record: %+v", rec3)
	}

	// 4. Retraction: the wiki page changes and no longer carries the
	//    accepted claim. Survival: the decision is replaced by
	//    re-adjudication over survivors.
	n, err := s.RetractBySource(ctx, "wiki/Cilium.md", pageProv("Cilium-r3", ingestAt))
	if err != nil || n != 1 {
		t.Fatalf("retract: n=%d err=%v", n, err)
	}
	if err := s.ReconcileSurvivors(ctx, pageProv("Cilium-r3", ingestAt)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	rec4, _ := s.DecisionRecord(ctx, "wiki/Cilium", "default-NAT-mode")
	if rec4 == nil || rec4.AcceptedFactID != beside.FactID || rec4.Rule != "rejudged" {
		t.Fatalf("decision must be replaced over survivors: %+v", rec4)
	}
	winner, err := s.Fact(ctx, beside.FactID)
	if err != nil || winner.Status != model.StatusCurrent {
		t.Fatalf("survivor must be the new current: %+v err=%v", winner, err)
	}
}

func TestConflictDroppedWhenNothingRemains(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()
	mustUpsertEntity(t, s, "wiki/Solo", "page", "Solo", "", testProv)
	mustAddFact(t, s, model.FactWrite{
		SubjectID: "wiki/Solo", Predicate: "owner", Object: "team-a",
		Origin: model.OriginWiki, SourceRef: "wiki/Solo.md", EffectiveAt: ingestAt, Provenance: testProv,
	})
	mustAddFact(t, s, model.FactWrite{
		SubjectID: "wiki/Solo", Predicate: "owner", Object: "team-b",
		Origin: model.OriginWiki, SourceRef: "wiki/Solo.md", EffectiveAt: ingestAt, Provenance: testProv,
	})
	// Both facts came from the same source; a page rewrite retracts both.
	if _, err := s.RetractBySource(ctx, "wiki/Solo.md", pageProv("Solo-r2", ingestAt)); err != nil {
		t.Fatalf("retract: %v", err)
	}
	if err := s.ReconcileSurvivors(ctx, pageProv("Solo-r2", ingestAt)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	rec, err := s.DecisionRecord(ctx, "wiki/Solo", "owner")
	if err != nil || rec != nil {
		t.Fatalf("decision must be dropped when nothing remains: %+v err=%v", rec, err)
	}
}

func TestSearchEntitiesMergesFTSAndSweep(t *testing.T) {
	s := openTestScope(t)
	mustUpsertEntity(t, s, "wiki/Home", "page", "Home", "The wiki root envelope page.", testProv)
	mustUpsertEntity(t, s, "repo/sym", "symbol", "NodeResultEnvelope", "The result wrapper type.", testProv)
	mustUpsertEntity(t, s, "wiki/Unrelated", "page", "Unrelated", "Nothing to see.", testProv)
	mustUpsertEntity(t, s, "wiki/WellKnown", "page", "Well-Known", "A well-known label with CI-CD history.", testProv)
	mustUpsertEntity(t, s, "wiki/SnakeCase", "page", "Snake Case", "The well_known_values table.", testProv)

	// FTS: exact tokens rank.
	hits, err := s.SearchEntities(context.Background(), "envelope", 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("want both envelope matches, got %+v", hits)
	}
	// LIKE sweep: camelCase substring found by a lowercase token even
	// though FTS tokenizes it as one word ("NodeResultEnvelope" tokens
	// differ from "result").
	hits, err = s.SearchEntities(context.Background(), "result", 10)
	if err != nil {
		t.Fatalf("search sweep: %v", err)
	}
	found := false
	for _, h := range hits {
		if h.ID == "repo/sym" {
			found = true
		}
	}
	if !found {
		t.Fatalf("sweep must find camelCase substring: %+v", hits)
	}
	// FTS syntax characters degrade to the sweep, not an error.
	if _, err := s.SearchEntities(context.Background(), `envelope" AND`, 10); err != nil {
		t.Fatalf("non-matchable query must degrade, not fail: %v", err)
	}
	// The hyphen is FTS5 query syntax: a hyphenated query must degrade to
	// the sweep and return the hyphenated description — never a SQL error
	// (review finding: "e-mail" errored with "no such column: mail").
	hits, err = s.SearchEntities(context.Background(), "well-known", 10)
	if err != nil {
		t.Fatalf("hyphenated query must degrade to the sweep: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("hyphenated sweep must match the hyphenated description")
	}
	// An underscore token passes matchable (bareword char) and reaches
	// FTS, which splits it into a two-token AND — that is legitimate
	// token recall, not wildcard over-matching; assert it finds both
	// pages and errors on nothing.
	hits, err = s.SearchEntities(context.Background(), "well_known", 10)
	if err != nil {
		t.Fatalf("underscore query: %v", err)
	}
	if len(hits) < 2 {
		t.Fatalf("underscore token must AND-match well+known on both pages: %+v", hits)
	}

	// LIKE wildcards inside a query token are escaped in the sweep: the
	// '%' forces the sweep, and "100%" must match only the literal
	// percent text, not "100x" (review finding: '%%' is not an escape).
	mustUpsertEntity(t, s, "wiki/Pct", "page", "Percent", "spikes at 100% peak load", testProv)
	mustUpsertEntity(t, s, "wiki/Times", "page", "Times", "spikes at 100x peak load", testProv)
	hits, err = s.SearchEntities(context.Background(), "100%", 10)
	if err != nil {
		t.Fatalf("percent query: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != "wiki/Pct" {
		t.Fatalf("escaped %% must match only the literal percent text: %+v", hits)
	}
}

func TestVectorTierScopesAndRanks(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()
	// Symbols are refused: the tier serves prose and descriptions only.
	if err := s.PutVector(ctx, "symbol", "x", []float32{1}, testProv); err == nil {
		t.Fatal("symbol vectors must be rejected")
	}
	if err := s.PutVector(ctx, "entity.description", "e1", []float32{1, 0}, testProv); err != nil {
		t.Fatalf("put: %v", err)
	}
	// The put is a mutation: it must appear in the audit chain.
	var mkind, mref string
	if err := s.db.QueryRowContext(ctx,
		`SELECT kind, ref FROM mutations WHERE kind = 'vector.put'`).Scan(&mkind, &mref); err != nil {
		t.Fatalf("vector put must log a mutation: %v", err)
	}
	if mref != "entity.description/e1" {
		t.Fatalf("mutation ref mismatch: %s", mref)
	}
	if err := s.PutVector(ctx, "entity.description", "e2", []float32{0, 1}, testProv); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := s.PutVector(ctx, "entity.description", "e3", []float32{0.9, 0.1}, testProv); err != nil {
		t.Fatalf("put: %v", err)
	}
	hits, err := s.SimilarVectors(ctx, "entity.description", []float32{1, 0}, 2)
	if err != nil {
		t.Fatalf("similarity: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("want 2 hits, got %+v", hits)
	}
	if hits[0].RefID != "e1" || hits[0].Similarity < 0.999 {
		t.Fatalf("identical vector must rank first: %+v", hits)
	}
	if hits[1].RefID != "e3" {
		t.Fatalf("near-parallel vector must rank second: %+v", hits)
	}
	// Dimension mismatch is an ingest bug: loud, not silently scored.
	if _, err := s.SimilarVectors(ctx, "entity.description", []float32{1, 0, 0}, 2); err == nil {
		t.Fatal("dimension mismatch must fail loudly")
	}
}

func TestReplacementSettlesBesideListedFactsEndToEnd(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()
	mustUpsertEntity(t, s, "wiki/NAT", "page", "NAT", "", testProv)

	// source X wins over enriched Y (record created)...
	mustAddFact(t, s, model.FactWrite{SubjectID: "wiki/NAT", Predicate: "mode", Object: "X-source-value", Origin: model.OriginSource, SourceRef: "raw/x.md", EffectiveAt: ingestAt, Provenance: testProv})
	mustAddFact(t, s, model.FactWrite{SubjectID: "wiki/NAT", Predicate: "mode", Object: "Y-enriched-value", Origin: model.OriginEnriched, SourceRef: "agent-enrich", EffectiveAt: ingestAt, Provenance: testProv})
	// ...Z arrives and is listed beside the standing decision...
	z := mustAddFact(t, s, model.FactWrite{SubjectID: "wiki/NAT", Predicate: "mode", Object: "Z-enriched-value", Origin: model.OriginEnriched, SourceRef: "agent-enrich-2", EffectiveAt: ingestAt, Provenance: testProv})
	if z.Resolution.Rule != "beside-decision" {
		t.Fatalf("want beside-decision for Z: %+v", z.Resolution)
	}
	// ...then the wiki replaces the decision entirely.
	q := mustAddFact(t, s, model.FactWrite{SubjectID: "wiki/NAT", Predicate: "mode", Object: "Q-wiki-value", Origin: model.OriginWiki, SourceRef: "wiki/NAT.md", EffectiveAt: ingestAt, Provenance: testProv})
	if !q.Resolution.IncomingIsWinner {
		t.Fatalf("wiki must replace the decision: %+v", q.Resolution)
	}

	// No conflicting fact may survive outside the decision record.
	rec, err := s.DecisionRecord(ctx, "wiki/NAT", "mode")
	if err != nil || rec == nil {
		t.Fatalf("record must exist: %+v err=%v", rec, err)
	}
	facts, _ := s.FactsFor(ctx, "wiki/NAT")
	for _, f := range facts {
		if f.Status == model.StatusConflicting {
			t.Fatalf("orphaned conflicting fact %d (%s) outside the record: %+v", f.ID, f.Object, f)
		}
	}
	inRecord := map[int64]bool{}
	for _, id := range rec.CompetitorIDs {
		inRecord[id] = true
	}
	if !inRecord[z.FactID] {
		t.Fatalf("beside-listed fact must ride along into the new record: %+v", rec)
	}
	if rec.AcceptedFactID != q.FactID {
		t.Fatalf("wiki fact must be accepted: %+v", rec)
	}
	zf, err := s.Fact(ctx, z.FactID)
	if err != nil || zf.Status != model.StatusSuperseded || zf.SupersededBy != q.FactID {
		t.Fatalf("beside-listed fact must be settled by the new winner: %+v err=%v", zf, err)
	}
}

func TestStatsReflectsTheScope(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()
	mustUpsertEntity(t, s, "wiki/A", "page", "A", "", testProv)
	mustAddFact(t, s, model.FactWrite{SubjectID: "wiki/A", Predicate: "p", Object: "v1", Origin: model.OriginWiki, EffectiveAt: ingestAt, Provenance: testProv})
	mustAddFact(t, s, model.FactWrite{SubjectID: "wiki/A", Predicate: "p", Object: "v2", Origin: model.OriginEnriched, EffectiveAt: ingestAt, Provenance: testProv})

	st, err := s.Stats(ctx)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if st.Entities != 1 || st.FactsCurrent != 1 || st.FactsSuperseded != 1 || st.DecisionRecords != 1 {
		t.Fatalf("stats mismatch: %+v", st)
	}
	if st.Mutations == 0 {
		t.Fatal("mutations must be counted")
	}
}

// KS-2: MutationsFor is the store-side half of the Attempt evidence join
// (ADR-0005/0028): a graph node's References must map 1:1 to the audit
// rows its mutations logged — exactly its own provenance, nothing else's.
func TestMutationsForJoinsByProvenance(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()

	// Two different executions (distinct provenance) mutate the scope:
	// one entity upsert, then a fact add that conflicts (adjudication row
	// included).
	execA := testProv
	mustUpsertEntity(t, s, "wiki/Join", "page", "Join", "The join probe.", execA)

	execB := pageProv("sha-execB", ingestAt.Add(time.Minute))
	execB.Node = "write-fact"
	mustAddFact(t, s, model.FactWrite{
		SubjectID: "wiki/Join", Predicate: "status", Object: "v1",
		Origin: model.OriginEnriched, SourceRef: "agent-enrich", Provenance: execB,
	})
	wiki := mustAddFact(t, s, model.FactWrite{
		SubjectID: "wiki/Join", Predicate: "status", Object: "v2",
		Origin: model.OriginWiki, SourceRef: "wiki/Join.md", Provenance: execB,
	})
	if wiki.Resolution.Rule != "origin-rank" || !wiki.Resolution.IncomingIsWinner {
		t.Fatalf("conflict expected for the second fact: %+v", wiki.Resolution)
	}

	rowsA, err := s.MutationsFor(ctx, execA)
	if err != nil {
		t.Fatalf("mutations for execA: %v", err)
	}
	if len(rowsA) != 1 || rowsA[0].Kind != "entity.upsert" || rowsA[0].Ref != "wiki/Join" {
		t.Fatalf("execA rows = %+v, want exactly entity.upsert:wiki/Join", rowsA)
	}

	rowsB, err := s.MutationsFor(ctx, execB)
	if err != nil {
		t.Fatalf("mutations for execB: %v", err)
	}
	var kinds []string
	for _, r := range rowsB {
		kinds = append(kinds, r.Kind+":"+r.Ref)
	}
	want := []string{
		"fact.add:" + fmtInt(t, 1), // first fact row (id 1 in this clean scope)
		"fact.add:" + fmtInt(t, wiki.FactID),
		"adjudicate.origin-rank:wiki/Join/status",
	}
	if len(rowsB) != len(want) {
		t.Fatalf("execB rows = %v, want %v", kinds, want)
	}
	for i, w := range want {
		if kinds[i] != w {
			t.Errorf("execB row %d = %q, want %q", i, kinds[i], w)
		}
	}
	if !rowsB[0].At.Equal(ingestAt.Add(time.Minute)) {
		t.Errorf("mutation At must round-trip from the row: %v", rowsB[0].At)
	}

	// A foreign provenance (different attempt) reads nothing.
	foreign := execA
	foreign.Attempt = "someone-else"
	if rows, err := s.MutationsFor(ctx, foreign); err != nil || len(rows) != 0 {
		t.Fatalf("foreign provenance must see no rows, got %d err=%v", len(rows), err)
	}
}

func fmtInt(t *testing.T, n int64) string {
	t.Helper()
	return strconv.FormatInt(n, 10)
}

// KS-4: the UI mounts the knowledge PVC and reads scopes. The sealed
// store's read-only surface: ro open fails loudly on a missing file,
// reads work, writes are refused by sqlite itself, and a ro open never
// migrates (ADR-0028: the store is sealed from human writes).
func TestOpenReadOnlyFailsOnMissingFile(t *testing.T) {
	s, err := OpenReadOnly(context.Background(), t.TempDir(), "wiki-harmostes")
	if err == nil {
		_ = s.Close()
		t.Fatal("ro open of a missing scope file must fail loudly")
	}
	if !strings.Contains(err.Error(), "wiki-harmostes.db") {
		t.Fatalf("error must name the path: %v", err)
	}
}

func TestOpenReadOnlyRoundTripAndRefusesWrites(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	w, err := Open(ctx, dir, "wiki-harmostes")
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	mustUpsertEntity(t, w, "wiki/Home", "page", "Home", "The wiki root page.", testProv)
	mustAddFact(t, w, model.FactWrite{
		SubjectID: "wiki/Home", Predicate: "deployed-on", Object: "talos",
		Origin: model.OriginWiki, SourceRef: "wiki/Home.md", EffectiveAt: ingestAt, Provenance: testProv,
	})
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	ro, err := OpenReadOnly(ctx, dir, "wiki-harmostes")
	if err != nil {
		t.Fatalf("open ro: %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })

	// Reads work through the ro handle.
	e, err := ro.Entity(ctx, "wiki/Home")
	if err != nil || e.Name != "Home" {
		t.Fatalf("ro entity read: %+v err=%v", e, err)
	}
	facts, err := ro.FactsFor(ctx, "wiki/Home")
	if err != nil || len(facts) != 1 || facts[0].Object != "talos" {
		t.Fatalf("ro facts read: %+v err=%v", facts, err)
	}
	list, err := ro.Entities(ctx, 10)
	if err != nil || len(list) != 1 || list[0].ID != "wiki/Home" {
		t.Fatalf("ro entity list: %+v err=%v", list, err)
	}

	// A write through the ro handle is refused — by sqlite (mode=ro),
	// not by us; prove nothing landed either.
	err = ro.UpsertEntity(ctx, model.EntityWrite{
		ID: "wiki/Rogue", Kind: "page", Name: "Rogue", Provenance: testProv,
	})
	if err == nil {
		t.Fatal("write through a ro handle must fail")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "readonly") {
		t.Fatalf("want a sqlite readonly error, got: %v", err)
	}
	// Prove ro is ro: reopen read-write and confirm the rogue write is
	// nowhere in the store.
	w2, err := Open(ctx, dir, "wiki-harmostes")
	if err != nil {
		t.Fatalf("reopen rw: %v", err)
	}
	t.Cleanup(func() { _ = w2.Close() })
	if list, err := w2.Entities(ctx, 10); err != nil || len(list) != 1 {
		t.Fatalf("rogue write must not have landed: %+v err=%v", list, err)
	}
}

func TestOpenReadOnlyDoesNotMigrate(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	path := dir + "/wiki-harmostes.db"

	// A store whose migrations are pending: a VALID sqlite file at
	// user_version=0 (a schema older than the code's), not a byte blob.
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	if _, err := raw.ExecContext(ctx, `CREATE TABLE legacy_imports (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("raw create: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("raw close: %v", err)
	}

	// The ro open succeeds on the pending store and leaves user_version
	// untouched — migrating is Open's job, never the reader's.
	ro, err := OpenReadOnly(ctx, dir, "wiki-harmostes")
	if err != nil {
		t.Fatalf("open ro: %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })
	var version int
	if err := ro.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != 0 {
		t.Fatalf("ro open migrated the store: user_version = %d, want 0", version)
	}

	// And the write-side Open does migrate it — proving the setup really
	// was a pending store that the ro open left alone.
	w, err := Open(ctx, dir, "wiki-harmostes")
	if err != nil {
		t.Fatalf("open rw on pending store: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if err := w.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version after rw open: %v", err)
	}
	if version != len(migrations) {
		t.Fatalf("rw open must migrate: user_version = %d, want %d", version, len(migrations))
	}
}

func TestEntitiesListsNewestFirstAndCapsLimit(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()

	// Distinct updated_at per insert: advance the store's clock.
	ids := []string{"wiki/Alpha", "wiki/Beta", "wiki/Gamma"}
	for i, id := range ids {
		at := ingestAt.Add(time.Duration(i) * time.Minute)
		s.now = func() time.Time { return at }
		mustUpsertEntity(t, s, id, "page", id, "", testProv)
	}

	got, err := s.Entities(ctx, 10)
	if err != nil {
		t.Fatalf("entities: %v", err)
	}
	if len(got) != 3 || got[0].ID != "wiki/Gamma" || got[2].ID != "wiki/Alpha" {
		t.Fatalf("want newest-first [Gamma Beta Alpha], got %+v", entityIDs(got))
	}

	// A refresh bumps the entity to the front.
	at := ingestAt.Add(time.Hour)
	s.now = func() time.Time { return at }
	mustUpsertEntity(t, s, "wiki/Alpha", "page", "Alpha", "refreshed", testProv)
	got, err = s.Entities(ctx, 10)
	if err != nil {
		t.Fatalf("entities after refresh: %v", err)
	}
	if len(got) != 3 || got[0].ID != "wiki/Alpha" || got[1].ID != "wiki/Gamma" {
		t.Fatalf("refreshed entity must lead: got %+v", entityIDs(got))
	}

	// LIMIT is honored.
	got, err = s.Entities(ctx, 2)
	if err != nil || len(got) != 2 || got[0].ID != "wiki/Alpha" {
		t.Fatalf("limit 2: got %+v err=%v", entityIDs(got), err)
	}

	// Cap discipline: 0/501/negative are rejected at the store's entry.
	for _, limit := range []int{0, -1, 501} {
		if _, err := s.Entities(ctx, limit); err == nil {
			t.Fatalf("entities limit %d must be rejected", limit)
		}
	}
}

// entityIDs renders an entity list as ID strings for assertion messages.
func entityIDs(list []model.Entity) []string {
	out := make([]string, len(list))
	for i, e := range list {
		out[i] = e.ID
	}
	return out
}

func TestConflictingFactsReturnsOnlyTheQueue(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()
	mustUpsertEntity(t, s, "wiki/Amb", "page", "Amb", "", testProv)

	// Same origin class, no effectiveAt on either side: the policy ties
	// and marks BOTH facts conflicting (ADR-0028 §5.3).
	first := mustAddFact(t, s, model.FactWrite{
		SubjectID: "wiki/Amb", Predicate: "owner", Object: "team-a",
		Origin: model.OriginWiki, SourceRef: "wiki/Amb.md", Provenance: testProv,
	})
	second := mustAddFact(t, s, model.FactWrite{
		SubjectID: "wiki/Amb", Predicate: "owner", Object: "team-b",
		Origin: model.OriginWiki, SourceRef: "wiki/Amb.md", Provenance: testProv,
	})
	if first.Resolution.Rule != "no-conflict" || second.Resolution.Rule != "ambiguous" {
		t.Fatalf("seed must produce an ambiguous tie: %+v / %+v", first.Resolution, second.Resolution)
	}

	// A live fact on another predicate must NOT ride the queue.
	mustAddFact(t, s, model.FactWrite{
		SubjectID: "wiki/Amb", Predicate: "deployed-on", Object: "talos",
		Origin: model.OriginWiki, SourceRef: "wiki/Amb.md", EffectiveAt: ingestAt, Provenance: testProv,
	})

	got, err := s.ConflictingFacts(ctx, 10)
	if err != nil {
		t.Fatalf("conflicting facts: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want exactly the two tied facts, got %+v", got)
	}
	// Newest first: the second write's row id is the larger.
	if got[0].ID != second.FactID || got[1].ID != first.FactID {
		t.Fatalf("want newest first (%d, %d), got (%d, %d)", second.FactID, first.FactID, got[0].ID, got[1].ID)
	}
	for _, f := range got {
		if f.Status != model.StatusConflicting {
			t.Fatalf("queue must carry conflicting only: %+v", f)
		}
		if f.Provenance.InputSHA == "" {
			t.Fatalf("conflicting fact must carry provenance: %+v", f)
		}
	}

	// Cap discipline.
	for _, limit := range []int{0, -1, 501} {
		if _, err := s.ConflictingFacts(ctx, limit); err == nil {
			t.Fatalf("conflicting facts limit %d must be rejected", limit)
		}
	}
}

func TestRelationsToFindsIncomingEdges(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()
	mustUpsertEntity(t, s, "wiki/Home", "page", "Home", "", testProv)
	mustUpsertEntity(t, s, "wiki/Other", "page", "Other", "", testProv)
	mustUpsertEntity(t, s, "concept/attempt", "concept", "Attempt", "", testProv)

	for _, r := range []model.Relation{
		{FromID: "wiki/Home", ToID: "concept/attempt", Kind: "explains", Provenance: testProv},
		{FromID: "wiki/Other", ToID: "concept/attempt", Kind: "cites", Provenance: testProv},
	} {
		if err := s.UpsertRelation(ctx, r); err != nil {
			t.Fatalf("upsert relation %s->%s: %v", r.FromID, r.ToID, err)
		}
	}

	got, err := s.RelationsTo(ctx, "concept/attempt")
	if err != nil {
		t.Fatalf("relations to: %v", err)
	}
	if len(got) != 2 || got[0].Kind != "cites" || got[0].FromID != "wiki/Other" ||
		got[1].Kind != "explains" || got[1].FromID != "wiki/Home" {
		t.Fatalf("incoming edges ordered by kind: got %+v", got)
	}
	if got[1].Provenance.Attempt != testProv.Attempt {
		t.Fatalf("relation provenance lost: %+v", got[1].Provenance)
	}

	// The from-side has nothing entering it.
	got, err = s.RelationsTo(ctx, "wiki/Home")
	if err != nil || len(got) != 0 {
		t.Fatalf("RelationsTo must mirror RelationsFrom, got %+v err=%v", got, err)
	}
}

func TestScopesListsScopeFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	for _, name := range []string{"a.db", "b.db", "notes.txt", "c.db"} {
		if err := os.WriteFile(dir+"/"+name, []byte("x"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	// A directory named *.db is not a scope file.
	if err := os.Mkdir(dir+"/d.db", 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	names, err := Scopes(ctx, dir)
	if err != nil {
		t.Fatalf("scopes: %v", err)
	}
	want := []string{"a", "b", "c"}
	if len(names) != len(want) {
		t.Fatalf("scopes = %v, want %v", names, want)
	}
	for i, w := range want {
		if names[i] != w {
			t.Fatalf("scopes[%d] = %q, want %q", i, names[i], w)
		}
	}

	// An empty dir lists no scopes and errors on nothing.
	empty, err := Scopes(ctx, t.TempDir())
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty dir: %v err=%v", empty, err)
	}

	// Input is validated at the entry: no dir, unreadable dir.
	if _, err := Scopes(ctx, ""); err == nil {
		t.Fatal("empty dir argument must be rejected")
	}
	if _, err := Scopes(ctx, dir+"/nope"); err == nil {
		t.Fatal("missing dir must be a wrapped error, not a panic or empty list")
	}
}

// KS-8: the graph_query overview/routes reads — kind census and
// kind-filtered edge listing.
func TestEntityAndRelationKindCounts(t *testing.T) {
	s := openTestScope(t)
	prov := testProv
	mustUpsertEntity(t, s, "mod-a", "module", "a", "", prov)
	mustUpsertEntity(t, s, "mod-b", "module", "b", "", prov)
	mustUpsertEntity(t, s, "rt-main", "route", "GET /main", "", prov)
	mustUpsertRelation(t, s, "mod-a", "rt-main", "serves", prov)
	mustUpsertRelation(t, s, "mod-b", "rt-main", "serves", prov)

	kinds, err := s.EntityKindCounts(context.Background())
	if err != nil {
		t.Fatalf("entity kind counts: %v", err)
	}
	if kinds["module"] != 2 || kinds["route"] != 1 || len(kinds) != 2 {
		t.Fatalf("entity kinds = %v, want module:2 route:1", kinds)
	}
	rk, err := s.RelationKindCounts(context.Background())
	if err != nil {
		t.Fatalf("relation kind counts: %v", err)
	}
	if rk["serves"] != 2 || len(rk) != 1 {
		t.Fatalf("relation kinds = %v, want serves:2", rk)
	}
}

func TestRelationsByKindListsCapped(t *testing.T) {
	s := openTestScope(t)
	prov := testProv
	for i := 0; i < 5; i++ {
		mustUpsertEntity(t, s, fmt.Sprintf("m%d", i), "module", fmt.Sprintf("m%d", i), "", prov)
		mustUpsertEntity(t, s, fmt.Sprintf("r%d", i), "route", fmt.Sprintf("r%d", i), "", prov)
		mustUpsertRelation(t, s, fmt.Sprintf("m%d", i), fmt.Sprintf("r%d", i), "serves", prov)
	}
	got, err := s.RelationsByKind(context.Background(), "serves", 3)
	if err != nil {
		t.Fatalf("relations by kind: %v", err)
	}
	if len(got) != 3 || got[0].FromID != "m0" || got[2].FromID != "m2" {
		t.Fatalf("relations by kind = %d rows (first %s), want 3 capped rows from m0", len(got), got[0].FromID)
	}
	if none, err := s.RelationsByKind(context.Background(), "matched-route", 10); err != nil || len(none) != 0 {
		t.Fatalf("absent kind = %v, %v; want empty, nil", none, err)
	}
	if _, err := s.RelationsByKind(context.Background(), "serves", 0); err == nil {
		t.Fatal("limit 0 must refuse (the cap is caller-owned and enforced)")
	}
}

func mustUpsertRelation(t *testing.T, s *ScopeStore, from, to, kind string, prov model.Provenance) {
	t.Helper()
	err := s.UpsertRelation(context.Background(), model.RelationWrite{
		FromID: from, ToID: to, Kind: kind, Provenance: prov,
	})
	if err != nil {
		t.Fatalf("upsert relation %s->%s (%s): %v", from, to, kind, err)
	}
}

// TestDeleteEntityRefusesFactBearingAndCleansTiers: an entity with facts
// is never deleted (ADR-0028 §5.2) — the call refuses and the row stays;
// a fact-less entity's delete takes its relations, FTS row, vectors and
// audit row with it.
func TestDeleteEntityRefusesFactBearingAndCleansTiers(t *testing.T) {
	ctx := context.Background()
	s := openTestScope(t)
	seed := func(id string) {
		if err := s.UpsertEntity(ctx, model.EntityWrite{
			ID: id, Kind: "page", Name: id, Description: "ghost page",
			Attributes: map[string]string{"ingested_repo": "acme/wiki"}, Provenance: testProv,
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed("wiki/Ghost")
	seed("wiki/Kept")
	if err := s.UpsertRelation(ctx, model.RelationWrite{
		FromID: "wiki/Kept", ToID: "wiki/Ghost", Kind: "links", Provenance: testProv,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutVector(ctx, "entity.description", "wiki/Ghost", []float32{0.5, 0.5}, testProv); err != nil {
		t.Fatal(err)
	}

	// Fact-less ghost: delete cleans every tier and logs entity.delete.
	if err := s.DeleteEntity(ctx, "wiki/Ghost", testProv); err != nil {
		t.Fatalf("delete ghost: %v", err)
	}
	if _, err := s.Entity(ctx, "wiki/Ghost"); !errors.Is(err, ErrNotFound) {
		t.Errorf("ghost entity still present: %v", err)
	}
	rows, err := s.EntitiesWithAttribute(ctx, "ingested_repo")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rows {
		if e.ID == "wiki/Ghost" {
			t.Error("ghost still listed by EntitiesWithAttribute")
		}
	}
	hits, err := s.SearchEntities(ctx, "ghost page", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.ID == "wiki/Ghost" {
			t.Error("ghost FTS row survived the delete")
		}
	}
	muts, err := s.MutationsFor(ctx, testProv)
	if err != nil {
		t.Fatal(err)
	}
	var sawDelete bool
	for _, m := range muts {
		if m.Kind == "entity.delete" && m.Ref == "wiki/Ghost" {
			sawDelete = true
		}
	}
	if !sawDelete {
		t.Error("entity.delete audit row missing")
	}

	// Fact-bearing entity: refuse and keep the row.
	if err := s.UpsertEntity(ctx, model.EntityWrite{
		ID: "wiki/Ghost2", Kind: "page", Name: "Ghost2", Provenance: testProv,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddFact(ctx, model.FactWrite{
		SubjectID: "wiki/Ghost2", Predicate: "p", Object: "o",
		Origin: model.OriginWiki, Provenance: testProv,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteEntity(ctx, "wiki/Ghost2", testProv); err == nil {
		t.Fatal("DeleteEntity deleted a fact-bearing entity — facts are never deleted")
	}
	if _, err := s.Entity(ctx, "wiki/Ghost2"); err != nil {
		t.Errorf("fact-bearing entity gone after refused delete: %v", err)
	}
}

// TestApplyBatchIsAtomicAndSingleCommit: entities and relations land in
// ONE transaction (the importers' fast path — per-row commits cost a
// fsync each on the scope's network filesystem) and a bad row rolls the
// whole batch back.
func TestApplyBatchIsAtomicAndSingleCommit(t *testing.T) {
	ctx := context.Background()
	s := openTestScope(t)
	ents := []model.EntityWrite{
		{ID: "a", Kind: "page", Name: "A", Provenance: testProv},
		{ID: "b", Kind: "page", Name: "B", Provenance: testProv},
	}
	rels := []model.RelationWrite{
		{FromID: "a", ToID: "b", Kind: "links", Provenance: testProv},
	}
	if err := s.ApplyBatch(ctx, ents, rels); err != nil {
		t.Fatalf("apply batch: %v", err)
	}
	got, err := s.RelationsFrom(ctx, "a")
	if err != nil || len(got) != 1 || got[0].ToID != "b" {
		t.Fatalf("relations after batch: %v (err=%v)", got, err)
	}

	// A bad row (missing name) rolls the whole batch back — including the
	// good rows BEFORE it in the slice.
	bad := []model.EntityWrite{
		{ID: "c", Kind: "page", Name: "C", Provenance: testProv},
		{ID: "d", Kind: "page", Name: "", Provenance: testProv},
	}
	if err := s.ApplyBatch(ctx, bad, nil); err == nil {
		t.Fatal("bad entity accepted in batch")
	}
	if _, err := s.Entity(ctx, "c"); !errors.Is(err, ErrNotFound) {
		t.Errorf("entity c survived a rolled-back batch: %v", err)
	}
}
