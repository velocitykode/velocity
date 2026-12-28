// Package fieldpath cuts a field path to the length a problem response
// allows.
package fieldpath

import "go.vel.build/velocity/problem"

// Cut returns the longest leading run of whole segments of path that fits in
// problem.MaxPath bytes, the nearest ancestor that fits.
func Cut(path []string) []string {
	n := -1
	for i, seg := range path {
		n += 1 + len(seg)
		if n > problem.MaxPath {
			return path[:i]
		}
	}

	return path
}
