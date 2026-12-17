package brain

import (
	"strings"
	"unicode"
)

const silentSentinel = "[[SILENT]]"

// dismissalPhrases lists strictly standalone utterances where the speaker clearly
// indicates a false wake or wants no reply. Phrases that could refer to an active
// command or schedule (such as "cancel" or "stop") are intentionally excluded so
// they still pass through the model.
var dismissalPhrases = map[string]struct{}{
	"没事": {}, "没事了": {}, "没什么事": {}, "没什么事了": {},
	"没你事": {}, "没你事了": {}, "没啥事": {}, "没啥事了": {},
	"没有事": {}, "没有事了": {}, "没别的事": {}, "没别的事了": {},
	"没有别的事": {}, "没有别的事了": {}, "没其他事": {}, "没其他事了": {},
	"不是叫你": {}, "不是叫你的": {}, "没叫你": {}, "不是喊你": {}, "不是喊你的": {}, "没喊你": {},
	"叫错了": {}, "喊错了": {}, "不好意思叫错了": {}, "不好意思喊错了": {},
	"不用了": {}, "不用了谢谢": {}, "谢谢不用了": {}, "没事了谢谢": {}, "谢谢没事了": {},
	"没关系": {}, "没关系了": {}, "算了": {}, "算了吧": {},
	"退下": {}, "退下吧": {}, "下去吧": {}, "就这样": {}, "就这样吧": {},
	"好了没事了": {}, "好的没事了": {}, "好的不用了": {}, "行了没事了": {}, "好啦没事了": {},
	"没事拜拜": {}, "拜拜": {}, "再见": {}, "打扰了": {}, "不好意思打扰了": {},
	"nevermind": {}, "nevermindthanks": {}, "nothanks": {}, "nothingelse": {},
	"thatsall": {}, "falsealarm": {}, "wasnttalkingtoyou": {}, "nottalkingtoyou": {},
	"allgoodthanks": {}, "goaway": {}, "dismiss": {}, "goodbye": {}, "bye": {},
}

func isDismissal(transcript string) bool {
	var b strings.Builder
	b.Grow(len(transcript))
	for _, r := range strings.ToLower(transcript) {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	if b.Len() == 0 {
		return false
	}
	_, ok := dismissalPhrases[b.String()]
	return ok
}

func trimSilentCandidate(raw string) string {
	s := strings.TrimSpace(raw)
	return strings.TrimRightFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r) && r != ']'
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
