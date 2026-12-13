// Component tier for the payload-file drawer (#1077 slice 3b): the fake
// forge serves the contents surface; here we pin the scaffold, the
// whitelist refusals, the absent-source posture, and the round trip
// listing → file content.
package ui_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Harmostes/harmostes/internal/ui"
	"github.com/Harmostes/harmostes/internal/ui/fixture"
)

// newDrawerServer is newProposeServer's wiring with the World handle
// exposed, so a test can clear the CR's spec.source (the absent-surface
// posture).
func newDrawerServer(t *testing.T) (*httptest.Server, *fakeForge, *fixture.World) {
	t.Helper()
	forge := &fakeForge{
		t:       t,
		secret:  "server-only-token",
		baseSHA: "basesha",
		blobSHA: "blobsha",
		mrURL:   "https://github.com/golden-owner/golden-repo/pull/7",
	}
	forgeSrv := httptest.NewServer(forge.handler())
	t.Cleanup(forgeSrv.Close)

	logger := discardLogger(t)
	world, err := fixture.NewWorld(fixtureNamespace, logger, "../../chart")
	if err != nil {
		t.Fatalf("fixture server: %v", err)
	}
	world.Server().SetTemplateSource(&ui.TemplateSource{Host: "github", APIBase: forgeSrv.URL})
	world.Server().SetSourceToken(forge.secret)
	ts := httptest.NewServer(world.Server().Routes())
	t.Cleanup(ts.Close)
	return ts, forge, world
}

func readAllBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestComponent_PayloadDrawerScaffold(t *testing.T) {
	ts, _, _ := newDrawerServer(t)
	doc := getAsFixtureUser(t, ts, "/templates/pr-review")

	roots := doc.Find("[data-testid='payload-root']")
	if roots.Length() != 2 {
		t.Fatalf("payload roots = %d, want 2 (tasks/ + plugins/)", roots.Length())
	}
	// Each root fetches its listing on first expand — htmx, once.
	if _, ok := doc.Find("[data-testid='payload-root'] summary").Attr("hx-get"); !ok {
		t.Error("payload root summary must carry the hx-get listing fetch")
	}
}

func TestComponent_PayloadSourceFilesEndpoint(t *testing.T) {
	ts, _, _ := newDrawerServer(t)
	req, _ := http.NewRequest("GET", ts.URL+"/templates/pr-review/source-files?dir=tasks", nil)
	req.Header.Set("X-Forwarded-User", "fixture-user")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("source-files?dir=tasks = %d, want 200", resp.StatusCode)
	}
	body := readAllBody(t, resp)
	if !strings.Contains(body, `data-root="tasks"`) || !strings.Contains(body, "tasks/pr-review.txt") {
		t.Errorf("listing fragment missing the entry:\n%s", body)
	}
	if !strings.Contains(body, "hx-get") {
		t.Error("file entries must carry the hx-get content fetch")
	}
}

func TestComponent_PayloadSourceFileContent(t *testing.T) {
	ts, _, _ := newDrawerServer(t)
	req, _ := http.NewRequest("GET", ts.URL+"/templates/pr-review/source-file?path=tasks/pr-review.txt", nil)
	req.Header.Set("X-Forwarded-User", "fixture-user")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("source-file = %d, want 200", resp.StatusCode)
	}
	body := readAllBody(t, resp)
	for _, want := range []string{"data-testid=\"payload-content\"", "fetch the PR", "post the verdict"} {
		if !strings.Contains(body, want) {
			t.Errorf("file fragment missing %q in:\n%s", want, body)
		}
	}
}

func TestComponent_PayloadRefusals(t *testing.T) {
	ts, _, _ := newDrawerServer(t)
	for _, tc := range []struct {
		path     string
		wantCode int
	}{
		{"/templates/pr-review/source-files?dir=scripts", http.StatusBadRequest},          // not a whitelisted root
		{"/templates/pr-review/source-file?path=../template.yaml", http.StatusBadRequest}, // traversal
		{"/templates/pr-review/source-file?path=/etc/passwd", http.StatusBadRequest},      // absolute
		{"/templates/pr-review/source-file?path=tasks/%2e%2e/secret", http.StatusBadRequest},
	} {
		req, _ := http.NewRequest("GET", ts.URL+tc.path, nil)
		req.Header.Set("X-Forwarded-User", "fixture-user")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.wantCode {
			t.Errorf("%s = %d, want %d", tc.path, resp.StatusCode, tc.wantCode)
		}
	}
}

func TestComponent_PayloadAbsentSource(t *testing.T) {
	ts, _, world := newDrawerServer(t)
	if err := world.ClearTemplateSource("pr-review"); err != nil {
		t.Fatal(err)
	}
	doc := getAsFixtureUser(t, ts, "/templates/pr-review")
	if doc.Find("[data-testid='payload-absent']").Length() != 1 {
		t.Error("page must state the absent-source posture when the CR names no repo")
	}
	if doc.Find("[data-testid='payload-root']").Length() != 0 {
		t.Error("no roots may render without a source")
	}
	req, _ := http.NewRequest("GET", ts.URL+"/templates/pr-review/source-files?dir=tasks", nil)
	req.Header.Set("X-Forwarded-User", "fixture-user")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Errorf("source-files without a declared source = %d, want 501 (absent surface, not an error)", resp.StatusCode)
	}
}
