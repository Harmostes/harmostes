package codegraph

// snapshot_unmarshal_test.go — the Relation custom UnmarshalJSON keeps
// documented wire fields strict while preserving additive extras in Props.

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRelationUnmarshalDocumentedTypesStrict(t *testing.T) {
	// Valid: documented strings decode; unknown scalar extras ride in Props.
	var r Relation
	if err := json.Unmarshal([]byte(`{"kind":"calls","target":"ghost","target_id":"abc123","confidence":"high"}`), &r); err != nil {
		t.Fatalf("valid relation: %v", err)
	}
	if r.Kind != "calls" || r.Target != "ghost" || r.TargetID != "abc123" {
		t.Fatalf("decoded relation = %+v", r)
	}
	if r.Props["confidence"] != "high" {
		t.Fatalf("extras = %v, want confidence=high", r.Props)
	}

	// Present-but-wrong-typed documented fields must refuse: an empty
	// TargetID would otherwise be misattributed to the old wire format.
	for _, tc := range []struct {
		name, body string
	}{
		{"target_id number", `{"kind":"calls","target":"ghost","target_id":123}`},
		{"kind object", `{"kind":{"nested":1},"target_id":"abc"}`},
	} {
		var bad Relation
		err := json.Unmarshal([]byte(tc.body), &bad)
		if err == nil || !strings.Contains(err.Error(), "want string") {
			t.Errorf("%s: want typed-mismatch refusal, got %v", tc.name, err)
		}
	}

	// Explicit null stays tolerated as absent, matching the plain
	// encoding/json contract this custom unmarshal replaces.
	var withNull Relation
	if err := json.Unmarshal([]byte(`{"kind":"calls","target":null,"target_id":"abc"}`), &withNull); err != nil {
		t.Fatalf("null documented field must stay tolerated: %v", err)
	}
	if withNull.Kind != "calls" || withNull.Target != "" || withNull.TargetID != "abc" {
		t.Fatalf("null-decoded relation = %+v", withNull)
	}
}
