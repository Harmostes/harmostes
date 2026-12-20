// Package wiki is the deterministic structural importer for the human
// wiki layer (ADR-0028 §3): the wiki repo is a serialized knowledge graph —
// files are nodes, directory structure is the ontology, frontmatter is
// attributes, wikilinks / See-Also links are edges, and the catalog page
// (index.md / Home.md / _Sidebar.md) is the catalog.
//
// Import is a PARSER, not a model: no LLM, no inference, millisecond
// re-imports, exact. Same checkout, same snapshot, same digest — so a
// re-import is upsert, not append.
//
// Two wiki dialects exist in the fleet and both are tolerated: the
// llm-wiki-core layout (typed directories entities/|concepts/|guides/|
// reference/, YAML frontmatter, .md-extension markdown links, index.md
// catalog) and the flat GitHub-wiki layout (pages at the root, no
// frontmatter, extension-less ./Page links, Home.md + _Sidebar.md
// catalogs).
package wiki

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Relation kinds the importer writes. Exported so the validator and any
// read surface name the same edges.
const (
	// RelLinks is a link written in the page body.
	RelLinks = "links"
	// RelSeeAlso is a link in the page's See-Also section.
	RelSeeAlso = "see-also"
	// RelCatalogues is a catalog page's entry pointing at a page.
	RelCatalogues = "catalogues"
)

// StructuralKinds are the relation kinds one import OWNS: a re-import
// replaces them wholesale (prune-not-in-snapshot), because the snapshot IS
// the edge set for these kinds.
var StructuralKinds = []string{RelLinks, RelSeeAlso, RelCatalogues}

// EntityIDPrefix namespaces every wiki page entity ("wiki/Home",
// "wiki/entities/talos").
const EntityIDPrefix = "wiki/"

// Link is one parsed outbound link. TargetID is "" when the link does not
// resolve to a page in the snapshot — a dead link, surfaced by the
// validator, never written as a store edge.
type Link struct {
	Kind     string // RelLinks | RelSeeAlso | RelCatalogues
	Raw      string // the target text as written (post-trim, pre-resolution)
	TargetID string // resolved entity ID; "" = dead link
}

// Page is one markdown page of the checkout.
type Page struct {
	// ID is the stable entity id: "wiki/" + the page path (relative to the
	// pages root, extension-less). Stable across re-imports — upsert, not
	// append.
	ID string
	// Path is the page's path relative to the checkout root (slash
	// separated, with extension) — the file the entity came from.
	Path string
	Name string
	Kind string
	// Description is the first body paragraph (whitespace-collapsed,
	// capped) — the text the lexical tier indexes.
	Description string
	// Attributes holds the frontmatter as flattened strings (scalars
	// as-is, scalar lists comma-joined).
	Attributes map[string]string
	// FrontmatterErr is non-empty when the page opened with a `---` block
	// that did not parse as a YAML mapping. The import still runs (the
	// page's links and title are recoverable); the gate reports it.
	FrontmatterErr string
	// Catalog marks a catalog page (index.md / Home.md / _Sidebar.md).
	Catalog bool
	Links   []Link
}

// Snapshot is one parsed wiki checkout.
type Snapshot struct {
	// Pages is sorted by ID.
	Pages []Page
	// PagesRoot is the relative page root actually used ("" = checkout
	// root, "wiki" = the llm-wiki layout).
	PagesRoot string
	// ContentSHA is the deterministic digest of the parsed content — the
	// importer's Provenance.InputSHA.
	ContentSHA string
}

// Page returns the page with the given ID.
func (s *Snapshot) Page(id string) (Page, bool) {
	i := sort.Search(len(s.Pages), func(i int) bool { return s.Pages[i].ID >= id })
	if i < len(s.Pages) && s.Pages[i].ID == id {
		return s.Pages[i], true
	}
	return Page{}, false
}

// CatalogPages returns the catalog pages (sorted, deterministic).
func (s *Snapshot) CatalogPages() []Page {
	var out []Page
	for _, p := range s.Pages {
		if p.Catalog {
			out = append(out, p)
		}
	}
	return out
}

// DeadLink is one unresolved link in the snapshot.
type DeadLink struct {
	PageID string
	Kind   string
	Target string
}

// DeadLinks returns every unresolved link, in page order (deterministic).
func (s *Snapshot) DeadLinks() []DeadLink {
	var out []DeadLink
	for _, p := range s.Pages {
		for _, l := range p.Links {
			if l.TargetID == "" {
				out = append(out, DeadLink{PageID: p.ID, Kind: l.Kind, Target: l.Raw})
			}
		}
	}
	return out
}

// PagesRoot resolves the page root for a checkout: an explicit override
// wins; empty means the llm-wiki layout when <dir>/wiki is a directory,
// else the checkout root (the flat GitHub-wiki layout).
func PagesRoot(dir, root string) string {
	root = strings.Trim(strings.TrimSpace(root), "/")
	if root != "" {
		return root
	}
	if fi, err := os.Stat(filepath.Join(dir, "wiki")); err == nil && fi.IsDir() {
		return "wiki"
	}
	return ""
}

// IsCatalogFile reports whether a file name is a wiki catalog page
// (index.md / Home.md / _Sidebar.md — case-insensitive stem).
func IsCatalogFile(name string) bool {
	switch strings.ToLower(strings.TrimSuffix(path.Base(name), path.Ext(name))) {
	case "index", "home", "_sidebar":
		return true
	}
	return false
}

// IsPageFile reports whether a path under the pages root is a wiki page:
// markdown only, never the agent/readme/log meta files, never inside a
// hidden or generated directory.
func IsPageFile(rel string) bool {
	if !strings.HasSuffix(strings.ToLower(rel), ".md") {
		return false
	}
	segs := strings.Split(rel, "/")
	for _, seg := range segs[:len(segs)-1] {
		if strings.HasPrefix(seg, ".") || seg == "raw" || seg == "node_modules" {
			return false
		}
	}
	base := segs[len(segs)-1]
	switch strings.ToLower(base) {
	case "readme.md", "agents.md", "claude.md", "log.md":
		return false
	}
	return true
}

var (
	// wikilinkRX matches [[Target]], [[Target|alias]] and [[Target#anchor]].
	wikilinkRX = regexp.MustCompile(`\[\[([^\]|#]+)(?:[#|][^\]]*)?\]\]`)
	// mdlinkRX matches [text](target) with optional title. Images are
	// excluded in code (a '!' immediately before the '[').
	mdlinkRX = regexp.MustCompile(`\[([^\]\[]*?)\]\(\s*([^)\s]+)(?:\s+"[^"]*")?\s*\)`)
	// seeAlsoRX matches the See-Also heading (case-insensitive, any level 2).
	seeAlsoRX = regexp.MustCompile(`(?i)^##\s+see\s+also\b`)
	// h2RX matches any other level-2 heading (a section boundary).
	h2RX = regexp.MustCompile(`^##\s`)
	// h1RX matches the title heading.
	h1RX = regexp.MustCompile(`^#\s+(.*)$`)
)

// frontmatterSplit splits a `---` fenced YAML frontmatter block off the
// body. Returns hasBlock=false when the file does not open with `---`.
func frontmatterSplit(content string) (block string, body string, has bool) {
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return "", norm, false
	}
	rest := norm[len("---\n"):]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return "", norm, false
	}
	block = rest[:end]
	body = rest[end+len("\n---"):]
	body = strings.TrimPrefix(body, "\n")
	return block, body, true
}

// flattenFrontmatter converts a parsed YAML mapping into the store's flat
// attribute map: scalars stringified, scalar lists comma-joined, anything
// nested skipped (frontmatter is attribute-shaped by convention).
func flattenFrontmatter(m map[string]any) map[string]string {
	attrs := make(map[string]string, len(m))
	for k, v := range m {
		switch t := v.(type) {
		case nil:
			// empty value: no attribute
		case string:
			attrs[k] = t
		case bool, int, int64, uint64, float64:
			attrs[k] = fmt.Sprint(t)
		case []any:
			parts := make([]string, 0, len(t))
			for _, it := range t {
				switch e := it.(type) {
				case string:
					parts = append(parts, e)
				case bool, int, int64, uint64, float64:
					parts = append(parts, fmt.Sprint(e))
				}
			}
			if len(parts) > 0 {
				attrs[k] = strings.Join(parts, ",")
			}
		}
	}
	return attrs
}

// stripFences drops fenced code blocks (``` or ~~~ …) so link syntax
// inside code samples is never parsed as a link.
func stripFences(content string) string {
	var b strings.Builder
	inFence := false
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// stripInlineCode blanks inline code spans (`…`, “…“) so link syntax
// quoted as code is never parsed as a link. Simple scanner: a run of n
// backticks opens a span closed by the next run of exactly n backticks.
func stripInlineCode(line string) string {
	var b strings.Builder
	i := 0
	for i < len(line) {
		if line[i] != '`' {
			b.WriteByte(line[i])
			i++
			continue
		}
		// count opening backticks
		n := 0
		for i+n < len(line) && line[i+n] == '`' {
			n++
		}
		delim := line[i : i+n]
		rest := line[i+n:]
		j := strings.Index(rest, delim)
		if j < 0 {
			// unclosed: literal text
			b.WriteString(delim)
			i += n
			continue
		}
		// skip the span entirely (replace with a space so tokens do not glue)
		b.WriteByte(' ')
		i += n + j + n
	}
	return b.String()
}

// seeAlsoSection returns the index range [start,end) of the See-Also
// section in lines, or ok=false when the page has none.
func seeAlsoSection(lines []string) (start, end int, ok bool) {
	start = -1
	for i, line := range lines {
		if seeAlsoRX.MatchString(strings.TrimSpace(line)) {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return 0, 0, false
	}
	end = len(lines)
	for i := start; i < len(lines); i++ {
		if h2RX.MatchString(strings.TrimSpace(lines[i])) {
			end = i
			break
		}
	}
	return start, end, true
}

// rawTargets extracts every link target from a body chunk, with its
// position (line index) so the See-Also split can classify them. Fenced
// code must already be stripped.
func rawTargets(lines []string) []rawTarget {
	var out []rawTarget
	for i, line := range lines {
		line = stripInlineCode(line)
		for _, m := range wikilinkRX.FindAllStringSubmatch(line, -1) {
			out = append(out, rawTarget{line: i, raw: strings.TrimSpace(m[1])})
		}
		// markdown links: skip images (preceded by '!') and non-page
		// extensions handled in normalizeTarget.
		for _, m := range mdlinkRX.FindAllStringSubmatchIndex(line, -1) {
			if m[0] > 0 && line[m[0]-1] == '!' {
				continue
			}
			raw := strings.TrimSpace(line[m[4]:m[5]])
			out = append(out, rawTarget{line: i, raw: raw})
		}
	}
	return out
}

type rawTarget struct {
	line int
	raw  string
}

// normalizeTarget folds a link target to a checkout-relative path
// candidate and reports whether it is an internal page-ish link at all.
// External URLs, anchors and non-markdown asset targets are skipped
// (ok=false).
func normalizeTarget(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if i := strings.IndexAny(s, "#?"); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return "", false
	}
	if strings.HasPrefix(strings.ToLower(s), "http://") || strings.HasPrefix(strings.ToLower(s), "https://") ||
		strings.HasPrefix(strings.ToLower(s), "mailto:") || strings.HasPrefix(s, "//") {
		return "", false
	}
	if u, err := url.PathUnescape(s); err == nil {
		s = u
	}
	if assetExts[strings.ToLower(path.Ext(s))] {
		// A file link (image/json/...): not part of the page graph. Any
		// other extension — or none — is a page-ish target: a dotted page
		// name (./v1.2-notes) is a title, not an asset.
		return "", false
	}
	return s, true
}

// assetExts are the link-target extensions that name FILES, never wiki
// pages. Deliberately a small blacklist, not "anything that is not .md":
// a page named v1.2-notes is linked as ./v1.2-notes, and path.Ext calls
// ".2-notes" an extension.
var assetExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true,
	".webp": true, ".ico": true, ".pdf": true, ".json": true, ".yaml": true,
	".yml": true, ".toml": true, ".c4": true, ".txt": true, ".csv": true,
	".html": true, ".zip": true, ".gz": true, ".tar": true, ".mmd": true,
	".db": true, ".jsonl": true,
}

// trimMD strips a markdown extension only — never an arbitrary "extension"
// that is really part of a dotted page name.
func trimMD(p string) string {
	if strings.HasSuffix(strings.ToLower(p), ".md") {
		return p[:len(p)-3]
	}
	return p
}

// Parse reads a wiki checkout into a Snapshot. dir is the checkout root;
// root is the optional page root override (see PagesRoot).
func Parse(dir, root string) (*Snapshot, error) {
	if fi, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("wiki: checkout dir %s: %w", dir, err)
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("wiki: checkout dir %s is not a directory", dir)
	}
	pagesRoot := PagesRoot(dir, root)
	walkRoot := dir
	if pagesRoot != "" {
		walkRoot = filepath.Join(dir, filepath.FromSlash(pagesRoot))
		if fi, err := os.Stat(walkRoot); err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("wiki: pages root %q does not exist under %s", pagesRoot, dir)
		}
	}

	// Collect the page files (root-relative, slash-separated). The whole
	// checkout's file set is collected in the same walk: a link to an
	// existing NON-page file (a raw/ source document, an asset) is not a
	// wiki page link at all — neither an edge nor a dead link.
	var files []string
	allFiles := map[string]bool{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if p != dir && (strings.HasPrefix(name, ".") || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		allFiles[filepath.ToSlash(rel)] = true
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("wiki: walk %s: %w", dir, err)
	}
	err = filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if p != walkRoot && (strings.HasPrefix(name, ".") || name == "raw" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if IsPageFile(rel) {
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("wiki: walk %s: %w", dir, err)
	}
	// The llm-wiki layout keeps the catalog at the repo root while pages
	// live under wiki/: include that catalog file as a page.
	if pagesRoot != "" {
		if _, err := os.Stat(filepath.Join(dir, "index.md")); err == nil {
			// root-relative already, and IsPageFile("index.md") is true
			files = append(files, "index.md")
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("wiki: no markdown pages found under %s (pages root %q) — refusing an empty snapshot", dir, pagesRoot)
	}
	sort.Strings(files)

	type parsed struct {
		page    Page
		content []byte
	}
	var items []parsed
	// byPath maps checkout-relative path (with and without extension) → id.
	byPath := map[string]string{}
	// byStem maps the page's basename stem (lowercased) → id, for bare
	// [[Page]] / [x](./Page) links.
	byStem := map[string]string{}

	for _, rel := range files {
		raw, rerr := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if rerr != nil {
			return nil, fmt.Errorf("wiki: read %s: %w", rel, rerr)
		}
		idPath := rel
		if pagesRoot != "" && strings.HasPrefix(rel, pagesRoot+"/") {
			idPath = strings.TrimPrefix(rel, pagesRoot+"/")
		}
		idPath = trimMD(idPath)
		id := EntityIDPrefix + idPath

		page, perr := parsePage(id, rel, string(raw))
		if perr != nil {
			return nil, fmt.Errorf("wiki: page %s: %w", rel, perr)
		}
		items = append(items, parsed{page: page, content: raw})

		byPath[rel] = id
		byPath[trimMD(rel)] = id
		stem := strings.ToLower(trimMD(path.Base(rel)))
		if _, dup := byStem[stem]; !dup {
			byStem[stem] = id
		}
		if pagesRoot != "" && strings.HasPrefix(rel, pagesRoot+"/") {
			// also index the path relative to the pages root
			sub := strings.TrimPrefix(rel, pagesRoot+"/")
			byPath[sub] = id
			byPath[trimMD(sub)] = id
		}
	}

	// Resolve links now that every page is indexed.
	pages := make([]Page, 0, len(items))
	h := sha256.New()
	for _, it := range items {
		p := it.page
		kept := p.Links[:0]
		for _, l := range p.Links {
			id, isLink := resolveLink(l, p.Path, byPath, byStem, allFiles)
			if !isLink {
				continue
			}
			l.TargetID = id
			kept = append(kept, l)
		}
		p.Links = kept
		// Dedupe on (kind, resolved/raw target) and sort — the snapshot
		// must not depend on source link order.
		seen := map[string]bool{}
		var deduped []Link
		for _, l := range p.Links {
			key := l.Kind + "\x00" + l.TargetID + "\x00" + l.Raw
			if l.TargetID != "" {
				key = l.Kind + "\x00" + l.TargetID
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			deduped = append(deduped, l)
		}
		sort.Slice(deduped, func(i, j int) bool {
			a, b := deduped[i], deduped[j]
			if a.Kind != b.Kind {
				return a.Kind < b.Kind
			}
			return a.TargetID+a.Raw < b.TargetID+b.Raw
		})
		p.Links = deduped
		pages = append(pages, p)

		// digest: path + content hash, sorted by path below
		h.Write([]byte(p.Path))
		h.Write([]byte{0})
		sum := sha256.Sum256(it.content)
		h.Write(sum[:])
		h.Write([]byte{'\n'})
	}
	sort.Slice(pages, func(i, j int) bool { return pages[i].ID < pages[j].ID })

	return &Snapshot{
		Pages:      pages,
		PagesRoot:  pagesRoot,
		ContentSHA: hex.EncodeToString(h.Sum(nil)),
	}, nil
}

// parsePage parses one page body: frontmatter, title, description and the
// raw (unresolved) links with their classification (body vs See-Also vs
// catalog).
func parsePage(id, relPath, content string) (Page, error) {
	p := Page{
		ID:         id,
		Path:       relPath,
		Kind:       "page",
		Catalog:    IsCatalogFile(relPath),
		Attributes: map[string]string{},
	}
	block, body, has := frontmatterSplit(content)
	if has {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(block), &m); err != nil {
			p.FrontmatterErr = err.Error()
		} else {
			p.Attributes = flattenFrontmatter(m)
			if t, ok := p.Attributes["title"]; ok && strings.TrimSpace(t) != "" {
				p.Name = strings.TrimSpace(t)
			}
			if t, ok := p.Attributes["type"]; ok && strings.TrimSpace(t) != "" {
				p.Kind = strings.TrimSpace(t)
			}
		}
	}

	lines := strings.Split(body, "\n")
	// Title: first "# " heading OUTSIDE a code fence (firstParagraph skips
	// headings, so the line stays in place).
	for _, line := range strings.Split(stripFences(body), "\n") {
		if m := h1RX.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			if p.Name == "" {
				p.Name = strings.TrimSpace(m[1])
			}
			break
		}
	}
	if p.Name == "" {
		p.Name = strings.TrimSuffix(path.Base(relPath), path.Ext(relPath))
	}
	// Description: first non-empty paragraph of the body (after the H1).
	p.Description = firstParagraph(lines)

	// Kind fallback from the typed-directory ontology (llm-wiki layout).
	if p.Kind == "page" {
		for _, seg := range strings.Split(relPath, "/") {
			switch seg {
			case "entities":
				p.Kind = "entity"
			case "concepts":
				p.Kind = "concept"
			case "guides":
				p.Kind = "guide"
			case "reference":
				p.Kind = "reference"
			}
			if p.Kind != "page" {
				break
			}
		}
	}

	// Links: strip fenced code, split See-Also, classify.
	stripped := strings.Split(stripFences(body), "\n")
	saStart, saEnd, hasSeeAlso := seeAlsoSection(stripped)
	targets := rawTargets(stripped)
	for _, rt := range targets {
		norm, ok := normalizeTarget(rt.raw)
		if !ok {
			continue
		}
		kind := RelLinks
		if p.Catalog {
			kind = RelCatalogues
		} else if hasSeeAlso && rt.line >= saStart && rt.line < saEnd {
			kind = RelSeeAlso
		}
		p.Links = append(p.Links, Link{Kind: kind, Raw: norm})
	}
	return p, nil
}

// firstParagraph returns the first non-empty paragraph of the body after
// the title, whitespace-collapsed and capped for the lexical tier.
func firstParagraph(lines []string) string {
	var parts []string
	started := false
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			if started {
				break
			}
			continue
		}
		if strings.HasPrefix(t, "#") || strings.HasPrefix(t, "---") {
			if started {
				break
			}
			continue
		}
		started = true
		parts = append(parts, t)
	}
	if len(parts) == 0 {
		return ""
	}
	out := strings.Join(strings.Fields(strings.Join(parts, " ")), " ")
	const maxRunes = 500
	if utf8.RuneCountInString(out) > maxRunes {
		r := []rune(out)
		out = string(r[:maxRunes]) + "…"
	}
	return out
}

// resolveLink resolves one raw link of pagePath to a page ID and reports
// whether the link is a wiki PAGE link at all. A path-shaped target that
// names an existing non-page file in the checkout (a raw/ source document,
// an asset) is not a page link — dropped, never an edge and never a dead
// link. A target that resolves to no page and no file IS a dead link
// (id="", isLink=true).
func resolveLink(l Link, pagePath string, byPath, byStem map[string]string, allFiles map[string]bool) (id string, isLink bool) {
	raw := l.Raw
	if raw == "" {
		return "", false
	}
	// Path-shaped target (./X, ../x/y, dir/file, or with .md): resolve
	// relative to the containing page's directory.
	if strings.Contains(raw, "/") || strings.HasPrefix(raw, ".") {
		cleaned := path.Clean(path.Join(path.Dir(pagePath), raw))
		if id, ok := byPath[cleaned]; ok {
			return id, true
		}
		if id, ok := byPath[trimMD(cleaned)]; ok {
			return id, true
		}
		if allFiles[cleaned] {
			// A real file, just not a page (raw source, asset) — not a
			// page link.
			return "", false
		}
		return "", true
	}
	// Bare name: match by basename stem (case-insensitive).
	stem := strings.ToLower(trimMD(raw))
	if id, ok := byStem[stem]; ok {
		return id, true
	}
	return "", true
}
