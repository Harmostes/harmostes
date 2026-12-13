package graph

// KS-2 acceptance, end to end: the dummy knowledge workflow —
// seed(entity) → fact(add-fact, effectiveAt) → lookup(search) →
// dossier(entity) — through the REAL GraphExecutor with the REAL store and
// the REAL executors, envelopes landing on a controller-runtime fake
// Attempt via the worker's OnNodeResult hook, then the outcome record.
// This is the join the whole KS-2 brief exists for: every store mutation
// is traceable to the Attempt's evidence chain, and a re-record (retry /
// re-arm with identical envelopes) adds no new Evidence rows.

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/attempt"
	"github.com/Harmostes/harmostes/internal/k8s"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

func TestKnowledgeWorkflowJoinsStoreMutationsIntoAttemptEvidence(t *testing.T) {
	dir := t.TempDir()
	reg := NewDefaultRegistry(Dependencies{
		KnowledgeStores: KnowledgeDirOpener(dir),
		KubeClient:      newFakeKubeClient(),
	})

	g := v1alpha1.GraphSpec{
		Nodes: []v1alpha1.NodeSpec{
			knowledgeWriteNode("seed", KnowledgeWriteConfig{
				Scope: "wiki-harmostes",
				Op:    KnowledgeOpUpsertEntity,
				Entity: &KnowledgeEntity{
					ID:          "wiki/Home",
					Kind:        "page",
					Name:        "Home",
					Description: "The wiki/Home root page.",
				},
			}),
			knowledgeWriteNode("fact", KnowledgeWriteConfig{
				Scope: "wiki-harmostes",
				Op:    KnowledgeOpAddFact,
				Fact: &KnowledgeFact{
					Subject:     "wiki/Home",
					Predicate:   "review-status",
					Object:      "reviewed",
					Origin:      "wiki",
					SourceRef:   "wiki/Home.md",
					EffectiveAt: "2026-12-14T09:00:00Z",
				},
			}),
			knowledgeReadNode("lookup", KnowledgeReadConfig{
				Scope: "wiki-harmostes",
				Op:    KnowledgeOpSearch,
				// The resolver's actual template grammar (the doc'd
				// nodes.<id>.outputs.<name> form predates KS-2 and does not
				// resolve — pre-existing drift, recorded in the KS-2 report).
				Query: "{{ .Nodes.seed.ref }}",
			}),
			knowledgeReadNode("dossier", KnowledgeReadConfig{
				Scope: "wiki-harmostes",
				Op:    KnowledgeOpEntity,
				ID:    "{{ .Nodes.seed.ref }}",
			}),
		},
		Edges: []v1alpha1.EdgeSpec{
			{From: "seed", To: "fact"},
			{From: "fact", To: "lookup"},
			{From: "lookup", To: "dossier"},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(k8s.Scheme()).
		WithStatusSubresource(&v1alpha1.Attempt{}).
		WithObjects(&v1alpha1.Attempt{ObjectMeta: metav1.ObjectMeta{Name: "att-1", Namespace: "harmostes"}}).
		Build()
	recorded := map[string]v1alpha1.NodeResultEnvelope{}
	e := NewGraphExecutor(reg, nil,
		WithRunID("run-1"),
		WithAttemptName("att-1"),
		WithOnNodeResult(func(_ context.Context, env v1alpha1.NodeResultEnvelope) {
			recorded[env.NodeID] = env
			if err := attempt.UpsertNodeResult(context.Background(), cl, "harmostes", "att-1", env); err != nil {
				t.Errorf("upsert node result %s: %v", env.NodeID, err)
			}
		}),
	)

	result, err := e.Execute(context.Background(), g, "knowledge-flow")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != StatusGreen {
		t.Fatalf("graph must run green, got %s: %s", result.Status, result.Message)
	}
	for _, id := range []string{"seed", "fact", "lookup", "dossier"} {
		if _, ok := result.NodeResults[id]; !ok {
			t.Fatalf("node %s did not execute", id)
		}
	}
	if got := result.NodeResults["lookup"].Outputs["count"]; got == 0 {
		t.Errorf("search must find the seeded entity via the templated query, got %v", result.NodeResults["lookup"].Outputs)
	}
	if result.NodeResults["dossier"].Outputs["found"] != true {
		t.Errorf("dossier must find the entity via the templated id: %v", result.NodeResults["dossier"].Outputs)
	}

	// Read the store back — the writes actually landed on disk, not just
	// in outputs.
	s, err := store.Open(context.Background(), dir, "wiki-harmostes")
	if err != nil {
		t.Fatalf("reopen scope: %v", err)
	}
	defer func() { _ = s.Close() }()
	entity, err := s.Entity(context.Background(), "wiki/Home")
	if err != nil || entity.Name != "Home" {
		t.Fatalf("entity readback: %+v err=%v", entity, err)
	}
	facts, err := s.FactsFor(context.Background(), "wiki/Home")
	if err != nil || len(facts) != 1 || facts[0].Object != "reviewed" {
		t.Fatalf("fact readback: %+v err=%v", facts, err)
	}
	if facts[0].EffectiveAt.IsZero() {
		t.Errorf("effectiveAt must reach the store (same-class recency input)")
	}

	// The store-side half of the join: each write node's mutations carry
	// THIS attempt's provenance — not the run's, not the workflow's.
	for _, nodeID := range []string{"seed", "fact"} {
		rows, err := s.MutationsFor(context.Background(), model.Provenance{
			Attempt: "att-1", Node: nodeID,
			InputSHA: payloadField(t, recorded[nodeID], "inputSHA"),
		})
		if err != nil || len(rows) == 0 {
			t.Fatalf("mutations for %s: %d rows err=%v — the join is broken", nodeID, len(rows), err)
		}
		for _, r := range rows {
			if r.Attempt != "att-1" || r.Node != nodeID {
				t.Errorf("mutation row %+v: wrong provenance", r)
			}
		}
	}

	// The Attempt-side half: outcome record → NodeResults for all four
	// nodes, Evidence carrying the write nodes' identifiers.
	envelopes := make([]v1alpha1.NodeResultEnvelope, 0, len(result.NodeEnvelopes))
	for _, id := range []string{"seed", "fact", "lookup", "dossier"} {
		envelopes = append(envelopes, result.NodeEnvelopes[id])
	}
	if err := attempt.RecordRunOutcome(context.Background(), cl, "harmostes", "att-1", attempt.RunOutcome{
		RunName: "run-1", Phase: "succeeded", Envelopes: envelopes, Message: "knowledge flow green",
	}); err != nil {
		t.Fatalf("record outcome: %v", err)
	}
	var got v1alpha1.Attempt
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "harmostes", Name: "att-1"}, &got); err != nil {
		t.Fatalf("get attempt: %v", err)
	}
	if len(got.Status.NodeResults) != 4 {
		t.Fatalf("NodeResults = %d, want 4 (every node's envelope persisted)", len(got.Status.NodeResults))
	}
	seen := map[string]bool{}
	for _, ev := range got.Status.Evidence {
		seen[ev.Kind+"/"+ev.Identifier] = true
	}
	if !seen["knowledge-mutation/entity.upsert:wiki/Home"] {
		t.Errorf("evidence missing the entity mutation: %v", seen)
	}
	hasFactAdd := false
	for k := range seen {
		if strings.HasPrefix(k, "knowledge-mutation/fact.add:") {
			hasFactAdd = true
		}
	}
	if !hasFactAdd {
		t.Errorf("evidence missing the fact mutation: %v", seen)
	}

	// A second IDENTICAL recording (the re-arm/retry shape: same envelopes
	// re-recorded) must add NO new Evidence rows — the ledger's dedupe.
	nEvidence := len(got.Status.Evidence)
	if err := attempt.RecordRunOutcome(context.Background(), cl, "harmostes", "att-1", attempt.RunOutcome{
		RunName: "run-1", Phase: "succeeded", Envelopes: envelopes, Message: "knowledge flow green",
	}); err != nil {
		t.Fatalf("re-record: %v", err)
	}
	var got2 v1alpha1.Attempt
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "harmostes", Name: "att-1"}, &got2); err != nil {
		t.Fatalf("get attempt: %v", err)
	}
	if len(got2.Status.Evidence) != nEvidence {
		t.Errorf("identical re-record grew Evidence %d → %d — duplicates in the evidence chain", nEvidence, len(got2.Status.Evidence))
	}
}

func payloadField(t *testing.T, env v1alpha1.NodeResultEnvelope, key string) string {
	t.Helper()
	p := payloadMap(t, NodeResult{Envelope: &env})
	v, _ := p[key].(string)
	return v
}
