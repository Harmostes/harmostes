package main

// The registry-driven resource dispatcher (ADR-0025): noun and verb
// validation, usage rendering, and routing all derive from
// ops.Capabilities(). A verb's flags and implementation stay hand-written
// (they are semantics, not structure) — everything structural is
// generated, so the CLI cannot drift from the tracked surface.

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/Harmostes/harmostes/internal/ops"
)

// nounUsage renders a noun's usage from its capabilities.
func nounUsage(noun string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "usage: harmostes %s <verb> [flags] [args]\n\n", noun)
	for _, c := range ops.Capabilities() {
		if c.Noun != noun {
			continue
		}
		argpart := ""
		if c.Args != "" {
			argpart = " " + c.Args
		}
		fmt.Fprintf(&b, "  %s %s%s\n        %s\n", noun, c.Verb, argpart, c.Summary)
	}
	fmt.Fprintf(&b, "\nflags: -n/--namespace, --context, --kubeconfig, -o table|json, --knowledge-root $HARMOSTES_KNOWLEDGE_DIR")
	if noun == "attempt" {
		b.WriteString("\nwait:  --timeout 30m, --interval 3s · logs: --tail 200")
	}
	if noun == "graph" {
		b.WriteString("\nquery: --target <id|term> --limit 40 --reverse --depth N --to <id|name|sha> --kinds k1,k2 --budget 6000 --files a,b --tests-only --fail · status <repo> · gc: --repo X --keep N --dry-run · env RIG_EXPECTED_SHA pins; RIG_REQUIRE_SHA=1 refuses unpinned")
	}
	return b.String()
}

// cmdResource dispatches one registry noun: verb validation and the
// unknown-verb suggestions are generated; routing calls the hand-written
// verb implementations.
func cmdResource(ctx context.Context, noun string, args []string, stdout, stderr io.Writer, newCore coreFactory) int {
	var g globals
	fs := flag.NewFlagSet(noun, flag.ContinueOnError)
	registerFlags(fs, &g)
	tail := fs.Int64("tail", 200, "log tail lines (0 = all)")
	timeout := fs.Duration("timeout", ops.DefaultWaitTimeout, "wait timeout")
	interval := fs.Duration("interval", ops.DefaultWaitPoll, "wait poll interval")
	fs.StringVar(&g.graphTarget, "target", "", "graph query: entity id/name (entity|deps|callers|callees|impact|path|implementations|unresolved) or search term (search)")
	fs.IntVar(&g.graphLimit, "limit", 40, "graph query: row cap (1..200)")
	fs.BoolVar(&g.graphReverse, "reverse", false, "graph query deps: incoming edges (blast radius)")
	fs.IntVar(&g.graphDepth, "depth", 0, "graph query impact: BFS depth 1..5 (default 2)")
	fs.StringVar(&g.graphTo, "to", "", "graph query path: destination entity id or exact name")
	fs.StringVar(&g.graphKinds, "kinds", "", "graph query: comma-separated edge-kind allowlist (default: every kind)")
	fs.IntVar(&g.graphBudget, "budget", 0, "graph query context: character budget for the payload (500..20000, default 6000)")
	fs.StringVar(&g.graphFiles, "files", "", "graph query affected: comma-separated changed paths (e.g. git diff --name-only)")
	fs.BoolVar(&g.graphTestsOnly, "tests-only", false, "graph query affected: keep only test entities (kind test, or *_test.* / test/ path)")
	fs.BoolVar(&g.graphFail, "fail", false, "graph query cycles: exit 1 when cycles are found (CI gate)")
	fs.StringVar(&g.graphRepo, "repo", "", "graph gc: limit to one repo (canonical identity, scope slug, or slug fold)")
	fs.IntVar(&g.graphKeep, "keep", 0, "graph gc: keep the newest N scopes per repo (required; or $HARMOSTES_KNOWLEDGE_RETENTION_KEEP)")
	fs.BoolVar(&g.graphDryRun, "dry-run", false, "graph gc: print the plan, delete nothing")

	rest, err := parseInterleaved(fs, args)
	if err != nil {
		return usageError(stderr, nounUsage(noun), "%v", err)
	}
	usage := nounUsage(noun)
	if len(rest) == 0 {
		return usageError(stderr, usage, "%s needs a verb (registry: %s)",
			noun, strings.Join(ops.VerbsFor(noun), "|"))
	}
	verb := rest[0]
	cap, ok := ops.Lookup(noun, verb)
	if !ok {
		return usageError(stderr, usage, "unknown %s verb %q (registry: %s)",
			noun, verb, strings.Join(ops.VerbsFor(noun), "|"))
	}

	core, err := buildCore(g, newCore)
	if err != nil {
		return fail(stderr, err)
	}
	positional := rest[1:]
	if argCount(cap) != -1 && len(positional) != argCount(cap) {
		return usageError(stderr, usage, "%s %s needs %s", noun, verb, cap.Args)
	}
	return routeVerb(ctx, noun, verb, core, g, positional, *tail, *timeout, *interval, stdout, stderr)
}

// argCount maps the registry's Args spec to expected positional count;
// -1 = variable (bracketed args).
func argCount(c ops.Capability) int {
	switch c.Args {
	case "":
		return 0
	case "[workflow]":
		return -1
	case "<name>":
		return 1
	case "<attempt> <run>":
		return 2
	default:
		return -1
	}
}
