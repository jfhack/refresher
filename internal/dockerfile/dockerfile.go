// Package dockerfile finds the images a Dockerfile builds from.
package dockerfile

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

type Build struct {
	Args     map[string]string // compose build args
	Target   string
	Contexts map[string]string // compose additional_contexts
}

// BaseImages lists, in order, the images of FROM, COPY --from and RUN --mount=from=
// in the stages up to Target; stages, scratch and local contexts are left out.
func BaseImages(src string, b Build) ([]string, error) {
	globals := map[string]*string{}
	lookup := func(name string) (string, bool) {
		if v := globals[name]; v != nil {
			return *v, true
		}
		return "", false
	}
	stages := map[string]bool{}
	var images []string
	add := func(raw, what string) error {
		image, err := expand(raw, lookup, true)
		if err != nil {
			return fmt.Errorf("%s %s: %w", what, raw, err)
		}
		if _, err := strconv.Atoi(image); err == nil || stages[strings.ToLower(image)] || strings.EqualFold(image, "scratch") {
			return nil
		}
		if c, ok := b.Contexts[image]; ok {
			ref, isImage := strings.CutPrefix(c, "docker-image://")
			if !isImage {
				return nil
			}
			image = ref
		}
		for _, have := range images {
			if have == image {
				return nil
			}
		}
		images = append(images, image)
		return nil
	}

	target := strings.ToLower(b.Target)
	inTarget, seenFrom := false, false
	for _, in := range parse(src) {
		switch in.cmd {
		case "ARG":
			if seenFrom {
				continue
			}
			for _, w := range words(in.args) {
				name, val, hasVal := strings.Cut(w, "=")
				if v, ok := b.Args[name]; ok {
					globals[name] = &v
					continue
				}
				if !hasVal {
					globals[name] = nil
					continue
				}
				v, _ := expand(val, lookup, false)
				globals[name] = &v
			}
		case "FROM":
			if inTarget {
				return images, nil
			}
			seenFrom = true
			var rest []string
			for _, w := range words(in.args) {
				if len(rest) == 0 && strings.HasPrefix(w, "--") {
					continue
				}
				rest = append(rest, w)
			}
			if len(rest) == 0 {
				return nil, fmt.Errorf("line %d: FROM without an image", in.line)
			}
			if err := add(rest[0], "FROM"); err != nil {
				return nil, fmt.Errorf("line %d: %w", in.line, err)
			}
			if len(rest) >= 3 && strings.EqualFold(rest[1], "as") {
				name := strings.ToLower(rest[2])
				stages[name] = true
				inTarget = target != "" && name == target
			}
		case "COPY", "RUN":
			for _, w := range words(in.args) {
				if !strings.HasPrefix(w, "--") {
					break
				}
				var from []string
				if v, ok := strings.CutPrefix(w, "--from="); ok && in.cmd == "COPY" {
					from = append(from, v)
				}
				if v, ok := strings.CutPrefix(w, "--mount="); ok && in.cmd == "RUN" {
					for _, kv := range strings.Split(v, ",") {
						if k, val, _ := strings.Cut(kv, "="); k == "from" {
							from = append(from, val)
						}
					}
				}
				for _, f := range from {
					if err := add(f, in.cmd+" --from"); err != nil {
						return nil, fmt.Errorf("line %d: %w", in.line, err)
					}
				}
			}
		}
	}
	if target != "" && !inTarget {
		return nil, fmt.Errorf("target stage %q not found", b.Target)
	}
	return images, nil
}

type instruction struct {
	cmd, args string
	line      int
}

var (
	directiveRE = regexp.MustCompile(`^#\s*([a-zA-Z][a-zA-Z0-9]*)\s*=\s*(\S+)\s*$`)
	heredocRE   = regexp.MustCompile(`<<(-?)(["']?)([A-Za-z_][A-Za-z0-9_]*)(["']?)`)
)

func parse(src string) []instruction {
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	escape := `\`
	i := 0
	for ; i < len(lines); i++ {
		m := directiveRE.FindStringSubmatch(strings.TrimSpace(lines[i]))
		if m == nil {
			break
		}
		if strings.EqualFold(m[1], "escape") && m[2] == "`" {
			escape = "`"
		}
	}
	var out []instruction
	for i < len(lines) {
		start := i + 1
		logical := strings.TrimSpace(lines[i])
		i++
		if logical == "" || strings.HasPrefix(logical, "#") {
			continue
		}
		for strings.HasSuffix(logical, escape) {
			logical = strings.TrimSpace(strings.TrimSuffix(logical, escape))
			for i < len(lines) {
				next := strings.TrimSpace(lines[i])
				i++
				if next != "" && !strings.HasPrefix(next, "#") {
					logical += " " + next
					break
				}
			}
			if i >= len(lines) {
				break
			}
		}
		cmd, args, _ := strings.Cut(logical, " ")
		in := instruction{cmd: strings.ToUpper(cmd), args: strings.TrimSpace(args), line: start}
		out = append(out, in)
		if in.cmd != "RUN" && in.cmd != "COPY" && in.cmd != "ADD" {
			continue
		}
		for _, m := range heredocRE.FindAllStringSubmatchIndex(in.args, -1) {
			if m[0] > 0 && in.args[m[0]-1] == '<' {
				continue // <<< here-string
			}
			strip, delim := in.args[m[2]:m[3]] == "-", in.args[m[6]:m[7]]
			for i < len(lines) {
				l := lines[i]
				i++
				if strip {
					l = strings.TrimLeft(l, "\t")
				}
				if l == delim {
					break
				}
			}
		}
	}
	return out
}

// words splits on unquoted whitespace and keeps quotes for expand.
func words(s string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	escaped, in := false, false
	for _, r := range s {
		switch {
		case escaped:
			escaped = false
		case r == '\\' && quote != '\'':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '"' || r == '\'':
			quote = r
		case r == ' ' || r == '\t':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
			continue
		}
		cur.WriteRune(r)
		in = true
	}
	if in {
		out = append(out, cur.String())
	}
	return out
}

// expand resolves quotes and $VAR, ${VAR}, ${VAR:-word}, ${VAR-word}, ${VAR:+word}, ${VAR+word}.
// strict makes an unset variable an error instead of "".
func expand(s string, lookup func(string) (string, bool), strict bool) (string, error) {
	var b strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				b.WriteByte(c)
			}
		case c == '\\' && i+1 < len(s):
			i++
			b.WriteByte(s[i])
		case c == '"':
			quote ^= '"'
		case c == '\'' && quote == 0:
			quote = '\''
		case c == '$' && i+1 < len(s):
			v, n, err := variable(s[i+1:], lookup, strict)
			if err != nil {
				return "", err
			}
			if n == 0 {
				b.WriteByte(c)
				continue
			}
			b.WriteString(v)
			i += n
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), nil
}

// variable reads what follows a '$' and returns its value and length.
func variable(s string, lookup func(string) (string, bool), strict bool) (string, int, error) {
	if s[0] != '{' {
		n := nameLen(s)
		if n == 0 {
			return "", 0, nil
		}
		v, ok := lookup(s[:n])
		if !ok && strict {
			return "", 0, fmt.Errorf("$%s has no value", s[:n])
		}
		return v, n, nil
	}
	end, depth := -1, 0
	for i := 0; i < len(s) && end < 0; i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				end = i
			}
		}
	}
	if end < 0 {
		return "", 0, fmt.Errorf("unclosed ${ in %q", "$"+s)
	}
	body := s[1:end]
	n := nameLen(body)
	if n == 0 {
		return "", 0, fmt.Errorf("bad variable ${%s}", body)
	}
	name, op := body[:n], body[n:]
	v, set := lookup(name)
	var word string
	switch {
	case op == "":
		if !set && strict {
			return "", 0, fmt.Errorf("${%s} has no value", name)
		}
		return v, end + 1, nil
	case strings.HasPrefix(op, ":-"), strings.HasPrefix(op, ":+"):
		word = op[2:]
		set = set && v != ""
		op = op[1:2]
	case strings.HasPrefix(op, "-"), strings.HasPrefix(op, "+"):
		word = op[1:]
		op = op[:1]
	default:
		return "", 0, fmt.Errorf("unsupported ${%s}", body)
	}
	w, err := expand(word, lookup, strict)
	if err != nil {
		return "", 0, err
	}
	switch {
	case op == "-" && !set, op == "+" && set:
		return w, end + 1, nil
	case op == "-":
		return v, end + 1, nil
	}
	return "", end + 1, nil
}

func nameLen(s string) int {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 0 && c >= '0' && c <= '9' {
			continue
		}
		return i
	}
	return len(s)
}
