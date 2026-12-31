// Package version tells which homebase this is. homebase and shipd are built
// together and carry the same version.
package version

import (
	"regexp"
	"strconv"
)

// Version is set at build time (make sets it from git tags).
var Version = "dev"

// v0.14.0, or what git describe says between releases: v0.14.0-5-gce083ea-dirty.
var re = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:-(\d+)-g[0-9a-f]+)?(?:-dirty)?$`)

func parse(s string) (n [4]int, ok bool) {
	m := re.FindStringSubmatch(s)
	if m == nil {
		return n, false
	}
	for i := range n {
		if m[i+1] == "" { // no commits since the release
			continue
		}
		var err error
		if n[i], err = strconv.Atoi(m[i+1]); err != nil {
			return n, false
		}
	}
	return n, true
}

// Known tells whether a version can be compared with others: a build outside
// of a clone with tags has none.
func Known(s string) bool {
	_, ok := parse(s)
	return ok
}

// Older tells whether version a came before b. It is false if either is unknown.
func Older(a, b string) bool {
	x, okA := parse(a)
	y, okB := parse(b)
	if !okA || !okB {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] < y[i]
		}
	}
	return false
}
