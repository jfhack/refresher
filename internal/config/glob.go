package config

import (
	"fmt"
	"regexp"
	"strings"
)

// GlobSet: '*' matches any run of characters, '/' included; '?' matches one.
type GlobSet struct {
	patterns []string
	res      []*regexp.Regexp
}

func NewGlobSet(patterns []string) (*GlobSet, error) {
	g := &GlobSet{}
	for _, p := range patterns {
		if strings.TrimSpace(p) == "" {
			return nil, fmt.Errorf("empty pattern")
		}
		var b strings.Builder
		b.WriteString("^")
		for _, r := range p {
			switch r {
			case '*':
				b.WriteString(".*")
			case '?':
				b.WriteString(".")
			default:
				b.WriteString(regexp.QuoteMeta(string(r)))
			}
		}
		b.WriteString("$")
		re, err := regexp.Compile(b.String())
		if err != nil {
			return nil, fmt.Errorf("pattern %q: %w", p, err)
		}
		g.patterns = append(g.patterns, p)
		g.res = append(g.res, re)
	}
	return g, nil
}

func (g *GlobSet) Match(s string) (bool, string) {
	if g == nil {
		return false, ""
	}
	for i, re := range g.res {
		if re.MatchString(s) {
			return true, g.patterns[i]
		}
	}
	return false, ""
}
