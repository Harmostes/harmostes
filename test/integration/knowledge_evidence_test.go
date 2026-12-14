//go:build integration

// KS-2's envtest leg (ADR-0028 + the #315 doctrine): fake clients cannot
// see CRD schema pruning. The knowledge write's EvidenceReferences, Claim,
// and object-shaped Payload must survive a REAL API-server round-trip
// through Attempt status — a stale CRD would zero them here while every
// fake-based test stays green.
package integration

import (
	"context"
	"encoding/json"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/attempt"
	"github.com/Harmostes/harmostes/internal/graph"
	"github.com/Harmostes/harmostes/internal/k8s"
)

func TestKnowledgeEvidenceSurvivesAPIServerRoundTrip(t *testing.T) {
	c := startEnv(t)
	ctx := context.Background()

	wf := fixtureWorkflow(t, c, "knowledge-evidence")
	obj := attempt.DeriveObjective(wf, attempt.TriggerContext{Revision: "sha-know", Source: "webhook"})
	a, _, err := attempt.ResolveOrCreate(ctx, c, obj, attempt.ResolveOptions{
		Namespace: "default", WorkflowRef: "default/knowledge-evidence", Owner: wf, Scheme: k8s.Scheme(),
	})
	if err != nil {
		t.Fatalf("ResolveOrCreate: %v", err)
	}

	exec := graph.NewKnowledgeWriteExecutor(graph.KnowledgeDirOpener(t.TempDir()), nil)
	res, err := exec.Execute(ctx, v1alpha1.NodeSpec{
		ID: "import", Type: v1alpha1.NodeTypeKnowledgeWrite,
		Config: mustRawJSON(t, graph.KnowledgeWriteConfig{
			Scope: "wiki-harmostes",
			Op:    graph.KnowledgeOpUpsertEntity,
			Entity: &graph.KnowledgeEntity{
				ID: "wiki/Home", Kind: "page", Name: "Home", Description: "The wiki/Home root page.",
			},
		}),
	}, graph.NodeEnv{Attempt: a.Name, Namespace: "default"})
	if err != nil || res.Status != graph.StatusGreen {
		t.Fatalf("write executor: %v %+v", err, res)
	}

	if err := attempt.RecordRunStarted(ctx, c, "default", a.Name, "run-1"); err != nil {
		t.Fatalf("RecordRunStarted: %v", err)
	}
	env := res.Envelope
	if err := attempt.UpsertNodeResult(ctx, c, "default", a.Name, *env); err != nil {
		t.Fatalf("UpsertNodeResult: %v", err)
	}
	if err := attempt.RecordRunOutcome(ctx, c, "default", a.Name, attempt.RunOutcome{
		RunName: "run-1", Phase: "succeeded", Envelopes: []v1alpha1.NodeResultEnvelope{*env},
	}); err != nil {
		t.Fatalf("RecordRunOutcome: %v", err)
	}

	var got v1alpha1.Attempt
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: a.Name}, &got); err != nil {
		t.Fatalf("get attempt: %v", err)
	}
	if len(got.Status.NodeResults) != 1 {
		t.Fatalf("NodeResults = %d, want the write envelope", len(got.Status.NodeResults))
	}
	stored := got.Status.NodeResults[0]

	// References intact — the store-mutation evidence chain.
	if len(stored.References) != 1 {
		t.Fatalf("References = %+v, want the mutation row", stored.References)
	}
	if stored.References[0].Kind != "knowledge-mutation" ||
		stored.References[0].Identifier != "entity.upsert:wiki/Home" ||
		stored.References[0].Binding != "wiki-harmostes" {
		t.Errorf("References[0] = %+v", stored.References[0])
	}

	// Claim intact — validated trust class survives the round-trip.
	if len(stored.Claims) != 1 || stored.Claims[0].Type != "knowledge.scope.mutated" ||
		stored.Claims[0].TrustClass != v1alpha1.ClaimTrustValidated {
		t.Errorf("Claims = %+v, want the validated scope-mutated claim", stored.Claims)
	}

	// Payload intact AND object-shaped (json.RawMessage passes through as
	// the object the CRD schema declares; []byte would base64 here — the
	// #315 shape).
	var payload map[string]any
	if err := json.Unmarshal(stored.Payload, &payload); err != nil {
		t.Fatalf("payload is not a JSON object after the round-trip: %v (%s)", err, string(stored.Payload))
	}
	if payload["scope"] != "wiki-harmostes" || payload["op"] != "upsert-entity" {
		t.Errorf("payload = %v", payload)
	}

	// Evidence landed in the Attempt's evidence tail.
	found := false
	for _, ev := range got.Status.Evidence {
		if ev.Identifier == "entity.upsert:wiki/Home" && ev.Kind == "knowledge-mutation" {
			found = true
		}
	}
	if !found {
		t.Errorf("evidence tail missing the mutation: %+v", got.Status.Evidence)
	}
}

func mustRawJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	return b
}
