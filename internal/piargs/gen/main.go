// Command gen renders the extension single-source into its consumed form
// (#339): the checked-in JSON artifact (extensions.json — the machine form
// tests and drift checks compare against). Run: go generate ./internal/piargs
//
// It once ALSO materialized a generated block into the standalone
// harmostes.py primitive; that consumer is gone (#1020 — the primitive
// retired, cmd/harmostes-agent is the only task→gate→feedback entry point).
package main

import (
	"fmt"
	"os"

	"github.com/Harmostes/harmostes/internal/piargs"
)

func main() {
	json, err := piargs.RenderExtensions()
	if err != nil {
		fmt.Fprintln(os.Stderr, "render:", err)
		os.Exit(1)
	}
	if err := os.WriteFile("extensions.json", json, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "write extensions.json:", err)
		os.Exit(1)
	}
}
