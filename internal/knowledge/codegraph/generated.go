package codegraph

import "strings"

// GeneratedPathDirs are directory components that mark ambient code
// wherever they appear in a repo-relative path.
var GeneratedPathDirs = map[string]bool{
	"vendor": true, "node_modules": true, "third_party": true,
}

// IsGeneratedPath is the deterministic generated/vendored path
// classification the importer stamps as the entity attribute
// "generated" (the `generated:` search filter, search damping, and
// later the dead-code exclusions): the documented patterns only —
//
//   - `*.pb.go`         (protobuf codegen)
//   - `zz_generated*`   (controller-gen / deepcopy codegen)
//   - `*_gen.*`         (generic codegen suffix; needs a name before `_gen.`)
//   - a `vendor/`, `node_modules/` or `third_party/` path component
//
// Pure function of the path — no filesystem, no content sniffing.
func IsGeneratedPath(p string) bool {
	if p == "" {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if GeneratedPathDirs[seg] {
			return true
		}
	}
	base := p
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		base = p[i+1:]
	}
	if strings.HasSuffix(base, ".pb.go") {
		return true
	}
	if strings.HasPrefix(base, "zz_generated") {
		return true
	}
	if i := strings.Index(base, "_gen."); i > 0 && i+len("_gen.") < len(base) {
		return true
	}
	return false
}
