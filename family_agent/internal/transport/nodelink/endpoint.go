package nodelink

import (
	"context"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
)

// EndpointDetector inspects live capture audio via local neural VAD (and optional
// local ASR) to decide when the user has finished speaking.
type EndpointDetector interface {
	CheckEndpoint(ctx context.Context, pcm16k []byte, transcribeIfSilenceMS int) (identity.EndpointResult, error)
}

const (
	endpointPollInterval     = 220 * time.Millisecond
	endpointCallTimeout      = 450 * time.Millisecond
	endpointMinCaptureBytes  = 16000 * 2 // 1.0 s of 16 kHz mono PCM16
	endpointMinSpeechMS      = 280
	endpointMinSemanticMS    = 550
	defaultSoftSilenceMS     = 780
	gentleSoftSilenceMS      = 1050
	defaultHardSilenceMS     = 1100
	gentleHardSilenceMS      = 1500
)

var (
	trailingPunctRe = regexp.MustCompile(`[，。！？、,.!?\s]+$`)
	// Universal Chinese & English grammatical closure cues (intentionally broad
	// and non-household-specific to avoid overfitting to specific commands).
	zhCompleteRe = regexp.MustCompile(
		`(打开|关闭|关掉|关了|开启|开一下|关一下|调高|调低|调亮|调暗|调成|调到|` +
			`高一点|低一点|亮一点|暗一点|大一点|小一点|暂停|播放|停止|继续|静音|取消|` +
			`吗|呢|么|吧|多少|几点|几度|怎么样|什么|在哪|哪里|有没有|能不能|好不好|行不行|是谁)\s*$`,
	)
	enCompleteRe = regexp.MustCompile(
		`(?i)^(?:please\s+)?(?:turn\s+(?:on|off)|open|close|play|pause|stop|resume|mute|cancel|set|dim|brighten|what|how|when|where|is|are)\s+\S+.*$`,
	)
	enIncompleteTailRe = regexp.MustCompile(`(?i)\b(?:the|a|an|to|for|of|in|on|at|with|and|or|but|my|please)\s*$`)
	incompleteEndings  = [...]string{
		"那个", "这个", "帮我", "给我", "我想", "我要", "请问", "如果", "但是",
		"然后", "还有", "而且", "并且", "或者", "因为", "所以", "就是",
		"把", "的", "地", "得", "在", "和", "跟", "与", "从", "到",
		"呃", "嗯", "啊", "哎",
	}
)

// IsSemanticallyComplete returns true only when a partial transcript looks like
// a grammatically complete request or question rather than a mid-sentence pause.
func IsSemanticallyComplete(text string) bool {
	cleaned := trailingPunctRe.ReplaceAllString(strings.TrimSpace(text), "")
	if utf8.RuneCountInString(cleaned) < 4 {
		return false
	}
	if zhCompleteRe.MatchString(cleaned) {
		return true
	}
	if enCompleteRe.MatchString(cleaned) && !enIncompleteTailRe.MatchString(cleaned) {
		return true
	}
	for _, suf := range incompleteEndings {
		if strings.HasSuffix(cleaned, suf) {
			return false
		}
	}
	return false
}

func (c *nodeConn) stopEndpointWatcherLocked() {
	if c.endpointCancel != nil {
		c.endpointCancel()
		c.endpointCancel = nil
	}
}

func (c *nodeConn) startEndpointWatcherLocked(parentCtx context.Context, turnID string, gen uint64, vadMS int, gentle bool) {
	c.stopEndpointWatcherLocked()
	if c.server.deps.Endpointer == nil {
		return
	}
	watchCtx, cancel := context.WithCancel(parentCtx)
	c.endpointCancel = cancel

	softSil := c.server.deps.EndpointSoftSilenceMS
	if softSil <= 0 {
		softSil = defaultSoftSilenceMS
	}
	hardSil := c.server.deps.EndpointHardSilenceMS
	if hardSil <= 0 {
		hardSil = defaultHardSilenceMS
	}
	if vadMS > hardSil {
		hardSil = vadMS
	}
	if gentle {
		softSil = max(softSil, gentleSoftSilenceMS)
		hardSil = max(hardSil, gentleHardSilenceMS)
	}

	go func() {
		defer cancel()
		ticker := time.NewTicker(endpointPollInterval)
		defer ticker.Stop()

		lastLen := 0
		lastCheckedSpeechEnd := -1
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
			}

			c.mu.Lock()
			if c.closed || !c.awaitingAudio || c.activeTurnID != turnID || c.activeGen != gen || c.audioOverflow {
				c.mu.Unlock()
				return
			}
			curLen := len(c.audioBuf)
			if curLen < endpointMinCaptureBytes || curLen == lastLen {
				c.mu.Unlock()
				continue
			}
			// Snapshot an even-byte slice capped to 15s for the stateless helper check.
			snapLen := min(curLen, 15*16000*2) &^ 1
			pcm := make([]byte, snapLen)
			copy(pcm, c.audioBuf[:snapLen])
			lastLen = curLen
			c.mu.Unlock()

			callCtx, cancelCall := context.WithTimeout(watchCtx, endpointCallTimeout)
			res, err := c.server.deps.Endpointer.CheckEndpoint(callCtx, pcm, softSil)
			cancelCall()
			if err != nil {
				if watchCtx.Err() != nil {
					return
				}
				continue
			}
			if !res.SpeechDetected || res.SpeechMS < endpointMinSpeechMS {
				continue
			}

			effHard := hardSil
			if res.DurationMS >= 10500 {
				effHard = min(effHard, 700)
			} else if res.DurationMS >= 7500 {
				effHard = min(effHard, 900)
			}
			if gentle {
				effHard = max(effHard, 900)
			}

			reason := ""
			if res.TrailingSilenceMS >= effHard {
				reason = "hub_silero"
			} else if res.SpeechMS >= endpointMinSemanticMS && res.TrailingSilenceMS >= softSil &&
				res.LastSpeechEndMS != lastCheckedSpeechEnd {
				lastCheckedSpeechEnd = res.LastSpeechEndMS
				if IsSemanticallyComplete(res.Text) {
					reason = "hub_semantic"
				}
			}
			if reason == "" {
				continue
			}

			c.mu.Lock()
			stillCapturing := !c.closed && c.awaitingAudio && c.activeTurnID == turnID && c.activeGen == gen
			c.mu.Unlock()
			if !stillCapturing {
				return
			}
			if err := c.writeJSON(map[string]any{
				"type":       "stop_capture",
				"turn_id":    turnID,
				"generation": gen,
				"reason":     reason,
			}); err == nil {
				slog.InfoContext(watchCtx, "nodelink hub endpoint triggered stop_capture",
					"node_id", c.profile.NodeID, "turn_id", turnID, "reason", reason,
					"duration_ms", res.DurationMS, "speech_ms", res.SpeechMS, "trailing_silence_ms", res.TrailingSilenceMS)
			}
			return
		}
	}()
}
