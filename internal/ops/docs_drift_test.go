package ops

// The docs are the human rendering of the registry (ADR-0025) — this
// gate makes "update in the same train" mechanical (#1012): every
// registry noun/verb must be documented in the CLI-Reference inventory
// line for its noun, every documented verb on a known noun must be
// either declared by this branch's registry OR named in the explicit
// docsAheadCLIVerbs allow-list (stacked PRs share one wiki revision, so
// the wiki legitimately runs ahead of an unmerged branch — but a ghost
// or typo'd verb is still refused), and every noun_verb tool must have
// its section in MCP-Tools-Reference. The wiki lives in its own repo
// (tibrezus/harmostes.wiki), so the check runs against a checkout: CI
// clones it (env: HARMOSTES_WIKI_DIR); locally a sibling clone is picked
// up by convention. Absent checkout skips — loudly — because CI always
// provides one.

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// headings collects the exact "## <name>" section names of a docs page
// — the drift gate matches headings exactly, not as substrings: a tool
// section renamed to a superstring of its old name must still go red.
func headings(t *testing.T, path string) map[string]bool {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("%s unreadable: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	out := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "## ") {
			out[strings.TrimSpace(line[3:])] = true
		}
	}
	return out
}

// docsAheadCLIVerbs is the explicit allow-list of wiki-documented verbs
// that live in OTHER open PRs/branches sharing the wiki revision. It is
// deliberately closed: a documented verb that is neither declared by ->
// this branch's registry nor listed here fails the gate (ghost/typo).
var docsAheadCLIVerbs = map[string]map[string]bool{
	"graph": {"context": true, "diff": true, "gc": true, "status": true},
}

// cliInventoryDrift checks one CLI-Reference.md inventory document
// against the enabled capabilities. It returns human-readable drift
// lines (empty = in sync).
func cliInventoryDrift(doc string, caps []Capability) []string {
	nouns := map[string]bool{}
	registryVerbs := map[string]map[string]bool{}
	for _, c := range caps {
		nouns[c.Noun] = true
		if registryVerbs[c.Noun] == nil {
			registryVerbs[c.Noun] = map[string]bool{}
		}
		registryVerbs[c.Noun][c.Verb] = true
	}
	cliVerbs := map[string]map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(doc))
	for sc.Scan() {
		fields := strings.Fields(strings.TrimSpace(sc.Text()))
		if len(fields) != 2 || !nouns[fields[0]] {
			continue
		}
		verbs := strings.Split(fields[1], "|")
		ok := true
		for _, v := range verbs {
			if v == "" {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if cliVerbs[fields[0]] == nil {
			cliVerbs[fields[0]] = map[string]bool{}
		}
		for _, v := range verbs {
			cliVerbs[fields[0]][v] = true
		}
	}
	var errs []string
	for noun, verbs := range registryVerbs {
		docVerbs, ok := cliVerbs[noun]
		if !ok {
			errs = append(errs, fmt.Sprintf("CLI-Reference.md lost the generated inventory line for noun %q — the docs render the registry; restore it (ADR-0025)", noun))
			continue
		}
		for v := range verbs {
			if !docVerbs[v] {
				errs = append(errs, fmt.Sprintf("CLI-Reference.md lost the generated inventory verb %q for noun %q — the docs render the registry; restore it (ADR-0025)", v, noun))
			}
		}
		for v := range docVerbs {
			if verbs[v] || docsAheadCLIVerbs[noun][v] {
				continue
			}
			errs = append(errs, fmt.Sprintf("CLI-Reference.md documents %q %q which no registry declares and docsAheadCLIVerbs does not allow — remove the ghost/stale verb or declare it (ADR-0025)", noun, v))
		}
	}
	return errs
}

func TestDocsTrackRegistry(t *testing.T) {
	wiki := os.Getenv("HARMOSTES_WIKI_DIR")
	if wiki == "" {
		// sibling of the repo root: <repo>/../harmostes.wiki
		candidate := filepath.Join("..", "..", "..", "harmostes.wiki")
		if st, err := os.Stat(filepath.Join(candidate, "CLI-Reference.md")); err == nil && !st.IsDir() {
			wiki = candidate
		}
	}
	if wiki == "" {
		t.Skip("wiki checkout not found (HARMOSTES_WIKI_DIR or <repo>/../harmostes.wiki) — the drift gate runs where CI clones the wiki")
	}

	// Every registry noun/verb must be documented; every documented verb
	// on a known noun must be declared here or in docsAheadCLIVerbs.
	raw, err := os.ReadFile(filepath.Join(wiki, "CLI-Reference.md"))
	if err != nil {
		t.Fatalf("CLI-Reference.md unreadable in %s: %v", wiki, err)
	}
	for _, e := range cliInventoryDrift(string(raw), Capabilities()) {
		t.Error(e)
	}
	// one tool, one section — exact heading match
	mcpHeads := headings(t, filepath.Join(wiki, "MCP-Tools-Reference.md"))
	for _, c := range Capabilities() {
		if !mcpHeads[c.MCPTool()] {
			t.Errorf("MCP-Tools-Reference.md lost the section %q — one tool, one section (ADR-0025)", c.MCPTool())
		}
	}
}

// TestDocsDriftRefusesGhostVerb pins the closed allow-list: a typo'd
// extra verb on a known noun is rejected, while the explicit docs-ahead
// verbs (graph context/diff/gc/status) remain accepted.
func TestDocsDriftRefusesGhostVerb(t *testing.T) {
	caps := []Capability{
		{Noun: "workflow", Verb: "list"},
		{Noun: "workflow", Verb: "get"},
		{Noun: "workflow", Verb: "trigger"},
		{Noun: "graph", Verb: "query"},
	}
	clean := "workflow list|get|trigger\ngraph query|context|diff|gc|status\n"
	if errs := cliInventoryDrift(clean, caps); len(errs) != 0 {
		t.Fatalf("clean inventory with allow-listed docs-ahead verbs drifted: %v", errs)
	}
	ghost := "workflow list|get|trigger|triger\ngraph query\n"
	errs := cliInventoryDrift(ghost, caps)
	if len(errs) != 1 || !strings.Contains(errs[0], `"triger"`) {
		t.Fatalf("ghost verb inventory: want one error naming triger, got %v", errs)
	}
	// Missing a registry verb still fails (the original contract).
	missing := "workflow list|get\ngraph query\n"
	if errs := cliInventoryDrift(missing, caps); len(errs) == 0 {
		t.Fatalf("inventory missing workflow trigger must drift")
	}
}
