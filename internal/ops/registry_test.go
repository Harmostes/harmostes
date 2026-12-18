package ops

// Registry conformance — the generative gate (ADR-0025, #1012). Polarity
// matches the fork feature matrix: a resource the scheme registers
// WITHOUT a declared surface is RED. Implement the verbs, or declare the
// resource NotSurfaced with a reason (deliberate, visible, reviewable).

import (
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

// surfaceGaps is the gate as a pure function: given the scheme's
// persistable kinds, the tracked capabilities, and the NotSurfaced
// declarations, return every human-readable gap. Empty = coherent.
// Kept pure so the polarity can be covered synthetically (below) —
// the scheme-bound test then just binds the real data.
func surfaceGaps(kinds map[string]bool, caps []Capability, notSurfaced map[string]string, nonCRD map[string]string) []string {
	withCaps := map[string]bool{}
	for _, c := range caps {
		withCaps[c.Resource] = true
	}

	var gaps []string
	for kind := range kinds {
		_, declared := notSurfaced[kind]
		if !declared && !withCaps[kind] {
			gaps = append(gaps, "generative residue: scheme resource "+kind+" has NO surface — add capabilities (list/get at minimum) or declare it NotSurfaced with a reason (ADR-0025)")
		}
	}
	for r := range withCaps {
		if kinds[r] {
			continue
		}
		if _, nonCRDOK := nonCRD[r]; nonCRDOK {
			continue
		}
		gaps = append(gaps, "registry tracks "+r+" but the scheme does not register it — remove or rename (the registry tracks the API, not the reverse)")
	}
	for kind, reason := range notSurfaced {
		if withCaps[kind] {
			gaps = append(gaps, "NotSurfaced declares "+kind+" but capabilities exist for it — the surface and the declaration contradict each other; pick one (ADR-0025)")
			continue
		}
		if !kinds[kind] {
			gaps = append(gaps, "NotSurfaced declares "+kind+" but the scheme does not register it — stale declaration, remove it")
			continue
		}
		if reason == "" {
			gaps = append(gaps, "NotSurfaced declares "+kind+" without a reason — an invisible decision is not a decision; cite the reviewing PR (ADR-0025)")
		}
	}
	for r, reason := range nonCRD {
		if _, clash := notSurfaced[r]; clash {
			gaps = append(gaps, r+" is declared in BOTH nonCRDResources and NotSurfaced — the two declarations contradict each other; pick one (ADR-0025)")
			continue
		}
		if !withCaps[r] {
			gaps = append(gaps, "nonCRDResources declares "+r+" but no capability uses it — stale declaration, remove it")
			continue
		}
		if kinds[r] {
			gaps = append(gaps, "nonCRDResources declares "+r+" but the scheme registers it — the declaration is stale (the CRD landed; capabilities stand on their own now), remove it")
			continue
		}
		if reason == "" {
			gaps = append(gaps, "nonCRDResources declares "+r+" without a reason — an invisible decision is not a decision; cite the reviewing PR (ADR-0025)")
		}
	}
	return gaps
}

// TestSurfaceGapPolarity covers the gate's arms synthetically — the
// real scheme cannot present an unsurfaced resource without failing
// this very suite, so the arms are proven on fixtures (probe-proven:
// removing any check below turns this test red).
func TestSurfaceGapPolarity(t *testing.T) {
	kinds := map[string]bool{"Workflow": true, "Widget": true}
	caps := []Capability{{Resource: "Workflow", Noun: "workflow", Verb: "list"}}

	// storeCaps + "Store" are the nonCRD fixture: Store is NOT a scheme
	// kind (that is the point of the declaration), so each nonCRD case
	// carries a capability for it — a declared resource with no
	// capability fires the stale arm regardless of which violation is
	// under test, and the fixture must isolate ONE arm.
	storeCaps := append(caps, Capability{Resource: "Store", Noun: "store", Verb: "query"})
	// widgetCaps: Widget IS a scheme kind — the stale-kind fixture needs
	// a capability on it (a declared resource without one fires the stale
	// arm first, masking the violation under test).
	widgetCaps := append(caps, Capability{Resource: "Widget", Noun: "widget", Verb: "list"})
	cases := []struct {
		name      string
		caps      []Capability
		declared  map[string]string
		nonCRD    map[string]string
		wantGaps  int
		wantWords string // a gap mentioning this must exist when wantGaps > 0
	}{
		{"residue is red", caps, map[string]string{}, nil, 1, "Widget has NO surface"},
		{"declaration satisfies the gate", caps, map[string]string{"Widget": "internal machinery — reviewed in #1012"}, nil, 0, ""},
		{"reasonless declaration is red", caps, map[string]string{"Widget": ""}, nil, 1, "without a reason"},
		// Widget stays validly declared in the violation cases so exactly
		// ONE arm fires — the fixture isolates the violated arm.
		{"stale declaration is red", caps, map[string]string{"Widget": "reviewed in #1012", "Ghost": "reviewed in #1012"}, nil, 1, "stale declaration"},
		{"declared-but-capable is red", caps, map[string]string{"Workflow": "reviewed in #1012", "Widget": "reviewed in #1012"}, nil, 1, "contradict each other"},
		// nonCRD arms (KS-8): the store domain is tracked without a CRD.
		// Widget (a kind with no capability here) stays validly declared
		// so the Store fixture isolates its arm.
		{"nonCRD declaration satisfies the gate", storeCaps, map[string]string{"Widget": "internal machinery — reviewed in #1012"}, map[string]string{"Store": "filesystem state, not a CR — reviewed in #1076"}, 0, ""},
		{"nonCRD without reason is red", storeCaps, map[string]string{"Widget": "internal machinery — reviewed in #1012"}, map[string]string{"Store": ""}, 1, "without a reason"},
		{"nonCRD stale (kind landed) is red", widgetCaps, map[string]string{}, map[string]string{"Widget": "reviewed in #1076"}, 1, "the CRD landed"},
		{"nonCRD with no capability is red", caps, map[string]string{"Widget": "internal machinery — reviewed in #1012"}, map[string]string{"Ghost": "reviewed in #1076"}, 1, "stale declaration"},
		{"nonCRD + NotSurfaced clash is red", caps, map[string]string{"Widget": "reviewed in #1012"}, map[string]string{"Widget": "reviewed in #1076"}, 1, "contradict each other"},
	}
	for _, tc := range cases {
		gaps := surfaceGaps(kinds, tc.caps, tc.declared, tc.nonCRD)
		if len(gaps) != tc.wantGaps {
			t.Errorf("%s: got %d gaps, want %d (%q)", tc.name, len(gaps), tc.wantGaps, gaps)
			continue
		}
		if tc.wantGaps > 0 && !strings.Contains(gaps[0], tc.wantWords) {
			t.Errorf("%s: gap %q does not name the violated arm (%q)", tc.name, gaps[0], tc.wantWords)
		}
	}
}

// TestRegistryCoversScheme binds the gate to the real scheme and the
// real registry — the hand-in-hand contract for THIS API.
func TestRegistryCoversScheme(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	// only persistable objects are the surface (metav1's plumbing —
	// *Options, WatchEvent, Status — lands in the group too; it is not
	// a resource).
	objType := reflect.TypeOf((*client.Object)(nil)).Elem()
	schemeKinds := map[string]bool{}
	for gvk, typ := range scheme.AllKnownTypes() {
		if gvk.Group != v1alpha1.GroupName || gvk.Version != v1alpha1.Version {
			continue
		}
		implements := typ == objType || typ.Implements(objType) || reflect.PointerTo(typ).Implements(objType)
		if strings.HasSuffix(gvk.Kind, "List") || !implements {
			continue
		}
		schemeKinds[gvk.Kind] = true
	}

	for _, gap := range surfaceGaps(schemeKinds, Capabilities(), NotSurfaced, nonCRDResources) {
		t.Error(gap)
	}
}

// TestRegistryInvariants: every resource has list+get (the floor), every
// capability's MCP tool name and CLI path derive cleanly, args specs match
// the arg-count table the dispatcher relies on.
func TestRegistryInvariants(t *testing.T) {
	floor := map[string]bool{"list": true, "get": true}
	perResource := map[string][]string{}
	for _, c := range Capabilities() {
		if c.MCPTool() != c.Noun+"_"+c.Verb {
			t.Errorf("%s: MCPTool %q must be noun_verb", c.CLIPath(), c.MCPTool())
		}
		if c.CLIPath() != c.Noun+" "+c.Verb {
			t.Errorf("CLIPath drift: %q", c.CLIPath())
		}
		if c.Summary == "" {
			t.Errorf("%s: summary required (help + MCP listing render from it)", c.CLIPath())
		}
		perResource[c.Resource] = append(perResource[c.Resource], c.Verb)
	}
	for r, verbs := range perResource {
		_, nonCRDDomain := nonCRDResources[r]
		for v := range floor {
			found := false
			for _, vv := range verbs {
				if vv == v {
					found = true
				}
			}
			if !found && !nonCRDDomain {
				t.Errorf("resource %q lacks the %q floor verb (every surfaced resource lists and gets; nonCRD domains declare their own floor with a reason)", r, v)
			}
		}
	}
	if len(Nouns()) != len(perResource) {
		t.Errorf("noun count %d != resource count %d — one resource, one noun", len(Nouns()), len(perResource))
	}
}
