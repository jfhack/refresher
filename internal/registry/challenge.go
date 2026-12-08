package registry

import "strings"

type Challenge struct {
	Scheme string
	Params map[string]string
}

func ParseChallenges(values []string) []Challenge {
	var out []Challenge
	for _, v := range values {
		out = append(out, parseChallengeValue(v)...)
	}
	return out
}

type challengeLexer struct {
	s   string
	pos int
}

func (l *challengeLexer) skip(chars string) {
	for l.pos < len(l.s) && strings.IndexByte(chars, l.s[l.pos]) >= 0 {
		l.pos++
	}
}

func (l *challengeLexer) token() string {
	start := l.pos
	for l.pos < len(l.s) && !strings.ContainsRune(" \t,=", rune(l.s[l.pos])) {
		l.pos++
	}
	return l.s[start:l.pos]
}

func (l *challengeLexer) peek() byte {
	if l.pos < len(l.s) {
		return l.s[l.pos]
	}
	return 0
}

func (l *challengeLexer) value() string {
	if l.peek() != '"' {
		return l.token()
	}
	l.pos++
	var b strings.Builder
	for l.pos < len(l.s) {
		c := l.s[l.pos]
		l.pos++
		switch c {
		case '\\':
			if l.pos < len(l.s) {
				b.WriteByte(l.s[l.pos])
				l.pos++
			}
		case '"':
			return b.String()
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func parseChallengeValue(v string) []Challenge {
	var out []Challenge
	l := &challengeLexer{s: v}
	var cur *Challenge
	for {
		l.skip(" \t,")
		if l.pos >= len(l.s) {
			break
		}
		tok := l.token()
		l.skip(" \t")
		if l.peek() == '=' && cur != nil {
			l.pos++
			l.skip(" \t")
			cur.Params[strings.ToLower(tok)] = l.value()
			continue
		}
		if tok == "" {
			l.pos++
			continue
		}
		out = append(out, Challenge{Scheme: strings.ToLower(tok), Params: map[string]string{}})
		cur = &out[len(out)-1]
	}
	return out
}
