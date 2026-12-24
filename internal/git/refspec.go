package git

import (
	"slices"
	"strings"
)

// refspecs are one remote's fetch refspecs, in the config's order.
type refspecs []string

// fetchRefspecs are the fetch refspecs of each remote that has any.
func (g *Git) fetchRefspecs(dir string) map[string]refspecs {
	out, err := g.Runner.RunInDir(dir, "git", "config", "-z", "--get-regexp", `^remote\..*\.fetch$`)
	if err != nil {
		return nil // none
	}
	remotes := map[string]refspecs{}
	for entry := range strings.SplitSeq(out, "\x00") {
		key, spec, ok := strings.Cut(entry, "\n")
		if !ok {
			continue
		}
		// A remote's name may hold dots and slashes.
		name := strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".fetch")
		remotes[name] = append(remotes[name], spec)
	}
	return remotes
}

// destination is the ref a fetch puts the remote's ref src in: that of the
// first refspec that matches. Negative refspecs do not count here, as they
// do not for the branch git guesses.
func (r refspecs) destination(src string) (string, bool) {
	for _, spec := range r {
		from, to, ok := strings.Cut(strings.TrimPrefix(spec, "+"), ":")
		if !ok || to == "" || strings.HasPrefix(spec, "^") {
			continue
		}
		if dst, ok := mapRef(from, to, src); ok {
			return dst, true
		}
	}
	return "", false
}

// source is the remote's ref a fetch puts in dst, unless a negative refspec
// leaves it out.
func (r refspecs) source(dst string) (string, bool) {
	for _, spec := range r {
		from, to, ok := strings.Cut(strings.TrimPrefix(spec, "+"), ":")
		if !ok || from == "" || strings.HasPrefix(spec, "^") {
			continue
		}
		src, ok := mapRef(to, from, dst)
		if !ok {
			continue
		}
		return src, !slices.ContainsFunc(r, func(other string) bool {
			pattern, negative := strings.CutPrefix(other, "^")
			if !negative {
				return false
			}
			_, matches := mapRef(pattern, pattern, src)
			return matches
		})
	}
	return "", false
}

// mapRef matches ref against the refspec side from, which may hold one "*",
// and puts what that stood for into to.
func mapRef(from, to, ref string) (string, bool) {
	prefix, suffix, glob := strings.Cut(from, "*")
	if !glob {
		return to, ref == from
	}
	if len(ref) < len(prefix)+len(suffix) || !strings.HasPrefix(ref, prefix) || !strings.HasSuffix(ref, suffix) {
		return "", false
	}
	return strings.Replace(to, "*", ref[len(prefix):len(ref)-len(suffix)], 1), true
}
