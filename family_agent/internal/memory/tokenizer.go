package memory

import (
	"strings"
	"unicode"
)

// IndexText preserves the input and appends the search tokens for its CJK runs.
func IndexText(text string) string {
	return appendCJKIndex(text, text)
}

func appendCJKIndex(base string, texts ...string) string {
	var indexed strings.Builder
	for _, text := range texts {
		searchTerms(text, false, func(term string) {
			if indexed.Len() == 0 {
				indexed.WriteString(base)
			}
			if indexed.Len() != 0 {
				indexed.WriteByte(' ')
			}
			indexed.WriteString(term)
		})
	}
	if indexed.Len() == 0 {
		return base
	}
	return indexed.String()
}

// BuildFTSQuery builds a disjunction of literal terms, never accepting FTS syntax.
func BuildFTSQuery(query string) string {
	var fts strings.Builder
	var seen map[string]struct{}
	searchTerms(query, true, func(term string) {
		term = strings.ToLower(term)
		switch term {
		case "or", "and", "not":
			return
		}
		if _, ok := seen[term]; ok {
			return
		}
		if seen == nil {
			seen = make(map[string]struct{})
		}
		seen[term] = struct{}{}
		if fts.Len() != 0 {
			fts.WriteString(" OR ")
		}
		fts.WriteByte('"')
		fts.WriteString(term)
		fts.WriteByte('"')
	})
	return fts.String()
}

func isCJK(r rune) bool {
	if r < 0x80 {
		return false
	}
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || r == 'ー' || r == 'ｰ'
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.Is(unicode.Co, r)
}

func searchTerms(text string, words bool, emit func(string)) {
	wordStart, cjkPrevious, cjkLast := -1, -1, -1
	endCJK := func(end int) {
		if cjkPrevious >= 0 {
			emit(text[cjkPrevious:end])
		} else if cjkLast >= 0 {
			emit(text[cjkLast:end])
		}
		cjkPrevious, cjkLast = -1, -1
	}
	for i, r := range text {
		if isCJK(r) {
			if wordStart >= 0 {
				emit(text[wordStart:i])
				wordStart = -1
			}
			if cjkPrevious >= 0 {
				emit(text[cjkPrevious:i])
			}
			cjkPrevious, cjkLast = cjkLast, i
			continue
		}
		if cjkLast >= 0 {
			endCJK(i)
		}
		if words && isWordRune(r) {
			if wordStart < 0 {
				wordStart = i
			}
		} else if wordStart >= 0 {
			emit(text[wordStart:i])
			wordStart = -1
		}
	}
	if wordStart >= 0 {
		emit(text[wordStart:])
	}
	if cjkLast >= 0 {
		endCJK(len(text))
	}
}

// EstimateTokens approximates prompt cost without depending on a model tokenizer.
func EstimateTokens(text string) int {
	tenths, wordRunes := 0, 0
	for _, r := range text {
		switch {
		case isCJK(r):
			tenths += 10
		case isWordRune(r):
			wordRunes++
			continue
		case !unicode.IsSpace(r):
			tenths += 10
		}
		if wordRunes != 0 {
			// Long identifiers and words should not count as a single short word.
			tenths += max(13, 3*wordRunes)
			wordRunes = 0
		}
	}
	if wordRunes != 0 {
		tenths += max(13, 3*wordRunes)
	}
	return (tenths + 9) / 10
}
