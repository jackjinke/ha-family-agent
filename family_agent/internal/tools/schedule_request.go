package tools

import (
	"context"
	"regexp"
	"strings"
	"unicode"
)

type scheduleRequestKey struct{}

type scheduleInput struct {
	utterance        string
	continuePersonal bool
}

// WithScheduleRequest passes the original utterance to scheduling policy. Only
// trusted turn ingress may supply it; tool arguments cannot authorize a route.
func WithScheduleRequest(ctx context.Context, utterance string, continuePersonal bool) context.Context {
	return context.WithValue(ctx, scheduleRequestKey{}, scheduleInput{utterance, continuePersonal})
}

// IsPersonalReminderRequest reports whether a turn can clarify the time of an
// unambiguous self-phone request. No routing or identity crosses from the model.
func IsPersonalReminderRequest(utterance string) bool {
	request := parseScheduleRequest(scheduleWords(utterance))
	return request.self && !request.returnsHome && requestedSpatialScope(request.destination) == "" &&
		!strings.HasPrefix(request.destination, "in the ") && !strings.HasPrefix(request.destination, "在")
}

var (
	timerRequest      = regexp.MustCompile(`^(?:set|start)(?: [\pL\pN]+){0,9}? timer\b`)
	reminderRequest   = regexp.MustCompile(`^(?:set|create|schedule)(?: [\pL\pN]+){0,3}? reminder\b`)
	returnHomeRequest = regexp.MustCompile(`\b(?:when|once|after) i (?:get|come|return|arrive|am back|m back) home\b`)
	englishTimeOnly   = regexp.MustCompile(`^(?:(?:at|around) )?(?:(?:[0-9]{1,2}|one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve)(?: [0-9]{2})?(?: am| pm| o clock)?|noon|midnight)(?: today| tomorrow| tonight)?$`)
	chineseTimeOnly   = regexp.MustCompile(`^(?:今天|明天|后天|大后天)?(?:上午|早上|中午|下午|晚上|凌晨)?[0-9零〇一二两三四五六七八九十]{1,3}(?:点|时)(?:半|[0-9零〇一二两三四五六七八九十]{1,3}分)?$`)
)

type scheduleRequest struct {
	self, timer, announcement bool
	named, destination         string
	returnsHome                bool
}

func readScheduleRequest(ctx context.Context) scheduleRequest {
	input, _ := ctx.Value(scheduleRequestKey{}).(scheduleInput)
	text := scheduleWords(input.utterance)
	if input.continuePersonal && (englishTimeOnly.MatchString(text) || chineseTimeOnly.MatchString(text)) {
		return scheduleRequest{self: true}
	}
	return parseScheduleRequest(text)
}

func parseScheduleRequest(text string) scheduleRequest {
	for _, lead := range []string{"please", "can you", "could you", "would you", "please", "请", "麻烦你", "帮我"} {
		if rest, ok := schedulePrefix(text, lead); ok {
			text = rest
		}
	}
	returnsHome := returnHomeRequest.MatchString(text) || hasSchedulePhrase(text, "我回家时", "我回家以后", "我回家之后", "我回到家", "我到家", "我回家的时候", "我回家再", "等我回家", "当我回家", "回家提醒我")
	if rest, ok := schedulePrefix(text, "remind me"); ok {
		return scheduleRequest{self: true, destination: rest, returnsHome: returnsHome}
	}
	for _, lead := range []string{"提醒我", "给我发个提醒", "设个提醒", "设一个提醒", "设置提醒", "设置一个提醒", "设置个提醒", "设定一个提醒"} {
		if rest, ok := schedulePrefix(text, lead); ok {
			return scheduleRequest{self: true, destination: rest, returnsHome: returnsHome}
		}
	}
	if reminder := reminderRequest.FindString(text); reminder != "" {
		return scheduleRequest{self: true, destination: strings.TrimSpace(text[len(reminder):]), returnsHome: returnsHome}
	}
	if prefix, tail, ok := strings.Cut(text, "提醒我"); ok && chineseTimeOnly.MatchString(strings.TrimSpace(prefix)) {
		return scheduleRequest{self: true, destination: strings.TrimSpace(tail)}
	}
	for _, lead := range []string{"remind everyone", "remind everybody", "提醒大家", "提醒全家"} {
		if _, ok := schedulePrefix(text, lead); ok {
			return scheduleRequest{announcement: true, destination: "everywhere"}
		}
	}
	for _, lead := range []string{"remind", "send a reminder to", "提醒", "给"} {
		if rest, ok := schedulePrefix(text, lead); ok {
			return scheduleRequest{named: rest, returnsHome: returnsHome}
		}
	}
	if timer := timerRequest.FindString(text); timer != "" {
		return scheduleRequest{timer: true, destination: strings.TrimSpace(text[len(timer):])}
	}
	for _, lead := range []string{"计时", "倒计时", "设个计时器", "设置计时器", "开始计时", "设一个计时器", "设个闹钟"} {
		if _, ok := schedulePrefix(text, lead); ok {
			return scheduleRequest{timer: true}
		}
	}
	for _, lead := range []string{"announce", "broadcast", "play the reminder", "播报", "广播"} {
		if rest, ok := schedulePrefix(text, lead); ok {
			return scheduleRequest{announcement: true, destination: rest}
		}
	}
	// Locatives placed before the request are available in both languages.
	for _, lead := range []string{"here", "in this room", "在这里", "在这个房间", "在全屋"} {
		if tail, ok := schedulePrefix(text, lead); ok {
			for _, request := range []string{"remind me", "提醒我", "announce", "播报"} {
				if _, ok := schedulePrefix(tail, request); ok {
					return scheduleRequest{self: true, destination: lead, returnsHome: returnsHome}
				}
			}
		}
	}
	// Arrival-first constructions are common in speech and do not grant a
	// destination other than the authenticated member.
	if returnsHome {
		for _, lead := range []string{"when i", "once i", "after i", "等我", "当我", "我回家", "我到家", "回家"} {
			if _, ok := schedulePrefix(text, lead); ok && hasSchedulePhrase(text, "remind me", "提醒我") {
				return scheduleRequest{self: true, returnsHome: true}
			}
		}
	}
	return scheduleRequest{}
}

func scheduleWords(text string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
	}), " ")
}

func schedulePrefix(text, prefix string) (string, bool) {
	if text == prefix {
		return "", true
	}
	tail, ok := strings.CutPrefix(text, prefix)
	if !ok || tail == "" || (!strings.HasPrefix(tail, " ") && prefix[len(prefix)-1] < 128) {
		return "", false
	}
	return strings.TrimSpace(tail), true
}

func hasSchedulePhrase(text string, phrases ...string) bool {
	for _, phrase := range phrases {
		if (phrase[0] >= 128 && strings.Contains(text, phrase)) || strings.Contains(" "+text+" ", " "+phrase+" ") {
			return true
		}
	}
	return false
}

func recipientMentioned(text, name string) bool {
	tail, ok := schedulePrefix(text, name)
	if !ok {
		return false
	}
	if tail == "" || englishTimeOnly.MatchString(tail) || chineseTimeOnly.MatchString(tail) {
		return true
	}
	// Require a command/time suffix rather than treating a configured name
	// as the prefix of another person or the first of several recipients.
	for _, lead := range []string{
		"to", "at", "on", "in", "after", "before", "when", "once", "about", "that", "not", "today", "tomorrow", "tonight", "this", "next", "every",
		"发个提醒", "发提醒", "发一个提醒", "在", "于", "明天", "今天", "后天", "晚上", "早上", "下午", "中午", "别忘", "记得", "去", "把",
	} {
		if _, ok := schedulePrefix(tail, lead); ok {
			return true
		}
	}
	return false
}

func requestedSpatialScope(destination string) string {
	for _, route := range []struct {
		scope string
		leads []string
	}{
		{"node", []string{"here", "on this speaker", "on this node", "在这里", "在这儿", "用这台音箱", "用这个音箱"}},
		{"room", []string{"in this room", "在这个房间"}},
		{"household", []string{"everywhere", "throughout the house", "throughout the home", "whole home", "to the whole household", "to everyone", "across the house", "在全屋", "全屋", "全家", "全屋播报"}},
	} {
		for _, lead := range route.leads {
			if _, ok := schedulePrefix(destination, lead); ok {
				return route.scope
			}
		}
	}
	return ""
}
