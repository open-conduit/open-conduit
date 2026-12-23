package schedule

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// PathsMatch reports whether any file is taken by the patterns.
func PathsMatch(patterns, files []string) bool {
	return slices.ContainsFunc(files, func(f string) bool { return globsTake(patterns, f) })
}

// globsTake reports whether the patterns of on.branches or on.paths take
// name, as GitHub Actions reads a list of them: the last pattern matching it
// decides, and one starting with ! takes it back.
func globsTake(patterns []string, name string) bool {
	in := false
	for _, p := range patterns {
		glob, neg := strings.CutPrefix(p, "!")
		if re, err := globRe(glob); err == nil && re.MatchString(name) {
			in = !neg
		}
	}
	return in
}

// errGlob is a pattern that can't be read.
var errGlob = errors.New("schedule: malformed glob")

type compiledGlob struct {
	re  *regexp.Regexp
	err error
}

var (
	globMu    sync.Mutex
	globCache = map[string]compiledGlob{}
)

// globRe is a branch or path glob as a regexp: * and ? within a segment, **
// across segments, [...] a class ([!...] any other character) and \ taking
// the next character literally.
func globRe(glob string) (*regexp.Regexp, error) {
	globMu.Lock()
	defer globMu.Unlock()
	c, ok := globCache[glob]
	if !ok {
		c.re, c.err = compileGlob(glob)
		globCache[glob] = c
	}
	return c.re, c.err
}

func compileGlob(glob string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	rs := []rune(glob)
	for i := 0; i < len(rs); i++ {
		switch c := rs[i]; {
		case c == '*' && i+1 < len(rs) && rs[i+1] == '*':
			i++
			if i+1 < len(rs) && rs[i+1] == '/' {
				b.WriteString("(?:.*/)?")
				i++
			} else {
				b.WriteString(".*")
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '[':
			n := slices.Index(rs[i+1:], ']')
			if n < 0 {
				return nil, errGlob
			}
			class, neg := string(rs[i+1:i+1+n]), ""
			if strings.HasPrefix(class, "!") || strings.HasPrefix(class, "^") {
				class, neg = class[1:], "^"
			}
			if class == "" {
				return nil, errGlob
			}
			// Only - keeps a meaning inside a class.
			class = strings.NewReplacer(`\`, `\\`, "[", `\[`, "^", `\^`).Replace(class)
			b.WriteString("[" + neg + class + "]")
			i += n + 1
		case c == '\\':
			i++
			if i == len(rs) {
				return nil, errGlob
			}
			b.WriteString(regexp.QuoteMeta(string(rs[i])))
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		// A class whose range runs backwards.
		return nil, errGlob
	}
	return re, nil
}
