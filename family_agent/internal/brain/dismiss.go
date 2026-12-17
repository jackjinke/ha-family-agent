package brain

import (
	"strings"
	"unicode"
)

const silentSentinel = "[[SILENT]]"

func trimSilentCandidate(raw string) string {
	s := strings.TrimSpace(raw)
	return strings.TrimRightFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || (unicode.IsPunct(r) && r != ']')
	})
}

func isSilentSentinelPrefixOrMatch(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return true
	}
	if strings.HasPrefix(silentSentinel, s) {
		return true
	}
	return trimSilentCandidate(s) == silentSentinel
}

func isSilentSentinel(raw string) bool {
	return trimSilentCandidate(raw) == silentSentinel
}
