package graph

// CRD↔registry drift guard (KS-2): every registered node type must be a
// legal enum value on the Workflow CRD's spec.graph.nodes[].type. Forward
// direction only — enum-only types (http-call, human-gate) have no
// executor today, so the reverse direction is not (yet) an equality.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

func TestRegisteredTypesAreCRDEnumValues(t *testing.T) {
	enum, err := crdEnumTypes()
	if err != nil {
		t.Fatalf("read CRD enum: %v", err)
	}
	legal := map[string]bool{}
	for _, v := range enum {
		legal[v] = true
	}
	registered := NewDefaultRegistry(Dependencies{}).Types()
	if len(registered) == 0 {
		t.Fatal("registry is empty — the guard guards nothing")
	}
	for _, typ := range registered {
		if !legal[typ] {
			t.Errorf("registered node type %q is not a CRD enum value — the API server would reject every graph using it", typ)
		}
	}
}

// crdEnumTypes reads spec.graph.nodes.items.properties.type.enum out of the
// chart CRD the same way TestCRDFilesStrictDecode does (strict schema
// decode of the chart file, not the Go types).
func crdEnumTypes() ([]string, error) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "chart", "crds", "workflows.harmostes.dev.yaml"))
	if err != nil {
		return nil, err
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(raw, &crd); err != nil {
		return nil, err
	}
	for _, v := range crd.Spec.Versions {
		if v.Name != "v1alpha1" {
			continue
		}
		nodes := v.Schema.OpenAPIV3Schema.Properties["spec"].Properties["graph"].Properties["nodes"].Items.Schema
		enum := nodes.Properties["type"].Enum
		out := make([]string, 0, len(enum))
		for _, e := range enum {
			var s string
			if err := json.Unmarshal(e.Raw, &s); err != nil {
				return nil, err
			}
			out = append(out, s)
		}
		return out, nil
	}
	return nil, os.ErrNotExist
}

// TestObjectiveKindsAreAttemptCRDEnumValues guards the OTHER enum: the
// Attempt CRD's spec.objective.kind must list every ObjectiveKind*
// constant. KS-6 added code-graph to GraphObjectiveKinds and the Go consts
// but not to this enum — the kind derivation then produced "code-graph"
// and the API server rejected every attempt (discovered live on the first
// code-graph instance in the dev cluster). Both directions are checked:
// an enum-only value is a dead value, a constant-only value rejects
// attempts.
func TestObjectiveKindsAreAttemptCRDEnumValues(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "chart", "crds", "attempts.harmostes.dev.yaml"))
	if err != nil {
		t.Fatalf("read attempt CRD: %v", err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(raw, &crd); err != nil {
		t.Fatalf("decode attempt CRD: %v", err)
	}
	var enum []string
	for _, v := range crd.Spec.Versions {
		if v.Name != "v1alpha1" {
			continue
		}
		kind := v.Schema.OpenAPIV3Schema.Properties["spec"].Properties["objective"].Properties["kind"]
		for _, e := range kind.Enum {
			var s string
			if err := json.Unmarshal(e.Raw, &s); err != nil {
				t.Fatalf("enum value: %v", err)
			}
			enum = append(enum, s)
		}
	}
	if len(enum) == 0 {
		t.Fatal("attempt CRD has no spec.objective.kind enum — the guard guards nothing")
	}
	legal := map[string]bool{}
	for _, v := range enum {
		legal[v] = true
	}
	want := map[string]bool{}
	for _, v := range v1alpha1.ObjectiveKindValues {
		want[v] = true
		if !legal[v] {
			t.Errorf("Objective Kind %q is missing from the Attempt CRD enum — the API server rejects every attempt that derives it", v)
		}
	}
	for _, v := range enum {
		if !want[v] {
			t.Errorf("Attempt CRD enum lists %q but no ObjectiveKind* constant declares it — dead enum value", v)
		}
	}
}
