package brain

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ClauseSplitter turns text deltas into trimmed, speakable clauses. Its zero
// value is ready to use.
type ClauseSplitter struct {
	buf     []byte
	scanned int
	runes   int
}

// Push returns only complete clauses, retaining a partial clause or rune for
// the next delta.
func (s *ClauseSplitter) Push(delta string) []string {
	s.buf = append(s.buf, delta...)
	var clauses []string
	start := 0
	for s.scanned < len(s.buf) && utf8.FullRune(s.buf[s.scanned:]) {
		r, size := utf8.DecodeRune(s.buf[s.scanned:])
		s.scanned += size
		if s.runes == 0 && unicode.IsSpace(r) {
			start = s.scanned
			continue
		}
		s.runes++
		if !clauseBoundary(r, s.runes) {
			continue
		}
		if clause := clauseText(s.buf[start:s.scanned]); clause != "" {
			clauses = append(clauses, clause)
		}
		start = s.scanned
		s.runes = 0
	}
	if start > 0 {
		s.buf = s.buf[:copy(s.buf, s.buf[start:])]
		s.scanned -= start
	}
	return clauses
}

func clauseBoundary(r rune, length int) bool {
	switch r {
	case '。', '！', '？', '；', '.', '!', '?', ';', '\n':
		return true
	case ',', '，', '、':
		return length >= 24
	default:
		// Prefer a word boundary in a long clause, but don't buffer an
		// arbitrarily long unpunctuated run (some languages lack spaces).
		return length >= 160 || length >= 96 && unicode.IsSpace(r)
	}
}

// Flush returns the remainder of the current round and resets the splitter.
func (s *ClauseSplitter) Flush() string {
	clause := clauseText(s.buf)
	s.buf = s.buf[:0]
	s.scanned, s.runes = 0, 0
	return clause
}

func clauseText(b []byte) string {
	text := string(bytes.TrimSpace(b))
	return strings.ToValidUTF8(text, "\uFFFD")
}
