package integration

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The knowledge store volume is ONE contract with two halves in two
// templates (ADR-0028, KS-3): the harmostes-knowledge RWX claim (one
// SQLite file per Knowledge Scope, WAL mode) and the worker-pool env
// HARMOSTES_KNOWLEDGE_PVC that names it — the dispatcher mounts the claim
// into every Attempt Job ONLY through that env. Each half alone is a
// silent failure:
//   - claim without env → the PVC renders, nothing mounts it, knowledge
//     nodes fail loudly at execution (the KS-2 inert contract holds —
//     wasteful, not broken);
//   - env without claim → every Attempt Job references a non-existent
//     PVC and CANNOT SCHEDULE — the whole worker pool wedges in Pending.
//
// So the probe asserts the coupling: the env value must equal the
// rendered claim's name when enabled, and NEITHER may render when
// disabled (the inert default). Helm must be on PATH (CI installs the
// pinned version; locally /tmp/helm or any v4.2.x).
func TestKnowledgeVolumeClaimMatchesWorkerEnv(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		if _, serr := os.Stat("/tmp/helm"); serr == nil {
			helm = "/tmp/helm"
		} else {
			t.Skip("helm not on PATH (CI installs the pinned version)")
		}
	}

	render := func(t *testing.T, set string) string {
		t.Helper()
		args := []string{"template", "harmostes", "../../chart", "-f", "../../chart/ci/golden-values.yaml", "--set", "namespace=harmostes"}
		if set != "" {
			args = append(args, "--set", set)
		}
		out, err := exec.Command(helm, args...).Output()
		if err != nil {
			t.Fatalf("helm template (set %q): %v", set, err)
		}
		return string(out)
	}

	const claim = "harmostes-knowledge"

	// Enabled (the golden default): both halves render and name each other.
	on := render(t, "")
	foundClaim := false
	for _, doc := range strings.Split(on, "\n---") {
		if !strings.Contains(doc, "kind: PersistentVolumeClaim") || !strings.Contains(doc, "name: "+claim) {
			continue
		}
		foundClaim = true
		for _, want := range []string{"ReadWriteMany", `storageClassName: "golden-test-sc"`, `storage: "7Gi"`} {
			if !strings.Contains(doc, want) {
				t.Errorf("knowledge claim rendered without %q — the RWX + decided-class + size shape is the contract (ADR-0028: Attempt Jobs schedule across nodes; an RWO class crash-mounts everywhere but the claim's node)", want)
			}
		}
	}
	if !foundClaim {
		t.Fatalf("knowledge enabled: no %s PVC in render", claim)
	}
	// The env half, same render: the entry must carry the decided value —
	// the dispatcher mounts the claim only through this env. Exact-line
	// match: a substring check would pass `harmostes-knowledge-typo`.
	i := strings.Index(on, "name: HARMOSTES_KNOWLEDGE_PVC")
	if i < 0 {
		t.Fatalf("knowledge enabled: worker-pool env HARMOSTES_KNOWLEDGE_PVC missing — the dispatcher would never mount the claim (silent half)")
	}
	named := false
	for _, line := range strings.Split(on[i:], "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "name:") && !strings.Contains(line, "HARMOSTES_KNOWLEDGE_PVC") {
			break // next env entry — the value line never appeared
		}
		if strings.TrimSpace(line) == `value: "`+claim+`"` {
			named = true
			break
		}
	}
	if !named {
		t.Errorf("worker-pool env HARMOSTES_KNOWLEDGE_PVC does not name the rendered claim %s (exact value) — env without claim wedges every Attempt Job in Pending", claim)
	}

	// Disabled (the inert default): neither half renders.
	off := render(t, "worker.knowledge.enabled=false")
	if strings.Contains(off, claim) {
		t.Errorf("knowledge disabled: 'harmostes-knowledge' rendered anyway — the inert default must render neither claim nor env (byte-identical Attempt Jobs)")
	}
}
