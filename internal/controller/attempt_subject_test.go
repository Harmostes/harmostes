package controller

// #1005: the Attempt objective derives from the MERGED spec on a throwaway
// copy, and its subject comes from the SAME scope-config seam the gate and
// the workspace plugin read — not from Source.Repo, which no instance in the
// fleet sets (the template's spec.source is the template-repo locator, a
// different concept). Before the fix every Attempt CR minted with an empty
// Primary Subject (133/133 live), and fork-maintenance instances minted as
// documentation-sync because their fork identity travels as a config def
// name, invisible to the raw-CR derivation.

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/k8s"
)

func attemptSubjectFixture(t *testing.T, wf *v1alpha1.Workflow, tmpl *v1alpha1.WorkflowTemplate) (*WorkflowReconciler, string) {
	t.Helper()
	cl := fake.NewClientBuilder().
		WithScheme(k8s.Scheme()).
		WithStatusSubresource(&v1alpha1.Attempt{}).
		WithObjects(wf).
		Build()
	if tmpl != nil {
		cp := tmpl.DeepCopy()
		if err := cl.Create(context.Background(), cp); err != nil {
			t.Fatalf("create template: %v", err)
		}
	}
	r := &WorkflowReconciler{Client: cl, Scheme: k8s.Scheme()}
	return r, r.resolveAttempt(context.Background(), wf)
}

func mintedAttempt(t *testing.T, r *WorkflowReconciler, wf *v1alpha1.Workflow, name string) *v1alpha1.Attempt {
	t.Helper()
	var got v1alpha1.Attempt
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: wf.Namespace, Name: name}, &got); err != nil {
		t.Fatalf("get minted attempt %s: %v", name, err)
	}
	return &got
}

func TestResolveAttempt_PrReviewSubjectFromConfig(t *testing.T) {
	wf := &v1alpha1.Workflow{}
	wf.Name = "pr-review-rhesadox"
	wf.Namespace = "harmostes"
	wf.Spec.TemplateRef = "pr-review"
	wf.Spec.Source = v1alpha1.SourceSpec{Kind: "webhook"}
	wf.Spec.Config = []byte(`{"repos":["git.rezus.cloud/tibrez/rhesadox"],"label":"needs-review"}`)
	wf.Spec.ReviewReady = &v1alpha1.ReviewReadySpec{}
	wf.Annotations = map[string]string{v1alpha1.TriggerRevisionAnnotation: "b3f0479be049"}

	tmpl := &v1alpha1.WorkflowTemplate{}
	tmpl.Name = "pr-review"
	tmpl.Namespace = "harmostes"

	r, name := attemptSubjectFixture(t, wf, tmpl)
	if name == "" {
		t.Fatal("resolveAttempt returned empty name — canonical history disabled")
	}
	att := mintedAttempt(t, r, wf, name)
	obj := att.Spec.Objective
	if obj.Kind != v1alpha1.ObjectiveKindPRReview {
		t.Errorf("kind = %q, want pr-review", obj.Kind)
	}
	if obj.PrimarySubject.Object != "git.rezus.cloud/tibrez/rhesadox" {
		t.Errorf("primary subject = %+v, want git.rezus.cloud/tibrez/rhesadox", obj.PrimarySubject)
	}
	if obj.TargetedState != "b3f0479be049" {
		t.Errorf("targeted = %q, want the trigger revision", obj.TargetedState)
	}
}

func TestResolveAttempt_ForkInstanceKindAndSubject(t *testing.T) {
	wf := &v1alpha1.Workflow{}
	wf.Name = "fork-maintenance-forgejo-v17"
	wf.Namespace = "harmostes"
	wf.Spec.Source = v1alpha1.SourceSpec{Kind: "webhook"}
	wf.Spec.Config = []byte(`{"fork":"forgejo"}`)

	r, name := attemptSubjectFixture(t, wf, nil)
	if name == "" {
		t.Fatal("resolveAttempt returned empty name")
	}
	att := mintedAttempt(t, r, wf, name)
	obj := att.Spec.Objective
	if obj.Kind != v1alpha1.ObjectiveKindForkSync {
		t.Errorf("kind = %q, want fork-sync (config fork marker, #1005)", obj.Kind)
	}
	if obj.PrimarySubject.Binding != "fork" || obj.PrimarySubject.Object != "forgejo" {
		t.Errorf("primary subject = %+v, want fork/forgejo", obj.PrimarySubject)
	}
}

func TestResolveAttempt_DerivesOnResolvedCopy(t *testing.T) {
	// The raw instance carries NO derivation input: no reviewReady, no config
	// fork/repos, gate.plugin.name empty. The template carries the gate —
	// only the resolved copy can produce pr-review. This pins the
	// "derive on the merged spec" half (#1005): a raw-CR derivation would
	// mint documentation-sync here.
	wf := &v1alpha1.Workflow{}
	wf.Name = "pr-review-harmostes"
	wf.Namespace = "harmostes"
	wf.Spec.TemplateRef = "pr-review"
	wf.Spec.Source = v1alpha1.SourceSpec{Kind: "webhook"}
	// A resolvable head: a review-ready workflow with no revision now DEFERS
	// minting (#1090 — this fixture without the annotation WAS the zombie
	// shape). The annotation is not this test's subject; it just lets the
	// mint proceed so the kind assertion below can speak.
	wf.Annotations = map[string]string{v1alpha1.TriggerRevisionAnnotation: "b3f0479be049"}

	tmpl := &v1alpha1.WorkflowTemplate{}
	tmpl.Name = "pr-review"
	tmpl.Namespace = "harmostes"
	tmpl.Spec.ReviewReady = &v1alpha1.ReviewReadySpec{}

	r, name := attemptSubjectFixture(t, wf, tmpl)
	if name == "" {
		t.Fatal("resolveAttempt returned empty name")
	}
	att := mintedAttempt(t, r, wf, name)
	if att.Spec.Objective.Kind != v1alpha1.ObjectiveKindPRReview {
		t.Errorf("kind = %q, want pr-review from the template-resolved copy", att.Spec.Objective.Kind)
	}
}

func TestResolveAttempt_TemplateMissingDerivesOnRawInstance(t *testing.T) {
	// Best-effort: a dangling templateRef must not break minting — the
	// derivation falls back to the raw instance (logged, not fatal).
	wf := &v1alpha1.Workflow{}
	wf.Name = "fork-maintenance-dapr"
	wf.Namespace = "harmostes"
	wf.Spec.TemplateRef = "fork-maintenance" // absent from the fake client
	wf.Spec.Source = v1alpha1.SourceSpec{Kind: "webhook"}
	wf.Spec.Config = []byte(`{"fork":"dapr"}`)

	r, name := attemptSubjectFixture(t, wf, nil)
	if name == "" {
		t.Fatal("resolveAttempt returned empty name")
	}
	att := mintedAttempt(t, r, wf, name)
	if att.Spec.Objective.Kind != v1alpha1.ObjectiveKindForkSync {
		t.Errorf("kind = %q, want fork-sync derived from the raw instance", att.Spec.Objective.Kind)
	}
}

// TestResolveAttemptKnowledgeLabel (KS-2): the Attempt's knowledge label
// derives from the RESOLVED graph — the same copy ApplyTemplateDefaults
// builds for objective derivation. WorkflowTemplateSpec carries no Graph
// today (templates cannot encode a graph yet), so the resolved copy is the
// instance's own graph surviving the merge; the controller reading the
// copy means a future template-level graph merge labels automatically.
func TestResolveAttemptKnowledgeLabel(t *testing.T) {
	knowledgeGraph := func() *v1alpha1.GraphSpec {
		return &v1alpha1.GraphSpec{Nodes: []v1alpha1.NodeSpec{
			{ID: "import", Type: v1alpha1.NodeTypeKnowledgeWrite},
		}}
	}

	t.Run("graph with knowledge node", func(t *testing.T) {
		wf := &v1alpha1.Workflow{}
		wf.Name = "wiki-import"
		wf.Namespace = "harmostes"
		wf.Spec.Graph = knowledgeGraph()
		r, name := attemptSubjectFixture(t, wf, nil)
		att := mintedAttempt(t, r, wf, name)
		if att.Labels[v1alpha1.KnowledgeLabel] != "true" {
			t.Errorf("labels = %v, want knowledge=true", att.Labels)
		}
	})

	t.Run("graph without knowledge node", func(t *testing.T) {
		wf := &v1alpha1.Workflow{}
		wf.Name = "plain-wf"
		wf.Namespace = "harmostes"
		wf.Spec.Graph = &v1alpha1.GraphSpec{Nodes: []v1alpha1.NodeSpec{{ID: "go", Type: "plugin"}}}
		r, name := attemptSubjectFixture(t, wf, nil)
		att := mintedAttempt(t, r, wf, name)
		if _, ok := att.Labels[v1alpha1.KnowledgeLabel]; ok {
			t.Errorf("labels = %v, want no knowledge label", att.Labels)
		}
	})

	t.Run("graph survives the template merge (resolved copy decides)", func(t *testing.T) {
		wf := &v1alpha1.Workflow{}
		wf.Name = "thin-with-graph"
		wf.Namespace = "harmostes"
		wf.Spec.TemplateRef = "wiki-import"
		wf.Spec.Graph = knowledgeGraph()

		tmpl := &v1alpha1.WorkflowTemplate{}
		tmpl.Name = "wiki-import"
		tmpl.Namespace = "harmostes"

		r, name := attemptSubjectFixture(t, wf, tmpl)
		att := mintedAttempt(t, r, wf, name)
		if att.Labels[v1alpha1.KnowledgeLabel] != "true" {
			t.Errorf("labels = %v, want knowledge=true via the RESOLVED copy", att.Labels)
		}
	})
}

// #1090: a webhook reconcile that loses the annotation race (reads the
// Workflow before the webhook's revision-annotation patch lands) must NOT
// mint a literal-"head" identity for a review-ready workflow — the zombie
// class: 0-run attempts with objective "pr-review → head". Minting defers;
// the next reconcile (annotation landed) derives the true per-head identity.
func TestResolveAttempt_ReviewReadyWithoutRevisionDefers(t *testing.T) {
	wf := &v1alpha1.Workflow{}
	wf.Name = "pr-review-rhesadox"
	wf.Namespace = "harmostes"
	wf.Spec.TemplateRef = "pr-review"
	wf.Spec.Source = v1alpha1.SourceSpec{Kind: "webhook"}
	wf.Spec.ReviewReady = &v1alpha1.ReviewReadySpec{}
	// Deliberately NO TriggerRevisionAnnotation — the race state.

	r, name := attemptSubjectFixture(t, wf, nil)
	if name != "" {
		t.Fatalf("resolveAttempt minted %s for a review-ready workflow with no resolvable head — the #1090 zombie class", name)
	}
	// And nothing landed in the cluster either.
	list := &v1alpha1.AttemptList{}
	if err := r.List(context.Background(), list); err != nil {
		t.Fatalf("list attempts: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("%d attempt(s) minted despite the deferred resolve — objective(s):", len(list.Items))
	}

	// The annotation lands (the webhook patch): the same reconcile derives
	// the true identity — deferral must not lose canonical history.
	// resolveAttempt reads the PASSED workflow, so the in-memory object
	// carries the landed annotation; the fake client's copy never mattered.
	wf.Annotations = map[string]string{v1alpha1.TriggerRevisionAnnotation: "4d9a2496a111"}
	name = r.resolveAttempt(context.Background(), wf)
	if name == "" {
		t.Fatal("resolveAttempt still deferring after the revision annotation landed")
	}
	att := mintedAttempt(t, r, wf, name)
	if att.Spec.Objective.TargetedState != "4d9a2496a111" {
		t.Errorf("targeted = %q, want the landed webhook revision", att.Spec.Objective.TargetedState)
	}
}
