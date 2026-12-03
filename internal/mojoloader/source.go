package mojoloader

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

type sourceLine struct {
	start, end, indent     int
	width                  int // Indentation in display columns, not LSP bytes.
	statementEnd, suiteEnd int
}

type scope struct {
	start, end int
	id         string
	parent     int
}

type source struct {
	path, text, module string
	lines              []sourceLine
	scopes             []scope
}

func newSource(path, text string) *source {
	s := &source{path: path, text: text, module: path + "\x00module"}
	var stack []int
	var lexical lexer
	previous, next := -1, 0
	for line := range strings.SplitSeq(text, "\n") {
		start := next
		next += len(line) + 1
		i := len(s.lines)
		end := start + len(strings.TrimSuffix(line, "\r"))
		indent, width := 0, 0
		for indent < len(line) {
			if line[indent] == ' ' {
				width++
			} else if line[indent] == '\t' {
				width += 8 - width%8
			} else {
				break
			}
			indent++
		}
		s.lines = append(s.lines, sourceLine{start: start, end: end, indent: indent, width: width, statementEnd: -1})
		if !lexical.continued() {
			body := strings.TrimSpace(line[indent:])
			if body == "" || strings.HasPrefix(body, "#") {
				continue
			}
			for len(stack) > 0 {
				j := stack[len(stack)-1]
				if s.lines[j].width < width {
					break
				}
				s.lines[j].suiteEnd = s.lines[previous].statementEnd
				stack = stack[:len(stack)-1]
			}
			stack = append(stack, i)
			previous = i
		}
		lexical.scan(line)
		s.lines[previous].statementEnd = end
	}
	for _, i := range stack {
		s.lines[i].suiteEnd = s.lines[previous].statementEnd
	}
	return s
}

// The SDK's document-symbol ranges currently cover only names, not bodies.
// Track just the lexical continuations that can hide an apparent dedent.
type lexer struct {
	quote               byte
	triple, escapedLine bool
	depth               int
}

func (l *lexer) continued() bool {
	return l.quote != 0 || l.depth > 0 || l.escapedLine
}

func (l *lexer) scan(line string) {
	line = strings.TrimSuffix(line, "\r")
	l.escapedLine = false
	for i := 0; i < len(line); i++ {
		b := line[i]
		if l.quote != 0 {
			if b == '\\' {
				i++
				l.escapedLine = i == len(line)
			} else if b == l.quote && (!l.triple || i+2 < len(line) && line[i+1] == b && line[i+2] == b) {
				if l.triple {
					i += 2
				}
				l.quote, l.triple = 0, false
			}
			continue
		}
		switch b {
		case '#':
			return
		case '`':
			l.quote = b
		case '"', '\'':
			l.quote = b
			l.triple = i+2 < len(line) && line[i+1] == b && line[i+2] == b
			if l.triple {
				i += 2
			}
		case '(', '[', '{':
			l.depth++
		case ')', ']', '}':
			l.depth = max(0, l.depth-1)
		case '\\':
			l.escapedLine = i+1 == len(line)
		}
	}
	if !l.triple && !l.escapedLine {
		l.quote = 0
	}
}

func (s *source) offset(p position) (int, bool) {
	if p.Line < 0 || p.Line >= len(s.lines) || p.Character < 0 {
		return 0, false
	}
	line := s.lines[p.Line]
	if p.Character > line.end-line.start {
		return 0, false
	}
	i := line.start + p.Character
	return i, i == len(s.text) || utf8.RuneStart(s.text[i])
}

func (s *source) span(r sourceRange) (start, end int, ok bool) {
	start, ok = s.offset(r.Start)
	if !ok {
		return 0, 0, false
	}
	end, ok = s.offset(r.End)
	return start, end, ok && end >= start
}

func (s *source) point(offset int) position {
	i := sort.Search(len(s.lines), func(i int) bool { return s.lines[i].start > offset }) - 1
	return position{i, offset - s.lines[i].start}
}

func (s *source) owner(offset int) string {
	i := sort.Search(len(s.scopes), func(i int) bool { return s.scopes[i].start > offset }) - 1
	for i >= 0 {
		if offset < s.scopes[i].end {
			return s.scopes[i].id
		}
		i = s.scopes[i].parent
	}
	return s.module
}

func isIdentifier(text string) bool {
	for i, r := range text {
		if r != '_' && !unicode.IsLetter(r) && !(i > 0 && unicode.IsDigit(r)) {
			return false
		}
	}
	return text != ""
}
