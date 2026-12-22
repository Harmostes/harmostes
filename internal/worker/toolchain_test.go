package worker

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestToolchainBaselineInImage enforces the toolchain contract (#786): every
// name the kernel promises template plugins must appear in the worker image
// recipe. The Dockerfile is the image; this file is the contract; the test
// is the drift guard (the #606 skill-drift pattern: a documented guarantee
// that cannot fail guards nothing).
func TestToolchainBaselineInImage(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the test file")
	}
	// internal/worker/toolchain_test.go → repo root is two up.
	dockerfile := filepath.Join(filepath.Dir(thisFile), "..", "..", "Dockerfile.worker")
	raw, err := os.ReadFile(dockerfile)
	if err != nil {
		t.Fatalf("read %s: %v — the contract test must run from the repo checkout", dockerfile, err)
	}
	// Only the RUNTIME stage counts: the build stage (golang) carries its
	// own toolchain that never ships.
	stage := raw
	if i := strings.Index(string(raw), "FROM node:"); i >= 0 {
		stage = raw[i:]
	} else {
		t.Fatal("worker image runtime stage (FROM node:*) not found — the recipe changed shape; update the contract test")
	}
	for _, tool := range ToolchainBaseline {
		if !strings.Contains(string(stage), tool) {
			t.Errorf("toolchain baseline: %q is promised to template plugins but absent from the worker image's runtime stage — restore it or cut a release whose notes drop it", tool)
		}
	}
}

// TestWorkerImageShipsCLI pins the #1137 contract: the worker image must
// carry the `harmostes` CLI (`/usr/local/bin/harmostes`) — the scheduled
// knowledge retention CronJob in k8s-config invokes `harmostes graph gc`
// on that image, so a release image that ships only the worker/agent
// binaries would leave retention silently broken. Three files must agree:
// the dev image recipe, the release image recipe, and GoReleaser's worker
// docker build ids (the release image COPYs ${TARGETPLATFORM}/harmostes
// from the `cli` build).
func TestWorkerImageShipsCLI(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the test file")
	}
	root := filepath.Join(filepath.Dir(thisFile), "..", "..")

	dev, err := os.ReadFile(filepath.Join(root, "Dockerfile.worker"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dev), "./cmd/harmostes") {
		t.Error("Dockerfile.worker must build ./cmd/harmostes — the cluster-scheduled GC CronJob runs harmostes graph gc on the worker image")
	}
	if !strings.Contains(string(dev), "/usr/local/bin/harmostes\n") {
		t.Error("Dockerfile.worker must copy the CLI to /usr/local/bin/harmostes")
	}

	rel, err := os.ReadFile(filepath.Join(root, ".github", "Dockerfile.worker.release"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rel), "COPY ${TARGETPLATFORM}/harmostes ") || !strings.Contains(string(rel), "/usr/local/bin/harmostes\n") {
		t.Error("release worker Dockerfile must COPY ${TARGETPLATFORM}/harmostes to /usr/local/bin/harmostes")
	}

	gr, err := os.ReadFile(filepath.Join(root, ".github", "goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	dockers := strings.Index(string(gr), "\ndockers_v2:")
	if dockers < 0 {
		t.Fatal("goreleaser.yaml lost the dockers_v2 section")
	}
	section := string(gr)[dockers:]
	widx := strings.Index(section, "\n  - id: worker")
	if widx < 0 {
		t.Fatal("goreleaser.yaml lost the worker docker image")
	}
	window := section[widx:]
	if next := strings.Index(window[1:], "\n  - id: "); next > 0 {
		window = window[:next+1]
	}
	if !strings.Contains(window, "ids: [worker, agent, cli]") {
		t.Error("goreleaser.yaml worker image must stage the cli build (ids: [worker, agent, cli]) or the release image has no harmostes binary to COPY")
	}

	// Preview images build with the same release Dockerfile from a hand-made
	// context: it must build the CLI and copy it into the context too, or
	// every PR preview image build fails on the missing linux/amd64/harmostes.
	prev, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "preview-artifacts.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prev), "./cmd/harmostes") {
		t.Error("preview-artifacts.yml must build ./cmd/harmostes — the worker Dockerfile COPYs it")
	}
	if !strings.Contains(string(prev), "cp dist/linux/amd64/harmostes previewctx/linux/amd64/") {
		t.Error("preview-artifacts.yml must copy the harmostes CLI into the docker build context (the harmostes-* glob does not match it)")
	}
}
