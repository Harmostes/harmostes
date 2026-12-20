package ui

import (
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

// Base Revision splice engine (#1113): proposalSplice is the ONE path every
// resolution rides — normal/Force pass the CURRENT file's spec (the proposed
// document wins), Re-apply passes the editor's BASE document (the user's
// path-addressed edits are applied onto the new file, so upstream changes to
// untouched paths survive). These pin the three answers without HTTP: the
// handler's conflict detection + 409 shape lives in the component tier.

// spliceFixtureFile plays the template repo's template.yaml (document
// mode): the committed document the splice engine edits.
const spliceFixtureFile = `# The PR review template — this file is the template's home.
apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: pr-review
spec:
  description: PR review
  source:
    forge: github
    repo: golden-owner/golden-repo
    path: template.yaml
  agent:
    model: mistral-small-latest
  reviewReady:
    label: needs-review
`

const spliceBaseFile = `# The PR review template — this file is the template's home.
apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: pr-review
spec:
  description: PR review
  agent:
    model: mistral-small-latest
`

// spliceDocSpec parses a template document's spec through the typed shape.
func spliceDocSpec(t *testing.T, doc string) (v1alpha1.WorkflowTemplateSpec, string) {
	t.Helper()
	var d templateDocument
	if err := sigsyaml.Unmarshal([]byte(doc), &d); err != nil {
		t.Fatalf("decode document: %v", err)
	}
	return d.Spec, d.Spec.Description
}

// TestProposalSplice_ReapplyPreservesUpstreamUntouchedPaths: the user edited
// model only; upstream changed description. Re-apply diffs BASE → proposed
// (model only) and applies those patches onto the CURRENT file — the
// upstream description survives verbatim, comments intact.
func TestProposalSplice_ReapplyPreservesUpstreamUntouchedPaths(t *testing.T) {
	baseSpec, _ := spliceDocSpec(t, spliceFixtureFile)
	upstreamCurrent := strings.Replace(spliceFixtureFile, "description: PR review", "description: PR review UPSTREAM", 1)
	proposed := baseSpec
	proposed.Agent.Model = "llama3:8b"

	updated, patches, err := proposalSplice(upstreamCurrent, []string{"spec"}, baseSpec, proposed)
	if err != nil {
		t.Fatalf("reapply splice: %v", err)
	}
	if len(patches) != 1 || strings.Join(patches[0].path, ".") != "agent.model" {
		t.Fatalf("reapply patches = %+v, want exactly agent.model", patches)
	}
	if !strings.Contains(updated, "model: llama3:8b") || strings.Contains(updated, "mistral-small-latest") {
		t.Errorf("reapply did not apply the user's model edit:\n%s", updated)
	}
	if !strings.Contains(updated, "description: PR review UPSTREAM") {
		t.Errorf("reapply lost the upstream change to an untouched path:\n%s", updated)
	}
	if !strings.Contains(updated, "# The PR review template") {
		t.Error("reapply lost the file's comment")
	}
}

// TestProposalSplice_ForceAppliesWholeDocument: Force diffs the CURRENT file's
// spec → proposed document — the user's whole document wins and silently
// overwrites the upstream description (the accepted cost of Force).
func TestProposalSplice_ForceAppliesWholeDocument(t *testing.T) {
	baseSpec, _ := spliceDocSpec(t, spliceFixtureFile)
	proposed := baseSpec
	proposed.Agent.Model = "llama3:8b"
	upstreamCurrent := strings.Replace(spliceFixtureFile, "description: PR review", "description: PR review UPSTREAM", 1)
	currentSpec, _ := spliceDocSpec(t, upstreamCurrent)

	updated, patches, err := proposalSplice(upstreamCurrent, []string{"spec"}, currentSpec, proposed)
	if err != nil {
		t.Fatalf("force splice: %v", err)
	}
	if len(patches) == 0 {
		t.Fatal("force produced no patches")
	}
	if !strings.Contains(updated, "model: llama3:8b") {
		t.Errorf("force did not apply the proposed model:\n%s", updated)
	}
	if strings.Contains(updated, "UPSTREAM") || !strings.Contains(updated, "description: PR review\n") {
		t.Errorf("force must overwrite with the proposed document (the silent merge it accepts):\n%s", updated)
	}
}

// TestProposalSplice_NoConflictByteIdenticalToToday: when nothing moved
// (base == current), the splice output is byte-identical to the pre-#1113
// engine (specDiff(current, proposed) + applySpecPatches) — for both the
// normal/Force base and the Re-apply base.
func TestProposalSplice_NoConflictByteIdenticalToToday(t *testing.T) {
	currentSpec, _ := spliceDocSpec(t, spliceFixtureFile)
	proposed := currentSpec
	proposed.Agent.Model = "llama3:8b"
	proposed.Description = "PR review (edited)"

	today := func() string {
		patches := specDiff(currentSpec, proposed)
		updated, err := applySpecPatches(spliceFixtureFile, []string{"spec"}, patches)
		if err != nil {
			t.Fatalf("today splice: %v", err)
		}
		return updated
	}()

	for name, base := range map[string]v1alpha1.WorkflowTemplateSpec{
		"normal/force base (current)": currentSpec,
		"reapply base (document)":     currentSpec,
	} {
		updated, patches, err := proposalSplice(spliceFixtureFile, []string{"spec"}, base, proposed)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(patches) == 0 {
			t.Fatalf("%s: no patches", name)
		}
		if updated != today {
			t.Errorf("%s: splice is not byte-identical to today's engine\n--- today\n%s\n--- now\n%s", name, today, updated)
		}
	}
}

// TestProposalSplice_EmptyPatchSetIsTheNoOp: an unchanged document yields
// zero patches and no updated text — the handler's identical-document 400.
func TestProposalSplice_EmptyPatchSetIsTheNoOp(t *testing.T) {
	spec, _ := spliceDocSpec(t, spliceFixtureFile)
	updated, patches, err := proposalSplice(spliceFixtureFile, []string{"spec"}, spec, spec)
	if err != nil {
		t.Fatalf("splice: %v", err)
	}
	if len(patches) != 0 || updated != "" {
		t.Fatalf("identical document: patches=%d updated=%q, want none", len(patches), updated)
	}
}
