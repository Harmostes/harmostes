package ui

import (
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/graph"
)

// The surgical values edit is the bridge's heart: everything except the one
// template key must survive byte-for-byte in spirit — comments, ordering,
// quoting, and unrelated templates included. A reformat-the-world edit
// would bury every review diff (and betray the "structured edits, never
// text diffs" principle at the file level).

const fixtureValuesFile = `# Chart values — the archetype registry the UI discovers.
# Change a template here, release the chart, Flux reconciles.
namespace: harmostes

image:
  controller: ghcr.io/tibrezus/harmostes-controller:0.6.0   # padded inline comment
  worker: ghcr.io/tibrezus/harmostes-worker:0.4.2
controller:
  resources:
    requests: { cpu: 100m, memory: 128Mi }

workflowTemplates:
  # Documentation sync — carefully worded comment that must survive.
  wiki-lint:
    description: Documentation sync
    deploy:
      plugin:
        name: git-push
  # PR review (speed-primary role, user directive 2026-09-08).
  # ROLLED BACK 01:5x — diagnosed: mtplx speed STALLS on long contexts.
  pr-review:
    description: PR review
    agent:
      # speed-primary: chosen after the mtplx stall diagnosis (#420)
      model: mistral-small-latest
      maxFixes: 1   # keep low — review latency SLO
      gate:
        plugin:
          name: pr-review   # verdict poster
  fork-maintenance:
    description: Fork sync
    agent:
      skill: /skills/fork/SKILL.md

tasks:
  arch-sync.txt: |
    You are working in a wiki repository (your current directory).

    These are DETERMINISTIC. Do NOT modify them.

      cat raw/arch/<project>/rig.json

    ## Step 5: Commit

      git add -A && git commit -m 'docs(arch-sync): <project>'
`

// TestSpliceTemplateIntoValues_ReplacesOnlyTheTarget pins the byte-range
// guarantee: everything OUTSIDE the edited entry survives VERBATIM — blank
// lines, padded inline comments, flow mappings, and block scalars included
// (a yaml.v3 tree re-marshal is lossy for all of these; caught live on
// harmostes-dev where the first proposal reformatted the whole file).
// entryLinesOf locates one template entry's line span in a values file
// (test helper: the guard asserts changed lines fall INSIDE the span).
func entryLinesOf(t *testing.T, raw, key string) (int, int) {
	t.Helper()
	lines := strings.Split(raw, "\n")
	start, end := -1, len(lines)
	for i, l := range lines {
		if start < 0 && strings.HasPrefix(l, "  "+key+":") {
			start = i
			continue
		}
		if start >= 0 && strings.TrimSpace(l) != "" && strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   ") {
			end = i // the next sibling entry at the mapping's own indent
			break
		}
	}
	if start < 0 {
		t.Fatalf("entry %q not found in fixture", key)
	}
	return start, end
}

// TestSpecPatches_ReplacesOnlyTheTarget pins the patch guarantee: the
// lines that change are exactly the patched entry's — header comments,
// sibling templates, padded inline comments, flow mappings and block
// scalars survive byte-for-byte (a tree re-marshal is lossy for all of
// these; caught live on harmostes-dev, #420).
func TestSpecPatches_ReplacesOnlyTheTarget(t *testing.T) {
	current, err := currentValuesSpec(fixtureValuesFile, "workflowTemplates", "pr-review")
	if err != nil {
		t.Fatalf("extract current: %v", err)
	}
	proposed := current
	proposed.Description = "PR review (edited)"
	patches := specDiff(current, proposed)
	if len(patches) != 1 || patches[0].path[0] != "description" {
		t.Fatalf("diff = %+v, want exactly the description path", patches)
	}
	updated, err := applySpecPatches(fixtureValuesFile, []string{"workflowTemplates", "pr-review"}, patches)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, want := range []string{
		"# Chart values — the archetype registry the UI discovers.",
		"ghcr.io/tibrezus/harmostes-controller:0.6.0   # padded inline comment",
		"requests: { cpu: 100m, memory: 128Mi }",
		"Documentation sync",
		"# ROLLED BACK 01:5x — diagnosed: mtplx speed STALLS on long contexts.",
		"Fork sync",
		"git add -A && git commit -m 'docs(arch-sync): <project>'",
		"PR review (edited)",
	} {
		if !strings.Contains(updated, want) {
			t.Errorf("content lost:\n%q\nnot in:\n%s", want, updated)
		}
	}
	// The untouched neighbouring entries are byte-identical.
	_, wlEnd := entryLinesOf(t, fixtureValuesFile, "wiki-lint")
	fmStart, _ := entryLinesOf(t, fixtureValuesFile, "fork-maintenance")
	orig := strings.Split(fixtureValuesFile, "\n")
	newLines := strings.Split(updated, "\n")
	if strings.Join(orig[:wlEnd], "\n") != strings.Join(newLines[:wlEnd], "\n") {
		t.Error("lines before the edited entry changed")
	}
	if strings.Join(orig[fmStart:], "\n") != strings.Join(newLines[fmStart:], "\n") {
		t.Error("lines after the edited entry changed")
	}
}

// TestSpecPatches_MinimalDiff is THE #1077 guard: a one-field edit changes
// exactly one line, inside the edited entry — the whole-spec rewrite's
// reorder noise (live on templates#3) cannot come back silently.
func TestSpecPatches_MinimalDiff(t *testing.T) {
	current, err := currentValuesSpec(fixtureValuesFile, "workflowTemplates", "pr-review")
	if err != nil {
		t.Fatalf("extract current: %v", err)
	}
	proposed := current
	proposed.Agent.MaxFixes = 3
	updated, err := applySpecPatches(fixtureValuesFile, []string{"workflowTemplates", "pr-review"},
		specDiff(current, proposed))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	start, end := entryLinesOf(t, fixtureValuesFile, "pr-review")
	forkStart, _ := entryLinesOf(t, fixtureValuesFile, "fork-maintenance")
	_ = end
	orig, got := strings.Split(fixtureValuesFile, "\n"), strings.Split(updated, "\n")
	if len(orig) != len(got) {
		t.Fatalf("line count changed: %d → %d (a minimal patch never reflows the file)", len(orig), len(got))
	}
	changed := []int{}
	for i := range orig {
		if orig[i] != got[i] {
			changed = append(changed, i)
		}
	}
	if len(changed) != 1 {
		t.Fatalf("a one-field edit changed %d lines (%v), want exactly 1:\n%s", len(changed), changed, updated)
	}
	if changed[0] < start || changed[0] >= forkStart {
		t.Errorf("changed line %d is outside the pr-review entry [%d,%d)", changed[0], start, forkStart)
	}
	if !strings.Contains(got[changed[0]], "maxFixes: 3") {
		t.Errorf("the changed line is not the maxFixes line: %q", got[changed[0]])
	}
}

// TestSpecPatches_PreserveEntryComments: comments are KEY-scoped — an
// entry's internal commentary and its line comments ride value changes.
func TestSpecPatches_PreserveEntryComments(t *testing.T) {
	current, err := currentValuesSpec(fixtureValuesFile, "workflowTemplates", "pr-review")
	if err != nil {
		t.Fatalf("extract current: %v", err)
	}
	proposed := current
	proposed.Agent.Model = "litellm/strata/anthropic/q2_0"
	updated, err := applySpecPatches(fixtureValuesFile, []string{"workflowTemplates", "pr-review"},
		specDiff(current, proposed))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, want := range []string{
		"# speed-primary: chosen after the mtplx stall diagnosis (#420)",
		"# keep low — review latency SLO",
		"# verdict poster",
	} {
		if n := strings.Count(updated, want); n != 1 {
			t.Errorf("comment %q appears %d times, want exactly 1:\n%s", want, n, updated)
		}
	}
	if !strings.Contains(updated, "q2_0") {
		t.Error("the proposed model did not land")
	}
}

// TestSpecPatches_NoOpIsAnEmptyPatchSet: the semantic no-op refusal is the
// empty patch set — a formatting-only document produces zero patches.
func TestSpecPatches_NoOpIsAnEmptyPatchSet(t *testing.T) {
	current, err := currentValuesSpec(fixtureValuesFile, "workflowTemplates", "pr-review")
	if err != nil {
		t.Fatalf("extract current: %v", err)
	}
	if patches := specDiff(current, current); len(patches) != 0 {
		t.Fatalf("identical specs produced %d patches", len(patches))
	}
}

// TestSpecPatches_DeliberateEmptyMarkerSurvives: `model: ""` in a file is
// an intentional marker (the monorepo files carry it). Normalization
// drops empty strings, so no patch ever fires on it — the line survives
// untouched (the whole-splice rewrite used to erase it).
func TestSpecPatches_DeliberateEmptyMarkerSurvives(t *testing.T) {
	raw := `apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: pr-review
spec:
  agent:
    model: ""
    skill: /skills/pr-review/SKILL.md
`
	var current templateDocument
	if err := sigsyaml.Unmarshal([]byte(raw), &current); err != nil {
		t.Fatalf("decode: %v", err)
	}
	proposed := current.Spec
	patches := specDiff(current.Spec, proposed)
	if len(patches) != 0 {
		t.Fatalf("the empty marker produced patches (%+v) — it would be erased", patches)
	}
	updated, err := applySpecPatches(raw, []string{"spec"}, patches)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !strings.Contains(updated, `model: ""`) {
		t.Error("the deliberate empty marker was touched")
	}
}

// TestSpecPatches_AppendRemoveReplace covers the structural shapes: a new
// field appends at the mapping's end (in the file's own indent), a removed
// field's span (and its comment) disappear, and a scalar→map replacement
// swaps one line for a block.
func TestSpecPatches_AppendRemoveReplace(t *testing.T) {
	raw := `apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: t
spec:
  description: old
  # the agent block
  agent:
    model: m # inline
  deploy:
    plugin:
      name: noop
`
	var current templateDocument
	if err := sigsyaml.Unmarshal([]byte(raw), &current); err != nil {
		t.Fatalf("decode: %v", err)
	}
	proposed := current.Spec
	proposed.Description = "new"
	proposed.Prepare = v1alpha1.PrepareSpec{Plugin: v1alpha1.PluginRef{Name: "workspace"}} // append
	proposed.Deploy = v1alpha1.DeploySpec{}                                                // remove
	proposed.Agent.Model = ""                                                              // remove (inline comment goes with it)
	updated, err := applySpecPatches(raw, []string{"spec"}, specDiff(current.Spec, proposed))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !strings.Contains(updated, "description: new") || strings.Contains(updated, "description: old") {
		t.Errorf("description not replaced:\n%s", updated)
	}
	if strings.Contains(updated, "deploy") || strings.Contains(updated, "noop") {
		t.Errorf("removed deploy survived:\n%s", updated)
	}
	if strings.Contains(updated, "model: m") || strings.Contains(updated, "# inline") {
		t.Errorf("removed model (and its line comment) survived:\n%s", updated)
	}
	if !strings.Contains(updated, "# the agent block") {
		t.Error("the agent key's head comment was dropped")
	}
	if !strings.Contains(updated, "name: workspace") {
		t.Errorf("the appended prepare block did not land:\n%s", updated)
	}
	var after templateDocument
	if err := sigsyaml.Unmarshal([]byte(updated), &after); err != nil {
		t.Fatalf("patched file no longer decodes: %v\n%s", err, updated)
	}
	if after.Spec.Prepare.Plugin.Name != "workspace" || after.Spec.Deploy.Plugin.Name != "" {
		t.Fatalf("patched document drifted: %+v", after)
	}
}

// TestSpecPatches_SiblingPathsAreDistinct pins the slice-aliasing class:
// sibling leaves at the same level must emit DISTINCT patch paths — a
// shared backing array collapsed five plugin leaves onto "...timeout"
// (each patch then re-wrote the same entry; the rest vanished).
func TestSpecPatches_SiblingPathsAreDistinct(t *testing.T) {
	var current v1alpha1.WorkflowTemplateSpec
	current.Agent.Gate.Plugin.Name = "pr-review"
	var proposed v1alpha1.WorkflowTemplateSpec
	proposed.Agent.Gate.Plugin.Name = "probe.name"
	proposed.Agent.Gate.Plugin.ConfigMap = "probe.configMap"
	proposed.Agent.Gate.Plugin.Image = "probe.image"
	patches := specDiff(current, proposed)
	seen := map[string]bool{}
	for _, p := range patches {
		key := strings.Join(p.path, ".")
		if seen[key] {
			t.Fatalf("duplicate patch path %q — sibling paths aliased onto one entry", key)
		}
		seen[key] = true
	}
	if len(patches) != 3 {
		t.Fatalf("want 3 sibling patches, got %d", len(patches))
	}
	updated, err := applySpecPatches(`apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: t
spec:
  agent:
    gate:
      plugin:
        name: pr-review
`, []string{"spec"}, patches)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, want := range []string{"name: probe.name", "configMap: probe.configMap", "image: probe.image"} {
		if !strings.Contains(updated, want) {
			t.Errorf("patched leaf lost:\n%q\nnot in:\n%s", want, updated)
		}
	}
}

// TestSpecPatches_Rejections: drifted files refuse loudly — never edit a
// neighbour.
func TestSpecPatches_Rejections(t *testing.T) {
	if _, err := currentValuesSpec(fixtureValuesFile, "workflowTemplates", "absent"); err == nil {
		t.Error("missing template accepted")
	}
	if _, err := currentValuesSpec(fixtureValuesFile, "absentKey", "pr-review"); err == nil {
		t.Error("missing values key accepted")
	}
	if _, err := applySpecPatches(fixtureValuesFile, []string{"absentRoot"}, []specPatch{{op: "set", path: []string{"a"}, value: 1}}); err == nil {
		t.Error("missing root mapping accepted")
	}
	flat := "just: a\nflat: file\n"
	if _, err := applySpecPatches(flat, []string{"just"}, []specPatch{{op: "set", path: []string{"a"}, value: 1}}); err == nil {
		t.Error("set on a non-mapping accepted")
	}
	if _, err := applySpecPatches(fixtureValuesFile, []string{"workflowTemplates", "pr-review"},
		[]specPatch{{op: "set", path: []string{"agent", "deep", "leaf"}, value: 1}}); err == nil {
		t.Error("missing intermediate mapping accepted")
	}
}

// TestSkeletonTemplateDocument_ParsesAndCompiles pins the new-file
// skeleton (#1087): the canonical document shape (identity + spec, no
// status), the requested name interpolated into metadata.name, and a spec
// that COMPILES — run through the one compiler every projection speaks, so
// a skeleton can never drift into something the pipeline rejects.
func TestSkeletonTemplateDocument_ParsesAndCompiles(t *testing.T) {
	var doc templateDocument
	if err := sigsyaml.Unmarshal([]byte(new(Server).skeletonTemplateDocument("fresh-template")), &doc); err != nil {
		t.Fatalf("skeleton does not decode through the typed shape: %v", err)
	}
	if doc.Kind != "WorkflowTemplate" || doc.APIVersion != v1alpha1.SchemeGroupVersion.Identifier() {
		t.Errorf("skeleton identity = %s/%s, want WorkflowTemplate/%s", doc.APIVersion, doc.Kind, v1alpha1.SchemeGroupVersion.Identifier())
	}
	if doc.Metadata.Name != "fresh-template" {
		t.Errorf("skeleton name = %q, want the requested name", doc.Metadata.Name)
	}

	graphSpec := graph.CompileTemplate(&v1alpha1.WorkflowTemplate{Spec: doc.Spec})
	if len(graphSpec.Nodes) != 3 {
		t.Fatalf("skeleton compiles to %d nodes, want prepare+agent+deploy", len(graphSpec.Nodes))
	}
	if got := graphSpec.Nodes[0].ID; got != "prepare" {
		t.Errorf("first node = %q, want prepare", got)
	}
	wantEdges := map[string]bool{"prepare→agent": false, "agent→deploy": false}
	for _, e := range graphSpec.Edges {
		key := e.From + "→" + e.To
		if _, ok := wantEdges[key]; !ok {
			t.Errorf("unexpected skeleton edge %s", key)
		}
		wantEdges[key] = true
	}
	for key, seen := range wantEdges {
		if !seen {
			t.Errorf("skeleton graph lacks edge %s", key)
		}
	}
}

func TestParseTemplateSource(t *testing.T) {
	if ts, err := ParseTemplateSource(""); err != nil || ts != nil {
		t.Errorf("empty env: (%v, %v), want (nil, nil) — absent surface, never an error", ts, err)
	}
	ts, err := ParseTemplateSource(`{"host":"github","owner":"o","repo":"r","path":"p.yaml","valuesKey":"workflowTemplates"}`)
	if err != nil {
		t.Fatalf("valid config: %v", err)
	}
	if ts.BaseBranch != "main" {
		t.Errorf("BaseBranch default = %q, want main", ts.BaseBranch)
	}
	// Document-mode shape (#1087): path and valuesKey OPTIONAL — the env
	// names the repo root and the per-template layout is derived
	// (templates/<name>/template.yaml). This is what the fleet's
	// post-monorepo preview/dev sources carry.
	doc, err := ParseTemplateSource(`{"host":"github","owner":"Harmostes","repo":"templates"}`)
	if err != nil {
		t.Fatalf("document-mode config (no path/valuesKey): %v", err)
	}
	if doc.Path != "" || doc.ValuesKey != "" {
		t.Errorf("document-mode config: path=%q valuesKey=%q, want both empty (repo root)", doc.Path, doc.ValuesKey)
	}
	for _, bad := range []string{
		`{"host":"github","owner":"o"}`,                                 // missing repo
		`{"host":"","owner":"o","repo":"r","path":"p","valuesKey":"k"}`, // missing host
		`{not json}`,
	} {
		if _, err := ParseTemplateSource(bad); err == nil {
			t.Errorf("config %q: want error", bad)
		}
	}
}

// TestTemplateSourceOf_DocumentModeEnvRefusesEdits pins the edit surface's
// honest refusal on a root-shaped (valuesKey-less) env: a CR-less legacy
// template has no per-template path there, so the propose must name the
// spec.source requirement instead of writing to a guessed location.
func TestTemplateSourceOf_DocumentModeEnvRefusesEdits(t *testing.T) {
	env := &TemplateSource{Host: "github", Owner: "Harmostes", Repo: "templates", BaseBranch: "main"}
	_, _, err := templateSourceOf(env, nil)
	if err == nil {
		t.Fatal("document-mode env with CR-less template: want refusal")
	}
	if !strings.Contains(err.Error(), "spec.source") {
		t.Errorf("refusal %q must name the spec.source requirement", err)
	}
}

func TestDiffBody_MarksChanges(t *testing.T) {
	body := diffBody("model: a\nskill: x\n", "model: b\nskill: x\n")
	if !strings.Contains(body, "- model: a") || !strings.Contains(body, "+ model: b") {
		t.Errorf("diff body = %q, want -/+ marked change", body)
	}
	if !strings.Contains(body, "  skill: x") {
		t.Errorf("diff body = %q, want context line", body)
	}
}
