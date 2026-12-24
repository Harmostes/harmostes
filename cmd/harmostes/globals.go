package main

import (
	"flag"
	"io"
	"os"

	"github.com/Harmostes/harmostes/internal/ops"
)

// globals carries the flags every command shares. Registered into each
// subcommand's FlagSet so `harmostes attempt list -n x` parses naturally;
// one set per command keeps flag errors attributable.
type globals struct {
	namespace     string
	context       string
	kubeconfig    string
	output        string
	knowledgeRoot string

	// graph query flags (registered per-FlagSet in cmdResource, like
	// --tail/--timeout — the struct is shared, the registration is the
	// noun's).
	graphTarget    string
	graphLimit     int
	graphReverse   bool
	graphDepth     int
	graphTo        string
	graphKinds     string
	graphBudget    int
	graphFiles     string
	graphTestsOnly bool
	graphFail      bool
	graphRepo      string
	graphKeep      int
	graphDryRun    bool
}

func registerFlags(fs *flag.FlagSet, g *globals) {
	fs.StringVar(&g.namespace, "namespace", "", "namespace to operate in (default: kubeconfig context)")
	fs.StringVar(&g.namespace, "n", "", "namespace to operate in (default: kubeconfig context)")
	fs.StringVar(&g.context, "context", "", "kubeconfig context (default: current)")
	fs.StringVar(&g.kubeconfig, "kubeconfig", "", "kubeconfig path (default: $KUBECONFIG / ~/.kube/config)")
	fs.StringVar(&g.output, "output", "table", "output format: table | json")
	fs.StringVar(&g.output, "o", "table", "output format: table | json")
	fs.StringVar(&g.knowledgeRoot, "knowledge-root", "", "co-located Knowledge Store root (default: $HARMOSTES_KNOWLEDGE_DIR) — graph query only")
}

// buildCore constructs the ops core from the parsed globals.
func buildCore(g globals, newCore coreFactory) (*ops.Core, error) {
	knowledgeDir := g.knowledgeRoot
	if knowledgeDir == "" {
		knowledgeDir = os.Getenv("HARMOSTES_KNOWLEDGE_DIR")
	}
	return newCore(ops.Config{
		Kubeconfig:   g.kubeconfig,
		Context:      g.context,
		Namespace:    g.namespace,
		KnowledgeDir: knowledgeDir,
	})
}

// usageError prints a usage message and returns the usage exit code.
func usageError(stderr io.Writer, usage string, format string, a ...any) int {
	sayf(stderr, format, a...)
	sayln(stderr, "")
	sayln(stderr, usage)
	return 2
}
