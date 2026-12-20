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
// `--out` is a CLUSTER-mode flag: enola refuses it for a single-repository
// index ("--out names a cluster's directory, and this run indexes one
// repository, which writes to its own .enola" — found live on the first
// dev code-graph run). So `--out` is passed only when the caller's target
// differs from the single-repo default <repo>/.enola — the cluster case,
// where enola would otherwise scatter to its own default dir. For the
// single-repo default the flag is omitted and enola writes <repo>/.enola.
// The dir must not exist beforehand with content (enola refuses to
// overwrite a live graph dir).
//
// Env is ENUMERATED by the caller (never inherited verbatim): the worker's
// agent-env boundary test mechanically fails any exec spawn that does not
// set cmd.Env. A nil env means a minimal PATH-only environment.
func Generate(ctx context.Context, bin, repoDir, outDir string, env []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, GenerateTimeout)
	defer cancel()

	args := []string{"--generate", repoDir}
	if outDir != "" && filepath.Clean(outDir) != filepath.Clean(SnapshotDir(repoDir)) {
		args = append(args, "--out", outDir)
	} else {
		outDir = SnapshotDir(repoDir)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = repoDir
	cmd.Env = env
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("codegraph: enola --generate %s failed: %w (stderr: %s)", repoDir, err, strings.TrimSpace(stderr.String()))
	}
	if _, err := os.Stat(outDir); err != nil {
		return "", fmt.Errorf("codegraph: enola exited 0 but wrote no snapshot dir %s: %w", outDir, err)
	}
	return outDir, nil
}
