package proto

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

var pathRe = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*(/\*)?$`)

// CleanPaths checks the `paths` of an app that shares its domain, and drops
// repeated ones. A path is exact ("/pair") or everything under a folder
// ("/v1/*", which does not include "/v1" itself).
func CleanPaths(paths []string) ([]string, error) {
	var out []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		base := strings.TrimSuffix(p, "*")
		switch {
		case p == "/*" || p == "*":
			return nil, Errf(CodeConfig, "leave `paths` out of the app that serves everything else on the domain", "path %q is the whole domain", p)
		case !pathRe.MatchString("/"+strings.TrimPrefix(p, "/")) || strings.Contains(p, "//") || base != "/" && path.Clean(base) != strings.TrimSuffix(base, "/"):
			return nil, Errf(CodeConfig, `use paths like "/pair" (exactly that one) or "/v1/*" (everything under it)`, "invalid path %q", p)
		case !strings.HasPrefix(p, "/"):
			return nil, Errf(CodeConfig, `write "/`+p+`"`, "path %q does not start with /", p)
		}
		if !slices.ContainsFunc(out, func(o string) bool { return SamePath(o, p) }) {
			out = append(out, p)
		}
	}
	return out, nil
}

// SamePath compares without case, as Caddy does.
func SamePath(a, b string) bool { return strings.EqualFold(a, b) }
