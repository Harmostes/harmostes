package ui

import v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"

// Template provenance classes (ADR-0012 amendments 2026-12-16, the
// editing-arc grill): the authoring AUDIENCE of a template, derived from CR
// labels — the class is never stored as a separate field.
//
//	repo-delivered  — agentic-driven: authored as code in a template repo,
//	                  delivered by Flux. The repo is the surface agents read;
//	                  Flux owns the live CR and in-cluster edits are refused
//	                  (the next reconcile would revert them). Humans keep the
//	                  MR-bridge propose as the escape hatch.
//	cluster-native  — human-driven: authored through the UI (canvas,
//	                  inspector, raw YAML), saved as a CR write — instant,
//	                  functional immediately, revisioned by the template
//	                  history recorder. Export to a repo is the promotion step.
//	unknown         — neither a provenance label nor Flux ownership
//	                  (legacy/unlabelled CRs). No in-cluster save.
const (
	provenanceClusterNative = "cluster-native"
	provenanceRepoDelivered = "repo-delivered"
	provenanceUnknown       = "unknown"
)

// templateProvenance is the display + write-gate view of a template's class.
type templateProvenance struct {
	// Class is one of the provenance* constants above.
	Class string
	// Chip is the human label rendered on every template surface:
	// "ui-authored", "repo: <owner/repo>" (or the Flux owner when no source
	// is declared), "unmanaged".
	Chip string
	// FluxOwner names the Flux Kustomization that owns the CR (empty for
	// cluster-native/unknown). Refusal messages name it.
	FluxOwner string
}

// templateProvenanceOf derives the class from the CR's labels:
//
//  1. Flux ownership label present → repo-delivered (wins over a provenance
//     label: after export + Flux adoption the same-named CR carries BOTH,
//     and the class flip is exactly the point — the reconcile owns it now).
//  2. ProvenanceLabel == ProvenanceUI → cluster-native.
//  3. otherwise → unknown.
//
// The chip's repo text comes from the CR's declared spec.source (the
// repo-delivered templates' own source-of-truth pointer), falling back to
// the Flux owner.
func templateProvenanceOf(t *v1alpha1.WorkflowTemplate) templateProvenance {
	if t == nil {
		return templateProvenance{Class: provenanceUnknown, Chip: "unmanaged"}
	}
	if fluxOwner := t.Labels[v1alpha1.FluxKustomizationLabel]; fluxOwner != "" {
		p := templateProvenance{Class: provenanceRepoDelivered, FluxOwner: fluxOwner}
		if t.Spec.Source != nil && t.Spec.Source.Repo != "" {
			p.Chip = "repo: " + t.Spec.Source.Repo
		} else {
			p.Chip = "repo: " + fluxOwner
		}
		return p
	}
	if t.Labels[v1alpha1.ProvenanceLabel] == v1alpha1.ProvenanceUI {
		return templateProvenance{Class: provenanceClusterNative, Chip: "ui-authored"}
	}
	return templateProvenance{Class: provenanceUnknown, Chip: "unmanaged"}
}
