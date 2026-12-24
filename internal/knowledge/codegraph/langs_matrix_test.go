package codegraph

// langs_matrix_test.go — the enola language/framework coverage matrix
// (#1136). One tiny fixture repo per language/framework the fleet relies
// on, run through the SAME code path production uses (Generate →
// LoadSnapshotDir), asserting what the extractor actually produces:
//
//   - at least one entity carrying the language (props.language)
//   - the representative fact kinds of that language
//   - a cross-file relation (a reference whose endpoints live in
//     different files) — where the fixture's format has files to link
//   - the EXACT fact-kind and relation-kind VOCABULARY the fixture
//     produces: a new or vanished kind (an enola bump changing what the
//     graph means) fails the matrix until the expectations are updated
//     deliberately, next to the pin bump.
//
// The test needs the pinned enola binary (ENOLA_BIN or enola on PATH);
// without it the coverage assertions are SKIPPED with a note — CI runs
// them in the `enola-matrix` job, which downloads the SAME pinned
// version/checksum the worker Dockerfiles use (Dockerfile.worker's
// enola block is the single source of the version; the job derives it).
// TestEnolaLanguageMatrixTable validates the expectations themselves and
// the fixture/directory parity WITHOUT the binary, so a malformed row or
// an orphan fixture fails in the normal unit tier too.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// langMatrixRow is one fixture's checked-in expectations.
type langMatrixRow struct {
	Name      string   // fixture dir under testdata/langs (also the repo label enola stamps)
	Language  string   // enola's props.language value on at least one entity
	WantKinds []string // representative fact kinds the fixture must produce
	FactKinds []string // exact fact-kind vocabulary (sorted, no duplicates)
	RelKinds  []string // exact relation-kind vocabulary (sorted, no duplicates)
	CrossFile bool     // must produce ≥1 relation whose endpoints are in different files
}

// langMatrix is the coverage table. Update it WITH an enola pin bump (the
// matrix fails until the new vocabulary is recorded here, and the wiki's
// Code-Graph-Coverage page mirrors this table).
var langMatrix = []langMatrixRow{
	{
		Name: "go", Language: "go",
		WantKinds: []string{"module", "symbol", "dependency"},
		FactKinds: []string{"dependency", "extraction", "module", "symbol"},
		RelKinds:  []string{"calls", "declares", "imports", "instantiates"},
		CrossFile: true,
	},
	{
		Name: "typescript", Language: "typescript",
		WantKinds: []string{"module", "symbol"},
		FactKinds: []string{"dependency", "extraction", "file_ref", "module", "symbol"},
		RelKinds:  []string{"calls", "declares", "imports"},
		CrossFile: true,
	},
	{
		// enola labels JavaScript entities language=typescript (one TS/JS
		// extractor) — recorded here as it actually is, not as hoped.
		Name: "javascript", Language: "typescript",
		WantKinds: []string{"module", "symbol", "file_ref"},
		FactKinds: []string{"dependency", "extraction", "file_ref", "module", "symbol"},
		RelKinds:  []string{"calls", "declares", "imports"},
		CrossFile: true,
	},
	{
		Name: "python", Language: "python",
		WantKinds: []string{"module", "symbol"},
		FactKinds: []string{"dependency", "file_ref", "module", "symbol"},
		RelKinds:  []string{"calls", "declares", "imports", "instantiates"},
		CrossFile: true,
	},
	{
		Name: "rust", Language: "rust",
		WantKinds: []string{"module", "symbol"},
		FactKinds: []string{"extraction", "module", "symbol"},
		RelKinds:  []string{"calls", "declares"},
		CrossFile: true,
	},
	{
		Name: "java", Language: "java",
		WantKinds: []string{"module", "symbol"},
		FactKinds: []string{"module", "symbol"},
		RelKinds:  []string{"declares", "instantiates"},
		CrossFile: true,
	},
	{
		Name: "csharp", Language: "csharp",
		WantKinds: []string{"module", "symbol"},
		FactKinds: []string{"module", "symbol"},
		RelKinds:  []string{"calls", "declares", "instantiates"},
		CrossFile: true,
	},
	{
		Name: "ruby", Language: "ruby",
		WantKinds: []string{"module", "symbol"},
		FactKinds: []string{"dependency", "extraction", "file_ref", "module", "symbol"},
		RelKinds:  []string{"calls", "declares", "imports", "instantiates"},
		CrossFile: true,
	},
	{
		Name: "terraform", Language: "hcl",
		WantKinds: []string{"module", "symbol"},
		FactKinds: []string{"module", "symbol"},
		RelKinds:  []string{"declares", "depends_on"},
		CrossFile: true,
	},
	{
		Name: "kubernetes", Language: "kubernetes",
		WantKinds: []string{"module", "symbol"},
		FactKinds: []string{"module", "symbol"},
		RelKinds:  []string{"declares", "depends_on"},
		CrossFile: true,
	},
	{
		// A single-file spec: routes declare their module, no cross-file
		// reference exists to assert (an external $ref does not create one
		// in enola v0.5.8) — recorded honestly rather than faking a link.
		Name: "openapi", Language: "openapi",
		WantKinds: []string{"route"},
		FactKinds: []string{"route"},
		RelKinds:  []string{"declares"},
		CrossFile: false,
	},
}

// TestEnolaLanguageMatrixTable validates the expectations table and the
// fixture/directory parity — no binary needed, so the unit tier always
// catches a malformed row, a duplicate/unsorted vocabulary or an orphan
// fixture.
func TestEnolaLanguageMatrixTable(t *testing.T) {
	seen := map[string]bool{}
	for _, row := range langMatrix {
		if row.Name == "" {
			t.Fatal("langMatrix row with empty Name")
		}
		if seen[row.Name] {
			t.Fatalf("langMatrix: duplicate fixture row %q", row.Name)
		}
		seen[row.Name] = true
		if row.Language == "" {
			t.Errorf("%s: Language is required (the props.language value the fixture must produce)", row.Name)
		}
		if len(row.WantKinds) == 0 || len(row.FactKinds) == 0 || len(row.RelKinds) == 0 {
			t.Errorf("%s: WantKinds, FactKinds and RelKinds are all required", row.Name)
		}
		for _, list := range [][]string{row.FactKinds, row.RelKinds} {
			if !sort.StringsAreSorted(list) {
				t.Errorf("%s: vocabulary lists must be sorted: %v", row.Name, list)
			}
			for i := 1; i < len(list); i++ {
				if list[i] == list[i-1] {
					t.Errorf("%s: duplicate vocabulary entry %q", row.Name, list[i])
				}
			}
		}
		inVocab := map[string]bool{}
		for _, k := range row.FactKinds {
			inVocab[k] = true
		}
		for _, k := range row.WantKinds {
			if !inVocab[k] {
				t.Errorf("%s: WantKinds %q is not in the recorded FactKinds %v", row.Name, k, row.FactKinds)
			}
		}
	}
	// Every fixture directory has a row and every row has a fixture — an
	// added or removed fixture must be a deliberate table edit.
	entries, err := os.ReadDir(filepath.Join("testdata", "langs"))
	if err != nil {
		t.Fatalf("read testdata/langs: %v", err)
	}
	dirs := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() {
			dirs[e.Name()] = true
			if !seen[e.Name()] {
				t.Errorf("fixture testdata/langs/%s has no langMatrix row — record its expectations or drop it", e.Name())
			}
		}
	}
	for name := range seen {
		if !dirs[name] {
			t.Errorf("langMatrix row %q has no fixture directory testdata/langs/%s", name, name)
		}
	}
}

// TestEnolaLanguageMatrix runs the coverage matrix against the pinned
// enola binary: for every fixture, Generate → LoadSnapshotDir → assert
// the language, the representative kinds, a cross-file relation where the
// format has one, and the exact vocabulary.
func TestEnolaLanguageMatrix(t *testing.T) {
	bin := os.Getenv("ENOLA_BIN")
	if bin == "" {
		found, err := exec.LookPath(BinaryName)
		if err != nil {
			t.Skip("enola not on PATH and ENOLA_BIN unset — the coverage matrix runs in CI's enola-matrix job (it downloads the pinned version/checksum); locally run with ENOLA_BIN=<enola-v0.5.8 binary> go test ./internal/knowledge/codegraph/ -run TestEnolaLanguageMatrix -v")
		}
		bin = found
	}

	for _, row := range langMatrix {
		t.Run(row.Name, func(t *testing.T) {
			// The fixture is copied into a dir NAMED after the row: enola
			// stamps the directory basename as the repo label, which the
			// fact ids hash — a random temp dir name would make ids
			// nondeterministic across runs.
			base := matrixTempDir(t)
			repoDir := filepath.Join(base, row.Name)
			copyLangFixtureTo(t, row.Name, repoDir)
			home := filepath.Join(base, "home")
			if err := os.MkdirAll(home, 0o755); err != nil {
				t.Fatalf("create home: %v", err)
			}
			env := []string{
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + home,
				"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
			}
			out, err := Generate(context.Background(), bin, repoDir, "", env)
			if err != nil {
				t.Fatalf("generate %s: %v", row.Name, err)
			}
			snap, err := LoadSnapshotDir(out)
			if err != nil {
				t.Fatalf("load snapshot: %v", err)
			}
			byID := make(map[string]Fact, len(snap.Facts))
			factKinds := map[string]bool{}
			relKinds := map[string]bool{}
			langSeen := map[string]bool{}
			hasLang := false
			crossFile := false
			// Pass 1: index every fact before resolving targets — a
			// relation may point at a fact that appears later in the
			// file (cross-file links are order-independent).
			for _, f := range snap.Facts {
				byID[f.ID] = f
				factKinds[f.Kind] = true
				if l, ok := f.Props["language"].(string); ok {
					langSeen[l] = true
					if l == row.Language {
						hasLang = true
					}
				}
			}
			// Pass 2: vocabulary + cross-file assertion. A module fact's
			// file is the directory that owns it, so its structural
			// declares→module edge always "differs in file" without being
			// a cross-file reference: exclude module targets — cross-file
			// means a real peer link (calls/imports/instantiates/…).
			for _, f := range snap.Facts {
				for _, r := range f.Relations {
					relKinds[r.Kind] = true
					target, ok := byID[r.TargetID]
					if !ok || r.TargetID == "" || f.File == "" || target.File == "" {
						continue
					}
					if target.Kind == "module" {
						continue
					}
					if f.File != target.File {
						crossFile = true
					}
				}
			}
			if !hasLang {
				t.Errorf("no entity carries language=%q (languages seen: %v)", row.Language, sortedKeys(langSeen))
			}
			for _, k := range row.WantKinds {
				if !factKinds[k] {
					t.Errorf("missing representative fact kind %q (got: %v)", k, sortedKeys(factKinds))
				}
			}
			if got, want := sortedKeys(factKinds), row.FactKinds; !equalStrings(got, want) {
				t.Errorf("fact-kind vocabulary drift: got %v, expected %v — an enola change to what the graph means; update langMatrix deliberately with the pin bump", got, want)
			}
			if got, want := sortedKeys(relKinds), row.RelKinds; !equalStrings(got, want) {
				t.Errorf("relation-kind vocabulary drift: got %v, expected %v — update langMatrix deliberately with the pin bump", got, want)
			}
			if row.CrossFile && !crossFile {
				t.Errorf("no cross-file relation produced — the fixture's languages no longer link files (got relations: %v)", sortedKeys(relKinds))
			}
			if !row.CrossFile && crossFile {
				t.Errorf("unexpected cross-file relation (row declares CrossFile=false) — the fixture changed meaning; update langMatrix")
			}
		})
	}
}

// copyLangFixture copies testdata/langs/<name> to <t.TempDir()>/<name>,
// preserving the directory name (the repo label enola stamps and hashes
// into fact ids).
// matrixTempDir creates one matrix subtest's workspace and removes it in
// cleanup with a short retry: the enola process can still be flushing
// files as the subtest returns, and racing t.TempDir's RemoveAll made
// random rows fail with "directory not empty" (flaky in the enola-matrix
// CI job — #1136 follow-up).
func matrixTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "enola-matrix-")
	if err != nil {
		t.Fatalf("matrix temp dir: %v", err)
	}
	t.Cleanup(func() {
		for i := 0; i < 40; i++ {
			if err := os.RemoveAll(dir); err == nil {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
	})
	return dir
}

func copyLangFixtureTo(t *testing.T, name, dst string) {
	t.Helper()
	src := filepath.Join("testdata", "langs", name)
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
	if err != nil {
		t.Fatalf("copy fixture %s: %v", name, err)
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
