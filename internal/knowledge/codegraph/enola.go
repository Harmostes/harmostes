package codegraph

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// BinaryName is the vendored worker-image binary (Dockerfile.worker, the
// enola block — registered in internal/worker's ToolchainBaseline so the
// drift test guards it).
const BinaryName = "enola"

// SnapshotDir is where enola writes a snapshot for a repo dir (its
// documented default output: <repo>/.enola/).
func SnapshotDir(repoDir string) string { return filepath.Join(repoDir, ".enola") }

// GenerateTimeout bounds one `enola --generate` run. A full-repo index is
// minutes-scale on the largest fleet repos and seconds-scale on normal
// ones; the bound is a runaway guard, not a tuning knob.
const GenerateTimeout = 10 * time.Minute

// Generate runs the pinned enola binary against a repo dir and returns the
// snapshot dir it wrote. A non-zero exit is a refusal (the integration
// doc's rule: do not ingest files already present from a failed run).
//
// Env is ENUMERATED by the caller (never inherited verbatim): the worker's
// agent-env boundary test mechanically fails any exec spawn that does not
// set cmd.Env. A nil env means a minimal PATH-only environment.
func Generate(ctx context.Context, bin, repoDir string, env []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, GenerateTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, "--generate", repoDir)
	cmd.Dir = repoDir
	cmd.Env = env
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("codegraph: enola --generate %s failed: %w (stderr: %s)", repoDir, err, strings.TrimSpace(stderr.String()))
	}
	dir := SnapshotDir(repoDir)
	if _, err := os.Stat(dir); err != nil {
		return "", fmt.Errorf("codegraph: enola exited 0 but wrote no snapshot dir %s: %w", dir, err)
	}
	return dir, nil
}
