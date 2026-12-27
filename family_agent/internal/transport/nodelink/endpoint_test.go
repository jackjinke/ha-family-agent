package nodelink

import "testing"

func TestIsSemanticallyComplete(t *testing.T) {
	complete := []string{
		"把客厅的灯打开。",
		"把主卧电视关了",
		"床头灯带亮度调到百分之二十，把射灯关掉",
		"今天天气怎么样？",
		"现在几点了呢",
		"Please turn on the kitchen light",
		"Pause the music",
	}
	for _, s := range complete {
		if !IsSemanticallyComplete(s) {
			t.Errorf("expected complete for %q", s)
		}
	}

	incomplete := []string{
		"把客厅那个",
		"帮我把",
		"我想",
		"打开",
		"然后",
		"你好你好",
		"好的",
		"嗯",
	}
	for _, s := range incomplete {
		if IsSemanticallyComplete(s) {
			t.Errorf("expected incomplete for %q", s)
		}
	}
}
