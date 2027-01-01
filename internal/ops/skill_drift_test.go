package ops

// The agent-facing skill (skills/harmostes/) renders the ops registry the
// same way the wiki does (ADR-0025) — its CLI verb table, its inline verb
// inventory and its MCP tool list are hand-copied prose sitting right next
// to the registry that generates them. This gate keeps them honest.
//
// Unlike the wiki gate (docs_drift_test.go, needs a checkout via
// HARMOSTES_WIKI_DIR), the skill lives in this repo: the check takes no
// external input and runs on every `make test`, so a registry change turns
// the kernel's own test suite red instead of leaving the agent-facing
// surface silently stale.

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const skillDir = "../../skills/harmostes"

var (
	skillBacktick   = regexp.MustCompile("`([^`]+)`")
	stdioToolCount  = regexp.MustCompile(`(\d+) stdio tools`)
	mcpToolToken    = regexp.MustCompile(`^[a-z][a-z_]*\*?$`)
	verbInventoryRE = regexp.MustCompile("Verbs: `([^`]+)`")
)

// skillCLIVerbs parses the CLI verb table of references/suite.md: the first
// cell of each row holds one or more backticked spans whose leading words
// are "noun verb" (anything after the verb is the argument spec and is
// ignored). A span that opens with a verb instead of a noun continues the
// previous span's noun — the table writes `template list` / `template get
// <n>` and `connectionprofile list` / `get <n>`. nouns is the registry's
// noun set, used to tell a shorthand verb span from a noun span.
func skillCLIVerbs(doc string, nouns map[string]bool) map[string]map[string]bool {
	verbs := map[string]map[string]bool{}
	prevNoun := ""
	for _, line := range strings.Split(doc, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			prevNoun = ""
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 3 {
			continue
		}
		for _, m := range skillBacktick.FindAllStringSubmatch(cells[1], -1) {
			fields := strings.Fields(m[1])
			if len(fields) == 0 {
				continue
			}
			var noun, verb string
			switch {
			case len(fields) >= 2 && !strings.HasPrefix(fields[1], "<") && !strings.HasPrefix(fields[1], "["):
				// "noun verb [args]" — fields[0] names the noun (a registry
				// noun, or a ghost the drift check below will name)
				noun, verb = fields[0], fields[1]
				prevNoun = noun
			case prevNoun != "":
				// shorthand: a verb span continues the previous noun
				noun, verb = prevNoun, fields[0]
			default:
				continue
			}
			if verbs[noun] == nil {
				verbs[noun] = map[string]bool{}
			}
			verbs[noun][verb] = true
		}
	}
	return verbs
}

// skillInlineVerbs parses SKILL.md's one-line inventory
// ("Verbs: `workflow list|get|trigger · attempt list|get|logs|wait · ...`").
func skillInlineVerbs(doc string) map[string]map[string]bool {
	verbs := map[string]map[string]bool{}
	m := verbInventoryRE.FindStringSubmatch(doc)
	if m == nil {
		return verbs
	}
	for _, group := range strings.Split(m[1], "·") {
		fields := strings.Fields(group)
		if len(fields) != 2 {
			continue
		}
		noun := fields[0]
		for _, v := range strings.Split(fields[1], "|") {
			if v == "" {
				continue
			}
			if verbs[noun] == nil {
				verbs[noun] = map[string]bool{}
			}
			verbs[noun][v] = true
		}
	}
	return verbs
}

// skillMCPSection returns the body of the "## MCP" section of suite.md.
func skillMCPSection(doc string) string {
	_, rest, ok := strings.Cut(doc, "\n## MCP")
	if !ok {
		return ""
	}
	body, _, _ := strings.Cut(rest, "\n## ")
	return body
}

// skillMCPTokens collects the tool-name-looking code spans of the MCP
// section: exact tool names (`graph_query`) or noun wildcards
// (`workflow_*`).
func skillMCPTokens(section string) []string {
	var out []string
	for _, m := range skillBacktick.FindAllStringSubmatch(section, -1) {
		tok := strings.TrimSpace(m[1])
		if mcpToolToken.MatchString(tok) && strings.Contains(tok, "_") {
			out = append(out, tok)
		}
	}
	return out
}

// skillDrift compares the skill's rendered surfaces against the enabled
// capabilities. Returns human-readable drift lines (empty = in sync).
func skillDrift(skillMD, suiteMD string, caps []Capability) []string {
	registry := map[string]map[string]bool{}
	nouns := map[string]bool{}
	tools := map[string]bool{}
	for _, c := range caps {
		if registry[c.Noun] == nil {
			registry[c.Noun] = map[string]bool{}
		}
		registry[c.Noun][c.Verb] = true
		nouns[c.Noun] = true
		tools[c.MCPTool()] = true
	}
	var errs []string

	// 1) The two CLI verb renderings (the suite table and SKILL.md's inline
	// inventory) must declare exactly the registry's verbs.
	inventories := []struct {
		what  string
		verbs map[string]map[string]bool
	}{
		{"skills/harmostes/references/suite.md CLI table", skillCLIVerbs(suiteMD, nouns)},
		{"skills/harmostes/SKILL.md inline verb inventory", skillInlineVerbs(skillMD)},
	}
	for _, inv := range inventories {
		if len(inv.verbs) == 0 {
			// A parse miss must be loud: a reformatted table/inventory may
			// not silently disable the gate (the false-green class).
			errs = append(errs, inv.what+" carried no parsable verb inventory — restore the registry rendering or fix the parser (ADR-0025)")
			continue
		}
		for _, c := range caps {
			if !inv.verbs[c.Noun][c.Verb] {
				errs = append(errs, inv.what+" lost the verb "+strconv.Quote(c.CLIPath())+" — the skill renders the registry; restore it (ADR-0025)")
			}
		}
		for noun, verbs := range inv.verbs {
			if registry[noun] == nil {
				errs = append(errs, inv.what+" names noun "+strconv.Quote(noun)+" that the registry does not declare — remove it (ADR-0025)")
				continue
			}
			for v := range verbs {
				if !registry[noun][v] {
					errs = append(errs, inv.what+" documents "+strconv.Quote(noun+" "+v)+" which no registry declares — remove the ghost/stale verb (ADR-0025)")
				}
			}
		}
	}

	// 2) The MCP tool list must cover every registry tool exactly once
	// (a noun wildcard `noun_*` covers every tool of that noun).
	tokens := skillMCPTokens(skillMCPSection(suiteMD))
	if len(tokens) == 0 {
		errs = append(errs, "skills/harmostes/references/suite.md has no parsable MCP tool list — restore it (ADR-0025)")
	}
	for tool := range tools {
		covered := false
		for _, tok := range tokens {
			covered = covered || mcpTokenNames(tok, tool)
		}
		if !covered {
			errs = append(errs, "skills/harmostes/references/suite.md lost MCP tool "+strconv.Quote(tool)+" — the skill renders the registry; restore it (ADR-0025)")
		}
	}
	for _, tok := range tokens {
		matched := false
		for tool := range tools {
			matched = matched || mcpTokenNames(tok, tool)
		}
		if !matched {
			errs = append(errs, "skills/harmostes/references/suite.md names MCP tool "+strconv.Quote(tok)+" which the registry does not declare — remove the ghost (ADR-0025)")
		}
	}

	// 3) SKILL.md's tool count is the registry size.
	m := stdioToolCount.FindStringSubmatch(skillMD)
	if m == nil {
		errs = append(errs, `skills/harmostes/SKILL.md lost the "<N> stdio tools" count — it is the registry size (ADR-0025)`)
	} else if n, err := strconv.Atoi(m[1]); err != nil || n != len(caps) {
		errs = append(errs, "skills/harmostes/SKILL.md says "+m[1]+" stdio tools but the registry declares "+strconv.Itoa(len(caps))+" — the skill renders the registry (ADR-0025)")
	}
	return errs
}

// mcpTokenNames reports whether one MCP tool token (exact or `noun_*`
// wildcard) names the given registry tool.
func mcpTokenNames(tok, tool string) bool {
	if strings.HasSuffix(tok, "*") {
		return strings.HasPrefix(tool, strings.TrimSuffix(tok, "*"))
	}
	return tok == tool
}

func TestSkillTracksRegistry(t *testing.T) {
	suiteMD, err := os.ReadFile(filepath.Join(skillDir, "references", "suite.md"))
	if err != nil {
		t.Fatalf("skill suite.md unreadable: %v", err)
	}
	skillMD, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
	if err != nil {
		t.Fatalf("skill SKILL.md unreadable: %v", err)
	}
	for _, e := range skillDrift(string(skillMD), string(suiteMD), Capabilities()) {
		t.Error(e)
	}
}

// TestSkillDriftRefusesStaleSurface pins the failure modes: a ghost verb in
// either CLI rendering, a dropped capability, a ghost MCP tool, a stale
// tool count and an unparsable table must all be refused.
func TestSkillDriftRefusesStaleSurface(t *testing.T) {
	suiteMD, err := os.ReadFile(filepath.Join(skillDir, "references", "suite.md"))
	if err != nil {
		t.Fatalf("skill suite.md unreadable: %v", err)
	}
	skillMD, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
	if err != nil {
		t.Fatalf("skill SKILL.md unreadable: %v", err)
	}
	clean := func(t *testing.T) []string {
		t.Helper()
		if errs := skillDrift(string(skillMD), string(suiteMD), Capabilities()); len(errs) != 0 {
			t.Fatalf("baseline skill drifted: %v", errs)
		}
		return nil
	}
	clean(t)

	cases := []struct {
		name  string
		suite string
		skill string
		want  string
	}{
		{"ghost verb in suite table",
			strings.Replace(string(suiteMD), "`workflow list`", "`workflow lst`", 1), string(skillMD), `"workflow lst"`},
		{"dropped capability in suite table",
			strings.Replace(string(suiteMD), "| `agentprofile list` / `get <n>` |", "| `agentprofile list` |", 1), string(skillMD), `"agentprofile get"`},
		{"ghost verb in SKILL.md inventory",
			string(suiteMD), strings.Replace(string(skillMD), "agentprofile list|get`", "agentprofile list|get|listr`", 1), `"agentprofile listr"`},
		{"ghost MCP tool",
			strings.Replace(string(suiteMD), "`graph_query`,", "`graph_query`, `graph_querry`,", 1), string(skillMD), `"graph_querry"`},
		{"stale tool count",
			string(suiteMD), strings.Replace(string(skillMD), "18 stdio tools", "17 stdio tools", 1), "17 stdio tools"},
		{"unparsable suite table",
			strings.ReplaceAll(string(suiteMD), "|", "!"), string(skillMD), "no parsable verb inventory"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := skillDrift(tc.skill, tc.suite, Capabilities())
			if len(errs) == 0 {
				t.Fatalf("mutated skill passed the gate")
			}
			found := false
			for _, e := range errs {
				if strings.Contains(e, tc.want) {
					found = true
				}
			}
			if !found {
				t.Fatalf("want drift naming %s, got %v", tc.want, errs)
			}
		})
	}
}
