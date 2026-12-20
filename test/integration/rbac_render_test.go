//go:build integration

package integration

// The rendered-RBAC gate (PR #427 review, R2a): the UI's cluster-facing
// claims — ClusterRole get-only and resourceName-narrowed, workflows without
// lifecycle verbs, no secrets/externalsecrets rules, bindings pointing at
// the SA the pod actually runs as — are pinned here against the committed
// golden render. A typo'd resourceNames or a drifted roleRef now fails CI
// instead of surfacing in prod as an indistinguishable 500 on /api/schema.
//
// The golden is byte-pinned by the chart job, so parsing it here is testing
// exactly what a cluster would receive from `helm template`.
//
// Assertions are written to be ABLE to fail (round-4 review): verbs and
// resources match by membership (never index [0]), write verbs are banned
// across EVERY harmostes.dev rule (a future rule cannot silently carry
// them), and roleRef/subject identity including namespaces is asserted.

import (
	"os"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

const goldenPath = "../../chart/ci/golden/full.yaml"

// writeVerbs are the verbs that must never appear outside the one workflows
// create rule the write path justifies.
var writeVerbs = map[string]bool{"create": true, "update": true, "patch": true, "delete": true, "deletecollection": true}

type goldenResource struct {
	Kind     string         `json:"kind"`
	Metadata map[string]any `json:"metadata"`
	// Spec is decoded for non-RBAC golden assertions (e.g. #525's UI
	// scrape-annotation pin); RBAC tests read Rules/RoleRef/Subjects.
	Spec     map[string]any   `json:"spec,omitempty"`
	Rules    []map[string]any `json:"rules,omitempty"`
	RoleRef  map[string]any   `json:"roleRef,omitempty"`
	Subjects []map[string]any `json:"subjects,omitempty"`
}

func loadGoldenResources(t *testing.T) []goldenResource {
	t.Helper()
	raw, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden render: %v", err)
	}
	var out []goldenResource
	for _, doc := range strings.Split(string(raw), "\n---") {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}
		var r goldenResource
		if err := sigsyaml.Unmarshal([]byte(doc), &r); err != nil {
			t.Fatalf("parse golden doc: %v", err)
		}
		if r.Kind != "" {
			out = append(out, r)
		}
	}
	return out
}

// findGoldenPrefix locates the first golden resource whose name starts with
// prefix — for release-unique names (#549: namespace-suffixed cluster RBAC).
func findGoldenPrefix(t *testing.T, kind, prefix string) goldenResource {
	t.Helper()
	for _, r := range loadGoldenResources(t) {
		name, _ := r.Metadata["name"].(string)
		if r.Kind == kind && strings.HasPrefix(name, prefix) {
			return r
		}
	}
	t.Fatalf("golden render has no %s/%s*", kind, prefix)
	return goldenResource{}
}

func findGolden(t *testing.T, kind, name string) goldenResource {
	t.Helper()
	for _, r := range loadGoldenResources(t) {
		if r.Kind == kind && r.Metadata["name"] == name {
			return r
		}
	}
	t.Fatalf("golden render has no %s/%s", kind, name)
	return goldenResource{}
}

func stringsOf(v any) []string {
	raw, _ := v.([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestGoldenUIRBAC(t *testing.T) {
	// ClusterRole: exactly one rule — get on the two harmostes CRDs, narrowed
	// by resourceNames. Nothing cluster-scoped beyond that. The name is
	// release-unique (namespace-suffixed): dev and prod share one cluster and
	// identically-named cluster-scoped objects fight over subjects (#549).
	cr := findGoldenPrefix(t, "ClusterRole", "harmostes-ui-crd-reader-")
	crName, _ := cr.Metadata["name"].(string)
	if !strings.Contains(crName, "harmostes-ui-crd-reader-") {
		t.Fatalf("ClusterRole name = %v, want the namespace-suffixed reader", crName)
	}
	if len(cr.Rules) != 1 {
		t.Fatalf("ClusterRole rules = %d, want exactly 1", len(cr.Rules))
	}
	rule := cr.Rules[0]
	if got := stringsOf(rule["apiGroups"]); !contains(got, "apiextensions.k8s.io") {
		t.Errorf("ClusterRole apiGroups = %v, want apiextensions.k8s.io", got)
	}
	if got := stringsOf(rule["verbs"]); len(got) != 1 || got[0] != "get" {
		t.Errorf("ClusterRole verbs = %v, want [get] only", got)
	}
	if got := stringsOf(rule["resourceNames"]); !contains(got, v1alpha1.WorkflowCRDName) || !contains(got, v1alpha1.WorkflowTemplateCRDName) {
		t.Errorf("ClusterRole resourceNames = %v, want %s + %s", got, v1alpha1.WorkflowCRDName, v1alpha1.WorkflowTemplateCRDName)
	}

	// Role: membership-based. Every harmostes.dev rule must be read-only
	// EXCEPT the workflows rule, whose write verbs are exactly the lifecycle
	// surface (#418: create + update/patch for the arm/pause toggle and the
	// manual wake, delete for instance removal); secrets and
	// externalsecrets must not appear anywhere. Verbs are granted only when a
	// route needs them — deletecollection stays out (no bulk route exists),
	// and any NEW write verb must arrive in the PR that ships its route.
	role := findGolden(t, "Role", "harmostes-ui")
	if ns, ok := role.Metadata["namespace"]; !ok || ns != "harmostes-ci" {
		t.Errorf("Role namespace = %v, want harmostes-ci (the golden values' namespace)", ns)
	}
	workflowsRuleFound := false
	for i, r := range role.Rules {
		groups := stringsOf(r["apiGroups"])
		resources := stringsOf(r["resources"])
		verbs := stringsOf(r["verbs"])
		if !contains(groups, "harmostes.dev") {
			continue
		}
		for _, res := range resources {
			if res == "secrets" {
				t.Errorf("rule %d grants secrets — the token manager is gone (#291)", i)
			}
			if res == "externalsecrets" {
				t.Errorf("rule %d grants externalsecrets — dead privilege since ADR-0011", i)
			}
			if res == "pipelines" {
				t.Errorf("rule %d grants pipelines — the canvas was dismantled AND the resource with it (no CRD, no type)", i)
			}
		}
		if contains(verbs, "watch") {
			t.Errorf("rule %d (resources %v) grants watch — the UI uses a direct non-cached client and never calls Watch", i, resources)
		}
		for _, v := range verbs {
			if !writeVerbs[v] {
				continue
			}
			isWorkflowLifecycle := contains(resources, "workflows") &&
				(v == "create" || v == "update" || v == "patch" || v == "delete")
			// The cluster-native template write path (ADR-0012 amendments
			// 2026-12-16, #1115/#1112): create + update on
			// workflowtemplates are the ONLY template write verbs — the
			// handlers refuse repo-delivered CRs (Flux-owned) before any API
			// call. Delete/patch are never granted.
			isTemplateSave := contains(resources, "workflowtemplates") && (v == "update" || v == "create")
			if !isWorkflowLifecycle && !isTemplateSave {
				t.Errorf("rule %d (resources %v) carries write verb %q — write verbs are granted only to the workflows lifecycle set (create/update/patch/delete) and the cluster-native template save (update)", i, resources, v)
			}
		}
		if contains(resources, "workflows") {
			workflowsRuleFound = true
			for _, forbidden := range []string{"deletecollection"} {
				if contains(verbs, forbidden) {
					t.Errorf("workflows verb %q granted — no bulk route exists; verbs are granted only when a route needs them", forbidden)
				}
			}
			for _, want := range []string{"get", "list", "create", "update", "patch", "delete"} {
				if !contains(verbs, want) {
					t.Errorf("workflows verbs %v missing %q", verbs, want)
				}
			}
		}
	}
	if !workflowsRuleFound {
		t.Fatal("golden Role has no workflows rule")
	}

	// Template write shape (ADR-0012 amendments 2026-12-16, #1115/#1112):
	// the cluster-native authoring path grants exactly get/list/create/update
	// on workflowtemplates. create is the new-file Save route (#1112) and
	// update is the existing-template Save route (#1115); both handlers
	// refuse repo-delivered CRs before any API call. delete/patch are never
	// granted (verbs are granted only when a route needs them).
	templateRuleFound := false
	for i, r := range role.Rules {
		if !contains(stringsOf(r["apiGroups"]), "harmostes.dev") || !contains(stringsOf(r["resources"]), "workflowtemplates") {
			continue
		}
		templateRuleFound = true
		verbs := stringsOf(r["verbs"])
		for _, want := range []string{"get", "list", "create", "update"} {
			if !contains(verbs, want) {
				t.Errorf("UI Role rule %d (workflowtemplates) missing %q — the cluster-native authoring path needs get/list/create/update", i, want)
			}
		}
		for _, v := range verbs {
			if v == "delete" || v == "deletecollection" || v == "patch" {
				t.Errorf("UI Role rule %d grants %q on workflowtemplates — only create+update are granted (cluster-native authoring); delete/patch stay out", i, v)
			}
		}
	}
	if !templateRuleFound {
		t.Fatal("UI Role has no workflowtemplates rule")
	}

	// The controller's history recorder (#420) is the ONE justified writer
	// on workflowtemplates: when Flux delivers a spec change it appends the
	// revision window to the CR's annotation. Its verbs must be exactly
	// get/list/watch (the worker's read set) + update/patch (the recorder) —
	// anything wider (delete!) is drift. The controller Role is rendered in
	// the same namespace; find it by its harmostes.dev rules.
	ctrlRole := findGolden(t, "Role", "harmostes-controller")
	recorderRuleFound := false
	for i, r := range ctrlRole.Rules {
		if !contains(stringsOf(r["apiGroups"]), "harmostes.dev") || !contains(stringsOf(r["resources"]), "workflowtemplates") {
			continue
		}
		recorderRuleFound = true
		verbs := stringsOf(r["verbs"])
		for _, want := range []string{"get", "list", "watch", "update", "patch"} {
			if !contains(verbs, want) {
				t.Errorf("controller Role rule %d (workflowtemplates) missing %q — the history recorder needs read + annotation update", i, want)
			}
		}
		for _, v := range verbs {
			if v == "delete" || v == "deletecollection" || v == "create" {
				t.Errorf("controller Role rule %d grants %q on workflowtemplates — the recorder only annotates; it never creates or deletes templates", i, v)
			}
		}
	}
	if !recorderRuleFound {
		t.Fatal("controller Role has no workflowtemplates rule")
	}

	// Bindings: both point their rules at the SA the ui pod runs as, in the
	// rendered namespace, with roleRefs naming the rendered roles.
	rb := findGolden(t, "RoleBinding", "harmostes-ui")
	if got, _ := rb.RoleRef["name"].(string); got != "harmostes-ui" {
		t.Errorf("RoleBinding roleRef.name = %q, want harmostes-ui", got)
	}
	if got, _ := rb.RoleRef["kind"].(string); got != "Role" {
		t.Errorf("RoleBinding roleRef.kind = %q, want Role", got)
	}
	crb := findGoldenPrefix(t, "ClusterRoleBinding", "harmostes-ui-crd-reader-")
	if got, _ := crb.RoleRef["name"].(string); got != crName {
		t.Errorf("ClusterRoleBinding roleRef.name = %q, want %v (the namespaced CRD reader)", got, crName)
	}
	for kind, b := range map[string]goldenResource{"RoleBinding": rb, "ClusterRoleBinding": crb} {
		if len(b.Subjects) != 1 {
			t.Fatalf("%s subjects = %v, want exactly the ui SA", kind, b.Subjects)
		}
		if b.Subjects[0]["kind"] != "ServiceAccount" || b.Subjects[0]["name"] != "harmostes-ui" {
			t.Errorf("%s subject = %v, want ServiceAccount/harmostes-ui", kind, b.Subjects[0])
		}
		if b.Subjects[0]["namespace"] != "harmostes-ci" {
			t.Errorf("%s subject namespace = %v, want harmostes-ci", kind, b.Subjects[0]["namespace"])
		}
	}
}

// The cancel-on-supersede knob (#408 item 8): the rendered worker-pool env
// must carry HARMOSTES_CANCEL_ON_SUPERSEDE BY NAME with the default-on
// value — matched by entry name (never by position), so a helm-side rename
// or a value flip cannot ship silently. The accepted-value grammar is
// pinned on the parse side (TestDispatchConfigCancelOnSupersedeKnob,
// including the "False" case variant); the two stay in step.
func TestGoldenWorkerCancelKnob(t *testing.T) {
	type envEntry struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	type container struct {
		Name string     `json:"name"`
		Env  []envEntry `json:"env"`
	}
	type deployment struct {
		Kind     string         `json:"kind"`
		Metadata map[string]any `json:"metadata"`
		Spec     struct {
			Template struct {
				Spec struct {
					Containers []container `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	var pool *deployment
	for _, doc := range strings.Split(string(mustReadGolden(t)), "\n---") {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}
		var d deployment
		if err := sigsyaml.Unmarshal([]byte(doc), &d); err != nil {
			t.Fatalf("parse golden doc: %v", err)
		}
		if d.Kind == "Deployment" {
			name, _ := d.Metadata["name"].(string)
			if strings.Contains(name, "worker-pool") {
				pool = &d
				break
			}
		}
	}
	if pool == nil {
		t.Fatal("golden render has no worker-pool Deployment")
	}
	for _, c := range pool.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.Name == "HARMOSTES_CANCEL_ON_SUPERSEDE" {
				if e.Value != "true" {
					t.Errorf("rendered %s = %q, want \"true\" (default-on; the False case-variant grammar is pinned in the parse test)", e.Name, e.Value)
				}
				return
			}
		}
	}
	t.Error("worker-pool render carries no HARMOSTES_CANCEL_ON_SUPERSEDE env entry — the knob is unnamed in the contract")
}

func mustReadGolden(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden render: %v", err)
	}
	return raw
}

// TestUIViewerRoleIsReleaseUnique pins the #549-class fix for the review
// view (live collision 2026-12-13): the viewer Role+Binding render into the
// VIEWED namespace, which preview environments SHARE — identically-named
// objects there are adopted by whichever preview's HelmRelease applied last
// (helm annotations carry the release namespace), the loser loses the wall,
// and the winner's GC deletes the shared pair outright. The names therefore
// carry the RELEASE namespace suffix, exactly like the #549 crd-reader
// ClusterRole. Rendered live (not golden): the golden values leave
// ui.viewNamespace unset, so the viewer block only exists under a
// preview-shaped render.
func TestUIViewerRoleIsReleaseUnique(t *testing.T) {
	out := renderNS(t,
		"--set", "ui.viewNamespace=harmostes-review",
		"--set", "ui.readOnly=true",
		"--set", "ui.readOnlyAs=tibrez",
	)
	objs := parseDocs(t, out)

	var role, binding map[string]interface{}
	for _, o := range objs {
		meta, _ := o["metadata"].(map[string]interface{})
		if meta == nil {
			continue // split artifact doc (no metadata)
		}
		name, _ := meta["name"].(string)
		switch o["kind"] {
		case "Role":
			if strings.HasPrefix(name, "harmostes-ui-viewer") {
				role = o
			}
		case "RoleBinding":
			if strings.HasPrefix(name, "harmostes-ui-viewer") {
				binding = o
			}
		}
		if o["kind"] == "Role" || o["kind"] == "RoleBinding" {
			if name == "harmostes-ui-viewer" {
				t.Fatalf("render contains the BARE shared name %s — the preview-collision class; names must be release-unique", name)
			}
		}
	}
	if role == nil || binding == nil {
		t.Fatalf("render with ui.viewNamespace set has no viewer Role/Binding (role=%v binding=%v)", role != nil, binding != nil)
	}

	roleName, _ := role["metadata"].(map[string]interface{})["name"].(string)
	bindName, _ := binding["metadata"].(map[string]interface{})["name"].(string)
	if roleName != "harmostes-ui-viewer-harmostes-ci" || bindName != roleName {
		t.Fatalf("viewer names = %q / %q, want the release-namespace-suffixed pair (namespace=harmostes-ci)", roleName, bindName)
	}
	roleNS, _ := role["metadata"].(map[string]interface{})["namespace"].(string)
	bindNS, _ := binding["metadata"].(map[string]interface{})["namespace"].(string)
	if roleNS != "harmostes-review" || bindNS != "harmostes-review" {
		t.Fatalf("viewer namespaces = %q / %q, want the VIEWED namespace harmostes-review", roleNS, bindNS)
	}

	// roleRef + subject identity: the binding must point at THIS release's
	// SA in the RELEASE namespace (not the viewed one).
	ref, _ := binding["roleRef"].(map[string]interface{})["name"].(string)
	if ref != roleName {
		t.Fatalf("roleRef = %q, want %q", ref, roleName)
	}
	subjects, _ := binding["subjects"].([]interface{})
	if len(subjects) != 1 {
		t.Fatalf("subjects = %d, want 1", len(subjects))
	}
	s, _ := subjects[0].(map[string]interface{})
	subNS, _ := s["namespace"].(string)
	if subNS != "harmostes-ci" {
		t.Fatalf("subject namespace = %q, want the RELEASE namespace harmostes-ci", subNS)
	}

	// Read-only posture survives the rename: no write verb anywhere in the
	// viewer Role's harmostes.dev rules.
	rules, _ := role["rules"].([]interface{})
	for _, rr := range rules {
		r, _ := rr.(map[string]interface{})
		verbs, _ := r["verbs"].([]interface{})
		for _, v := range verbs {
			vs, _ := v.(string)
			if writeVerbs[vs] {
				t.Fatalf("viewer Role carries write verb %q — the review view must stay get/list", vs)
			}
		}
	}
}
