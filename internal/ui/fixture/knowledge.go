package fixture

// The fixture knowledge scope (KS-4, ADR-0028 §6): a real store seeded
// ONCE at boot through the store's production Open path — never a fake.
// The UI reads it through store.OpenReadOnly pages; the fixture world
// itself never writes knowledge again (the store is sealed, and the
// fixture honors that). The temp dir lives for the process, like the
// fixture's extracted chart.

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// KnowledgeScope is the fixture scope name the knowledge pages list.
const KnowledgeScope = "wiki-harmostes"

// CodeGraphScope is the fixture code-graph scope (#1138): the architecture
// views list it, the path view walks its matched-route edge, the chip
// shows its freshness.
const CodeGraphScope = "codegraph-acme-widget-abc1234def0"

// seedKnowledge opens a real scope under a fresh temp dir and seeds it:
// three entities, two live facts, one wiki-vs-enriched adjudication (the
// decision record the dossier banner shows), two relations in and one out
// on the dossier subject, and one ambiguous tie — same origin class, no
// effectiveAt — whose two rows ARE the conflict queue. Every assertion the
// e2e makes below is checked here first: a drift is a boot failure, not a
// red browser run three tiers away.
func seedKnowledge(logger *slog.Logger) (string, error) {
	dir, err := os.MkdirTemp("", "harmostes-fixture-knowledge-")
	if err != nil {
		return "", fmt.Errorf("knowledge fixture dir: %w", err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, dir, KnowledgeScope)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("open fixture scope: %w", err)
	}
	prov := func(ref string) model.Provenance {
		return model.Provenance{Attempt: "fixture/seed", Node: "seed", InputSHA: "fixture-" + ref, At: base}
	}
	seededAt := base.Add(-2 * time.Hour) // knowledge older than the runs — a store that pre-dates this boot

	for _, e := range []model.EntityWrite{
		{ID: "wiki/Home", Kind: "page", Name: "Home", Description: "The wiki entry page", Provenance: prov("home")},
		{ID: "wiki/Cilium", Kind: "page", Name: "Cilium", Description: "Cilium NAT notes", Provenance: prov("cilium")},
		{ID: "concept/nat", Kind: "concept", Name: "NAT", Description: "Network address translation", Provenance: prov("nat")},
	} {
		if err := st.UpsertEntity(ctx, e); err != nil {
			_ = st.Close()
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("upsert entity %s: %w", e.ID, err)
		}
	}
	live := []model.FactWrite{
		{SubjectID: "wiki/Home", Predicate: "deployed-on", Object: "talos", Origin: model.OriginWiki, SourceRef: "wiki/Home.md", EffectiveAt: seededAt, Provenance: prov("f1")},
		{SubjectID: "wiki/Home", Predicate: "review-gate", Object: "pr-review", Origin: model.OriginWiki, SourceRef: "wiki/Home.md", EffectiveAt: seededAt, Provenance: prov("f2")},
	}
	for i, w := range live {
		if _, err := st.AddFact(ctx, w); err != nil {
			_ = st.Close()
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("add live fact %d: %w", i, err)
		}
	}
	// wiki outranks enriched at equal recency: origin-rank adjudication,
	// the loser superseded, the decision record the dossier banner shows.
	enriched := model.FactWrite{SubjectID: "wiki/Cilium", Predicate: "default-NAT-mode", Object: "gateway-SNAT", Origin: model.OriginEnriched, SourceRef: "agent-enrich", EffectiveAt: seededAt, Provenance: prov("f3")}
	if _, err := st.AddFact(ctx, enriched); err != nil {
		_ = st.Close()
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("add enriched fact: %w", err)
	}
	wiki := model.FactWrite{SubjectID: "wiki/Cilium", Predicate: "default-NAT-mode", Object: "full-SNAT", Origin: model.OriginWiki, SourceRef: "wiki/Cilium.md", EffectiveAt: seededAt, Provenance: prov("f4")}
	res, err := st.AddFact(ctx, wiki)
	if err != nil {
		_ = st.Close()
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("add wiki fact: %w", err)
	}
	if res.Resolution.Rule != "origin-rank" || !res.Resolution.IncomingIsWinner {
		_ = st.Close()
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("fixture must adjudicate by origin-rank: %+v", res.Resolution)
	}
	if rec, err := st.DecisionRecord(ctx, "wiki/Cilium", "default-NAT-mode"); err != nil || rec == nil || rec.Rule != "origin-rank" {
		_ = st.Close()
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("fixture decision record: %+v err=%w", rec, err)
	}
	// The ambiguous tie (the store test's pattern): same origin class, no
	// effectiveAt on either side — the policy marks BOTH facts conflicting.
	tie := []model.FactWrite{
		{SubjectID: "wiki/Home", Predicate: "owner", Object: "team-a", Origin: model.OriginWiki, SourceRef: "wiki/Home.md", Provenance: prov("f5")},
		{SubjectID: "wiki/Home", Predicate: "owner", Object: "team-b", Origin: model.OriginWiki, SourceRef: "wiki/Home.md", Provenance: prov("f6")},
	}
	for i, w := range tie {
		if _, err := st.AddFact(ctx, w); err != nil {
			_ = st.Close()
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("add tie fact %d: %w", i, err)
		}
	}
	conflicts, err := st.ConflictingFacts(ctx, 10)
	if err != nil || len(conflicts) != 2 {
		_ = st.Close()
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("fixture conflict queue: n=%d err=%v", len(conflicts), err)
	}
	for _, rel := range []model.Relation{
		{FromID: "wiki/Home", ToID: "wiki/Cilium", Kind: "links", Description: "related notes", Provenance: prov("r1")},
		{FromID: "concept/nat", ToID: "wiki/Home", Kind: "explains", Description: "concept explained on Home", Provenance: prov("r2")},
		{FromID: "wiki/Cilium", ToID: "concept/nat", Kind: "describes", Description: "page about the concept", Provenance: prov("r3")},
	} {
		if err := st.UpsertRelation(ctx, rel); err != nil {
			_ = st.Close()
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("upsert relation %s->%s: %w", rel.FromID, rel.ToID, err)
		}
	}
	if err := st.Close(); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("close fixture scope: %w", err)
	}

	// One real code-graph scope (#1138): the architecture views, the path
	// view and the staleness chip need live data in the fixture world too.
	// Seeded through the same production Open path, stamped the way the
	// importer leaves it (ingested_repo, revision, file, line).
	cg, err := store.Open(ctx, dir, CodeGraphScope)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("open fixture code-graph scope: %w", err)
	}
	cgProv := prov("codegraph")
	for _, e := range []model.EntityWrite{
		{ID: "module-src", Kind: "module", Name: "src",
			Attributes: map[string]string{
				"file": "src/index.js", "line": "1", "language": "javascript",
				"repo": "server", "ingested_repo": "acme/widget", "revision": "abc1234def0",
			},
			Provenance: cgProv},
		{ID: "route-/api/orders/list", Kind: "route", Name: "/api/orders/list",
			Attributes: map[string]string{
				"file": "src/routes/orders.js", "line": "8", "language": "javascript",
				"repo": "server", "ingested_repo": "acme/widget", "revision": "abc1234def0",
			},
			Provenance: cgProv},
	} {
		if err := cg.UpsertEntity(ctx, e); err != nil {
			_ = cg.Close()
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("upsert fixture code-graph entity %s: %w", e.ID, err)
		}
	}
	if err := cg.UpsertRelation(ctx, model.Relation{
		FromID: "module-src", ToID: "route-/api/orders/list", Kind: "matched-route",
		Provenance: cgProv,
	}); err != nil {
		_ = cg.Close()
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("upsert fixture code-graph relation: %w", err)
	}
	if err := cg.Close(); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("close fixture code-graph scope: %w", err)
	}
	logger.Info("knowledge fixture seeded", "dir", dir, "scope", KnowledgeScope, "codeGraph", CodeGraphScope)
	return dir, nil
}
