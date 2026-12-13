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
