package wiki

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/scope"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// writeFiles writes a {relpath: content} tree under a temp dir.
func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func testProv() model.Provenance {
	return model.Provenance{
		Attempt:  "att-wiki-1",
		Node:     "import",
		InputSHA: "seed-input-sha",
		Revision: "abc1234def0",
		At:       time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
	}
}

func openWikiScope(t *testing.T, repo string) (*store.ScopeStore, string) {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(context.Background(), root, ScopeFor(repo))
	if err != nil {
		t.Fatalf("open scope: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, root
}

// TestParseFlatWiki covers the flat GitHub-wiki dialect (harmostes-wiki):
// pages at the root, no frontmatter, ./Page extension-less links, Home.md
// + _Sidebar.md catalogs, See-Also sections.
func TestParseFlatWiki(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"Home.md":     "# Home\n\nThe entry page.\n\nSee the [guide](./A) and [B](B.md).\n",
		"_Sidebar.md": "**Menu**\n- [A](./A)\n- [B](./B)\n",
		"A.md":        "# Page A\n\nBody with a [link](./B) and a dead [link](./Ghost).\n\n## See also\n\n- [B](./B)\n",
		"B.md":        "# Page B\n\nBack to [A](./A).\n\n## See also\n\n- [Home](./Home)\n- [A](./A)\n",
	})
	snap, err := Parse(dir, "")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if snap.PagesRoot != "" {
		t.Errorf("pages root = %q, want \"\" (flat layout)", snap.PagesRoot)
	}
	if len(snap.Pages) != 4 {
		t.Fatalf("pages = %d, want 4 (%v)", len(snap.Pages), pageIDs(snap))
	}
	// Home and _Sidebar are catalogs, A and B are not.
	for _, p := range snap.Pages {
		wantCatalog := p.ID == "wiki/Home" || p.ID == "wiki/_Sidebar"
		if p.Catalog != wantCatalog {
			t.Errorf("%s catalog = %v, want %v", p.ID, p.Catalog, wantCatalog)
		}
		if p.Kind != "page" {
			t.Errorf("%s kind = %q, want page (no frontmatter, flat layout)", p.ID, p.Kind)
		}
	}
	a, _ := snap.Page("wiki/A")
	if a.Name != "Page A" {
		t.Errorf("A name = %q, want %q", a.Name, "Page A")
	}
	if a.Description != "Body with a [link](./B) and a dead [link](./Ghost)." {
		t.Errorf("A description = %q", a.Description)
	}
	// A's links: body link to B (links), dead Ghost (links, unresolved),
	// See-Also link to B (see-also).
	kinds := map[string]int{}
	var dead []string
	for _, l := range a.Links {
		if l.TargetID == "" {
			dead = append(dead, l.Raw)
			continue
		}
		kinds[l.Kind+"→"+l.TargetID]++
	}
	if kinds["links→wiki/B"] != 1 {
		t.Errorf("A resolved link kinds = %v, want links→wiki/B", kinds)
	}
	if kinds[RelSeeAlso+"→wiki/B"] != 1 {
		t.Errorf("A See-Also edge missing: %v", kinds)
	}
	if len(dead) != 1 || dead[0] != "./Ghost" {
		t.Errorf("A dead links = %v, want [./Ghost]", dead)
	}
	// Catalog pages: all links are catalogues edges.
	home, _ := snap.Page("wiki/Home")
	cats := 0
	for _, l := range home.Links {
		if l.Kind != RelCatalogues {
			t.Errorf("Home link kind = %q, want %q", l.Kind, RelCatalogues)
		}
		if l.TargetID != "" {
			cats++
		}
	}
	if cats != 2 {
		t.Errorf("Home resolved catalogue edges = %d, want 2", cats)
	}
	// Deterministic digest: a second parse of the same tree is identical.
	snap2, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if snap2.ContentSHA != snap.ContentSHA {
		t.Errorf("digest not deterministic: %s != %s", snap.ContentSHA, snap2.ContentSHA)
	}
	if len(snap.DeadLinks()) != 1 {
		t.Errorf("dead links = %d, want 1", len(snap.DeadLinks()))
	}
}

// TestParseTypedLayout covers the llm-wiki-core layout: pages under wiki/
// with typed directories + frontmatter, root index.md catalog linking
// repo-relative paths, raw/ source links dropped (they are files, not
// pages), and directory-derived kinds when frontmatter is absent.
func TestParseTypedLayout(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"index.md": "# Wiki Index\n\n| Page |\n|---|\n| [talos](wiki/entities/talos.md) |\n| [gitops](wiki/concepts/gitops.md) |\n",
		"wiki/entities/talos.md": "---\n" +
			"title: Talos Linux\ntype: entity\ncreated: 2026-04-24\nupdated: 2026-06-27\n" +
			"sources: [raw/talos/overview.md, raw/talos/install.md]\ntags: [entity, talos, kubernetes]\n---\n\n" +
			"# Talos Linux\n\nImmutable Kubernetes OS. See [gitops](../concepts/gitops.md) and the [source](../../raw/talos/overview.md).\n\n" +
			"## See Also\n\n- [gitops](../concepts/gitops.md)\n- [missing](./nope.md)\n",
		"wiki/entities/dapr.md":   "# Dapr\n\nRuntime.\n",
		"wiki/concepts/gitops.md": "---\ntitle: GitOps\ntype: concept\nsources: []\ntags: [concept, gitops]\n---\n\n# GitOps\n\nDeclarative.\n",
		"wiki/reference/note.md":  "---\ntitle: Note\ntype: reference\n---\n\n# Note\n\nX.\n",
		"raw/talos/overview.md":   "# Raw source\n",
		"AGENTS.md":               "# Agent rules\n",
		"README.md":               "# readme\n",
		"log.md":                  "## [2026-06-01] update | thing\n",
	})
	snap, err := Parse(dir, "")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if snap.PagesRoot != "wiki" {
		t.Errorf("pages root = %q, want wiki", snap.PagesRoot)
	}
	got := pageIDs(snap)
	want := []string{"wiki/concepts/gitops", "wiki/entities/dapr", "wiki/entities/talos", "wiki/index", "wiki/reference/note"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("pages = %v, want %v", got, want)
	}
	talos, _ := snap.Page("wiki/entities/talos")
	if talos.Kind != "entity" || talos.Name != "Talos Linux" {
		t.Errorf("talos = %s/%s, want entity/Talos Linux", talos.Kind, talos.Name)
	}
	if talos.Attributes["tags"] != "entity,talos,kubernetes" {
		t.Errorf("talos tags attribute = %q", talos.Attributes["tags"])
	}
	if talos.Attributes["sources"] != "raw/talos/overview.md,raw/talos/install.md" {
		t.Errorf("talos sources attribute = %q", talos.Attributes["sources"])
	}
	// dapr has no frontmatter but lives under entities/ → kind entity.
	dapr, _ := snap.Page("wiki/entities/dapr")
	if dapr.Kind != "entity" {
		t.Errorf("dapr kind = %q, want entity (directory-derived)", dapr.Kind)
	}
	if dapr.Name != "Dapr" {
		t.Errorf("dapr name = %q, want Dapr (H1 fallback)", dapr.Name)
	}
	// talos links: body→gitops (links), See-Also→gitops (see-also),
	// See-Also→dapr dead; the raw/ file link is dropped, not dead.
	var bodyGitops, seeGitops, deadDapr int
	for _, l := range talos.Links {
		switch {
		case l.Kind == RelLinks && l.TargetID == "wiki/concepts/gitops":
			bodyGitops++
		case l.Kind == RelSeeAlso && l.TargetID == "wiki/concepts/gitops":
			seeGitops++
		case l.TargetID == "" && strings.Contains(l.Raw, "nope"):
			deadDapr++
		}
		if strings.Contains(l.Raw, "raw/") {
			t.Errorf("raw/ file link must be dropped, not kept: %+v", l)
		}
	}
	if bodyGitops != 1 || seeGitops != 1 || deadDapr != 1 {
		t.Errorf("talos links: body=%d see=%d deadDapr=%d, want 1/1/1", bodyGitops, seeGitops, deadDapr)
	}
	// The root index.md is a catalog page with catalogue edges into wiki/.
	idx, _ := snap.Page("wiki/index")
	if !idx.Catalog {
		t.Error("index.md must be a catalog page")
	}
	catTargets := map[string]bool{}
	for _, l := range idx.Links {
		if l.Kind != RelCatalogues {
			t.Errorf("index link kind = %q, want catalogues", l.Kind)
		}
		catTargets[l.TargetID] = true
	}
	if !catTargets["wiki/entities/talos"] || !catTargets["wiki/concepts/gitops"] {
		t.Errorf("index catalogue targets = %v", catTargets)
	}
	// AGENTS.md/README.md/log.md inside a page root are not pages; here
	// they sit at the repo root (outside wiki/) so they never appear.
	for _, p := range snap.Pages {
		if strings.Contains(p.ID, "AGENTS") || strings.Contains(p.ID, "README") || strings.HasSuffix(p.ID, "/log") {
			t.Errorf("meta file imported as a page: %s", p.ID)
		}
	}
}

// TestParseIgnoresCodeFencesAssetsAndExternals: fenced code, images,
// external URLs and anchors are not wiki links.
func TestParseIgnoresCodeFencesAssetsAndExternals(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"Home.md": "# Home\n\nSee [ext](https://example.com/x) and [anchor](#frag) and ![img](pic.png).\n\n" +
			"```bash\n[[Ghost]]\n[phantom](./Ghost2)\n```\n\nReal: [Page](./Page)\n",
		"Page.md": "# Page\n\nText.\n",
	})
	snap, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	home, _ := snap.Page("wiki/Home")
	if len(home.Links) != 1 {
		t.Fatalf("home links = %+v, want exactly the real page link", home.Links)
	}
	if home.Links[0].TargetID != "wiki/Page" {
		t.Errorf("home link target = %q, want wiki/Page", home.Links[0].TargetID)
	}
}

// TestImportDeterministicIdempotent: same tree twice → same stats, same
// graph; the store holds exactly the snapshot.
func TestImportDeterministicIdempotent(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"Home.md": "# Home\n\n- [A](./A)\n- [B](./B)\n",
		"A.md":    "# A\n\nSee [B](./B).\n\n## See also\n\n- [Home](./Home)\n- [B](./B)\n",
		"B.md":    "# B\n\nBack to [A](./A).\n",
	})
	snap, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	st, _ := openWikiScope(t, "acme/wiki")
	ctx := context.Background()
	s1, err := Import(ctx, st, snap, testProv(), "acme/wiki")
	if err != nil {
		t.Fatalf("import 1: %v", err)
	}
	s2, err := Import(ctx, st, snap, testProv(), "acme/wiki")
	if err != nil {
		t.Fatalf("import 2: %v", err)
	}
	if s1 != s2 {
		t.Errorf("re-import stats differ: %+v vs %+v", s1, s2)
	}
	if s1.Pages != 3 || s1.Entities != 3 {
		t.Errorf("pages/entities = %d/%d, want 3/3", s1.Pages, s1.Entities)
	}
	if s1.Pruned != 0 {
		t.Errorf("re-import pruned %d edges, want 0", s1.Pruned)
	}
	st2, _ := openWikiScope(t, "acme/wiki")
	if _, err := Import(ctx, st2, snap, testProv(), "acme/wiki"); err != nil {
		t.Fatal(err)
	}
	for _, id := range pageIDs(snap) {
		a, err := st.Entity(ctx, id)
		if err != nil {
			t.Fatalf("entity %s: %v", id, err)
		}
		b, err := st2.Entity(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if a.Name != b.Name || a.Kind != b.Kind || a.Description != b.Description {
			t.Errorf("%s differs between stores: %+v vs %+v", id, a, b)
		}
		if a.Attributes[AttrIngestedRepo] != "acme/wiki" {
			t.Errorf("%s ingested_repo = %q", id, a.Attributes[AttrIngestedRepo])
		}
	}
}

// TestImportReplacesRemovedEdges: the snapshot IS the edge set — a
// removed link leaves the graph (pruned), a new one appears.
func TestImportReplacesRemovedEdges(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"Home.md": "# Home\n\n- [A](./A)\n- [B](./B)\n- [C](./C)\n",
		"A.md":    "# A\n\nLinks [B](./B) and [C](./C).\n",
		"B.md":    "# B\n\nBack to [A](./A).\n",
		"C.md":    "# C\n\nBack to [A](./A).\n",
	})
	snap, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	st, _ := openWikiScope(t, "acme/wiki")
	ctx := context.Background()
	if _, err := Import(ctx, st, snap, testProv(), "acme/wiki"); err != nil {
		t.Fatal(err)
	}
	// Remove the A→C link and edit B.
	if err := os.WriteFile(filepath.Join(dir, "A.md"), []byte("# A\n\nLinks [B](./B).\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap2, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := Import(ctx, st, snap2, testProv(), "acme/wiki")
	if err != nil {
		t.Fatal(err)
	}
	if s2.Pruned != 1 {
		t.Errorf("pruned = %d, want 1 (A→C removed)", s2.Pruned)
	}
	rels, err := st.RelationsFrom(ctx, "wiki/A")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rels {
		if r.ToID == "wiki/C" {
			t.Errorf("stale edge still present: %+v", r)
		}
	}
	// Validate is green over the re-imported graph.
	rep, err := Validate(ctx, st, snap2, "acme/wiki")
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Green() {
		t.Errorf("validate after re-import not green: %v", rep.Violations)
	}
}

// TestImportRefusesForeignRepo: a scope that folds two repos' slugs must
// not merge them — the unfolded identity stamp is the guard.
func TestImportRefusesForeignRepo(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"Home.md": "# Home\n\n- [A](./A)\n",
		"A.md":    "# A\n\nhi\n",
	})
	snap, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// "my/org-widgets" and "my-org/widgets" fold to the SAME scope (the
	// slug fold collision) — seed the scope with the second spelling's
	// identity stamp, then import the first spelling into it.
	scopeName := ScopeFor("my/org-widgets")
	if ScopeFor("my-org/widgets") != scopeName {
		t.Fatalf("precondition: the two spellings must fold to one scope (%q vs %q)", ScopeFor("my/org-widgets"), ScopeFor("my-org/widgets"))
	}
	collided, err := store.Open(ctx, t.TempDir(), scopeName)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = collided.Close() }()
	if err := collided.UpsertEntity(ctx, model.EntityWrite{
		ID: "wiki/Seed", Kind: "page", Name: "Seed",
		Attributes: map[string]string{AttrIngestedRepo: "my-org/widgets"},
		Provenance: testProv(),
	}); err != nil {
		t.Fatal(err)
	}
	// Now import the OTHER spelling into the same scope → refused.
	if _, err := Import(ctx, collided, snap, testProv(), "my/org-widgets"); err == nil {
		t.Fatal("import merged a foreign repo into the collided scope — want refusal")
	} else if !strings.Contains(err.Error(), "my-org/widgets") || !strings.Contains(err.Error(), "my/org-widgets") {
		t.Errorf("refusal must name both identities, got: %v", err)
	}
}

// TestValidateCleanAndFindings exercises the gate: a clean wiki is green;
// dead links, orphans, uncatalogued pages, type mismatches and a broken
// frontmatter block are all reported with the right counts.
func TestValidateCleanAndFindings(t *testing.T) {
	clean := map[string]string{
		"Home.md": "# Home\n\n- [A](./A)\n- [B](./B)\n",
		"A.md":    "# A\n\nSee [B](./B).\n\n## See also\n\n- [Home](./Home)\n- [B](./B)\n",
		"B.md":    "# B\n\nBack to [A](./A).\n",
	}
	dir := writeFiles(t, clean)
	snap, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	st, _ := openWikiScope(t, "acme/wiki")
	ctx := context.Background()
	if _, err := Import(ctx, st, snap, testProv(), "acme/wiki"); err != nil {
		t.Fatal(err)
	}
	rep, err := Validate(ctx, st, snap, "acme/wiki")
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Green() {
		t.Fatalf("clean wiki not green: %v", rep.Violations)
	}

	// Broken wiki: orphan page C (no inbound), uncatalogued page C,
	// dead link from A→Ghost, type mismatch and bad frontmatter.
	broken := map[string]string{
		"Home.md":       "# Home\n\n- [A](./A)\n- [B](./B)\n",
		"A.md":          "# A\n\nSee [B](./B) and [Ghost](./Ghost).\n",
		"B.md":          "# B\n\nBack to [A](./A).\n",
		"C.md":          "# C\n\nNobody links me.\n",
		"entities/d.md": "---\ntype: concept\ntitle: D\n---\n\n# D\n\nWrong dir.\n",
		"entities/e.md": "---\ntitle: [broken\n---\n\n# E\n\nBad yaml.\n",
	}
	bdir := writeFiles(t, broken)
	bsnap, err := Parse(bdir, "")
	if err != nil {
		t.Fatal(err)
	}
	bst, _ := openWikiScope(t, "acme/wiki")
	if _, err := Import(ctx, bst, bsnap, testProv(), "acme/wiki"); err != nil {
		t.Fatal(err)
	}
	// Give the out-of-root page entities a catalog edge? No — they are
	// uncatalogued by construction (index catalog is Home only).
	brep, err := Validate(ctx, bst, bsnap, "acme/wiki")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, v := range brep.Violations {
		got[v.Kind]++
	}
	for _, want := range []string{ViolationDeadLink, ViolationOrphan, ViolationUncatalogued, ViolationTypeMismatch, ViolationFrontmatter} {
		if got[want] == 0 {
			t.Errorf("missing violation %q in %v", want, brep.Violations)
		}
	}
	if brep.DeadLinks != 1 {
		t.Errorf("dead links = %d, want 1", brep.DeadLinks)
	}
	if brep.Green() {
		t.Error("broken wiki reported green")
	}
}

// TestValidateStoreDrift: the gate reads the STORE, not just the
// checkout — a scope that does not reflect the snapshot (missing entity,
// foreign identity stamp, stale edge) is red.
func TestValidateStoreDrift(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"Home.md": "# Home\n\n- [A](./A)\n",
		"A.md":    "# A\n\nhi\n",
	})
	snap, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Empty scope → the pages exist in the checkout, not in the store.
	empty, _ := openWikiScope(t, "acme/wiki")
	rep, err := Validate(ctx, empty, snap, "acme/wiki")
	if err != nil {
		t.Fatal(err)
	}
	missing := 0
	for _, v := range rep.Violations {
		if v.Kind == ViolationMissingEntity {
			missing++
		}
	}
	if missing != len(snap.Pages) {
		t.Errorf("missing-entity = %d, want %d (one per page)", missing, len(snap.Pages))
	}
	if rep.Green() {
		t.Error("empty store reported green")
	}

	// Imported scope, then tamper: foreign stamp + a stale edge → drift.
	st, _ := openWikiScope(t, "acme/wiki")
	if _, err := Import(ctx, st, snap, testProv(), "acme/wiki"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEntity(ctx, model.EntityWrite{
		ID: "wiki/A", Kind: "page", Name: "A",
		Attributes: map[string]string{AttrIngestedRepo: "other/repo", AttrPath: "A.md"},
		Provenance: testProv(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertRelation(ctx, model.RelationWrite{
		FromID: "wiki/Home", ToID: "wiki/A", Kind: RelLinks,
		Provenance: testProv(),
	}); err != nil {
		t.Fatal(err)
	}
	rep, err = Validate(ctx, st, snap, "acme/wiki")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, v := range rep.Violations {
		got[v.Kind]++
	}
	if got[ViolationForeignRepo] == 0 {
		t.Errorf("foreign-repo violation missing: %v", rep.Violations)
	}
	if got[ViolationStoreDrift] == 0 {
		t.Errorf("store-drift violation missing (stale links edge): %v", rep.Violations)
	}
}

func TestScopeForGrammarAndIdentity(t *testing.T) {
	if got := ScopeFor("Harmostes/harmostes.wiki"); got != "wiki-harmostes-harmostes-wiki" {
		t.Errorf("ScopeFor = %q, want wiki-harmostes-harmostes-wiki", got)
	}
	if !scope.Valid(ScopeFor("Harmostes/harmostes.wiki")) {
		t.Error("ScopeFor produced a grammar-violating scope")
	}
	long := "owner/" + strings.Repeat("very-long-repo-name-", 8)
	got := ScopeFor(long)
	if len(got) > scope.MaxLen {
		t.Errorf("ScopeFor(long) len = %d, want ≤ %d", len(got), scope.MaxLen)
	}
	if !scope.Valid(got) {
		t.Errorf("ScopeFor(long) = %q violates the grammar", got)
	}
	if ScopeFor("acme/wiki") != "wiki-acme-wiki" {
		t.Errorf("ScopeFor(acme/wiki) = %q", ScopeFor("acme/wiki"))
	}
}

func TestImportRefusesEmptySnapshotAndCallerlessProvenance(t *testing.T) {
	ctx := context.Background()
	st, _ := openWikiScope(t, "acme/wiki")
	dir := writeFiles(t, map[string]string{"Home.md": "# Home\n\n- [A](./A)\n", "A.md": "# A\n\nhi\n"})
	snap, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Import(ctx, st, &Snapshot{}, testProv(), "acme/wiki"); err == nil {
		t.Error("empty snapshot import accepted — want refusal")
	}
	if _, err := Import(ctx, st, snap, model.Provenance{Attempt: "att", Node: "import"}, "acme/wiki"); err == nil {
		t.Error("provenance without At accepted — want refusal")
	}
	if _, err := Import(ctx, st, snap, testProv(), ""); err == nil {
		t.Error("import without repo identity accepted — want refusal")
	}
	if _, err := Validate(ctx, nil, snap, "acme/wiki"); err == nil {
		t.Error("validate without a store accepted — want refusal")
	}
}

func pageIDs(s *Snapshot) []string {
	out := make([]string, 0, len(s.Pages))
	for _, p := range s.Pages {
		out = append(out, p.ID)
	}
	return out
}

// TestParseDottedPageNames: a page whose name contains a dot (v1.2-notes)
// is a page, not an "asset extension" — path.Ext calls ".2-notes" an
// extension, which is why the asset filter is a blacklist.
func TestParseDottedPageNames(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"Home.md":       "# Home\n\n- [notes](./v1.2-notes)\n",
		"v1.2-notes.md": "# v1.2 notes\n\nBack to [Home](./Home).\n",
	})
	snap, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	home, _ := snap.Page("wiki/Home")
	var found bool
	for _, l := range home.Links {
		if l.TargetID == "wiki/v1.2-notes" {
			found = true
		}
	}
	if !found {
		t.Errorf("dotted page link unresolved: %+v (pages %v)", home.Links, pageIDs(snap))
	}
	if len(snap.DeadLinks()) != 0 {
		t.Errorf("dead links = %+v, want none", snap.DeadLinks())
	}
}

// TestImportPrunesGhostEntities: a page deleted or renamed out of the
// wiki must leave the scope on re-import — the same replace contract as
// edges (fleet review round 1, blocking: entities were upsert-once, so
// ghosts accumulated forever and the gate was blind to them).
func TestImportPrunesGhostEntities(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"Home.md": "# Home\n\n- [A](./A)\n- [B](./B)\n",
		"A.md":    "# A\n\nhi\n",
		"B.md":    "# B\n\nBack to [A](./A).\n",
	})
	snap, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	st, _ := openWikiScope(t, "acme/wiki")
	ctx := context.Background()
	if _, err := Import(ctx, st, snap, testProv(), "acme/wiki"); err != nil {
		t.Fatal(err)
	}
	// Delete B.md from the wiki and drop the link to it.
	if err := os.Remove(filepath.Join(dir, "B.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Home.md"), []byte("# Home\n\n- [A](./A)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap2, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	stats, err := Import(ctx, st, snap2, testProv(), "acme/wiki")
	if err != nil {
		t.Fatal(err)
	}
	if stats.RemovedEntities != 1 {
		t.Errorf("removed entities = %d, want 1 (wiki/B ghost)", stats.RemovedEntities)
	}
	if _, err := st.Entity(ctx, "wiki/B"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("ghost entity wiki/B still present (err=%v)", err)
	}
	// The FTS row must go with the entity (a stale lexical hit would be
	// a ghost the search tier still serves).
	hits, err := st.SearchEntities(ctx, "Back to", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.ID == "wiki/B" {
			t.Errorf("ghost leaked through FTS search: %+v", h)
		}
	}
	rep, err := Validate(ctx, st, snap2, "acme/wiki")
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Green() {
		t.Errorf("re-import after page deletion not green: %v", rep.Violations)
	}
}

// TestValidateStaleEntityAndFactBearingGhost: a fact-bearing ghost is
// never deleted (facts are never deleted, ADR-0028 §5.2) — it stays in
// the scope and the gate reports it as stale-entity; the validator also
// catches store-only ghosts nobody pruned.
func TestValidateStaleEntityAndFactBearingGhost(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"Home.md": "# Home\n\n- [A](./A)\n- [B](./B)\n",
		"A.md":    "# A\n\nhi\n",
		"B.md":    "# B\n\nBack to [A](./A).\n",
	})
	snap, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	st, _ := openWikiScope(t, "acme/wiki")
	ctx := context.Background()
	if _, err := Import(ctx, st, snap, testProv(), "acme/wiki"); err != nil {
		t.Fatal(err)
	}
	// A fact references wiki/B.
	if _, err := st.AddFact(ctx, model.FactWrite{
		SubjectID: "wiki/B", Predicate: "note", Object: "enriched claim",
		Origin: model.OriginEnriched, Provenance: testProv(),
	}); err != nil {
		t.Fatal(err)
	}
	// Delete B.md from the wiki and the link to it.
	if err := os.Remove(filepath.Join(dir, "B.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Home.md"), []byte("# Home\n\n- [A](./A)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap2, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	stats, err := Import(ctx, st, snap2, testProv(), "acme/wiki")
	if err != nil {
		t.Fatal(err)
	}
	if stats.StaleEntities != 1 || stats.RemovedEntities != 0 {
		t.Errorf("stale=%d removed=%d, want 1/0 (the fact-bearing ghost must stay)", stats.StaleEntities, stats.RemovedEntities)
	}
	if _, err := st.Entity(ctx, "wiki/B"); err != nil {
		t.Errorf("fact-bearing ghost was deleted: %v (facts are never deleted)", err)
	}
	rep, err := Validate(ctx, st, snap2, "acme/wiki")
	if err != nil {
		t.Fatal(err)
	}
	if rep.StaleEntities != 1 {
		t.Errorf("stale entities = %d, want 1", rep.StaleEntities)
	}
	found := false
	for _, v := range rep.Violations {
		if v.Kind == ViolationStaleEntity {
			found = true
		}
	}
	if !found || rep.Green() {
		t.Errorf("stale-entity violation missing or gate green: %v", rep.Violations)
	}
}

// TestParseCodeSpansAndTildeFences: link syntax quoted in inline code or
// in ~~~ fences is not a link; a `# ` heading inside a fence is not the
// page title.
func TestParseCodeSpansAndTildeFences(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"Home.md": "~~~md\n[[Ghost3]]\n# Not the title\n~~~\n\n# Home\n\nUse `[[Ghost]]` or `[x](./Ghost2)` syntax.\n\nReal [Page](./Page).\n",
		"Page.md": "# Page\n\nText.\n",
	})
	snap, err := Parse(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	home, _ := snap.Page("wiki/Home")
	if len(home.Links) != 1 || home.Links[0].TargetID != "wiki/Page" {
		t.Errorf("home links = %+v, want only the real page link", home.Links)
	}
	if home.Name != "Home" {
		t.Errorf("home name = %q, want Home (the fenced '# Not the title' must not win)", home.Name)
	}
}
