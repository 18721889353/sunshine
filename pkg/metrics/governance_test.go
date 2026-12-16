package metrics

import (
	"strings"
	"testing"
	"time"
)

// TestGovernanceStats_Ratios 信号比/夜间误报率口径与除零边界。
func TestGovernanceStats_Ratios(t *testing.T) {
	empty := GovernanceStats{}
	if empty.SignalRatio() != 1 || empty.NightFalseRate() != 0 {
		t.Errorf("空统计应信号比=1 夜间误报率=0, got %v/%v", empty.SignalRatio(), empty.NightFalseRate())
	}
	s := GovernanceStats{AlertsPushed: 3, AlertsSuppressed: 1, NightAlertsPushed: 2, NightFlaps: 1}
	if got := s.SignalRatio(); got != 0.75 {
		t.Errorf("信号比应 0.75, got %v", got)
	}
	if got := s.NightFalseRate(); got != 0.5 {
		t.Errorf("夜间误报率应 0.5, got %v", got)
	}
	// 防御：抖动数异常超过推送数时钳到 100%
	bad := GovernanceStats{NightAlertsPushed: 1, NightFlaps: 3}
	if got := bad.NightFalseRate(); got != 1 {
		t.Errorf("夜间误报率应钳到 1, got %v", got)
	}
}

// TestIsNight_Boundaries 夜间窗口边界（22:00-08:00）。
func TestIsNight_Boundaries(t *testing.T) {
	cases := []struct {
		hour int
		want bool
	}{
		{21, false}, {22, true}, {23, true},
		{0, true}, {7, true}, {8, false}, {12, false},
	}
	for _, c := range cases {
		ts := time.Date(2026, 12, 7, c.hour, 30, 0, 0, time.Local)
		if got := isNightIn(ts, nil); got != c.want {
			t.Errorf("hour=%d isNight=%v want %v", c.hour, got, c.want)
		}
	}
}

// TestIsNightIn_Timezone 守护时区配置：UTC 服务器 + 东八区值班人，
// 直接用 t.Hour() 会让夜间窗口偏移 8 小时，夜间误报率完全失真。
func TestIsNightIn_Timezone(t *testing.T) {
	sh, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Skipf("tzdata 不可用: %v", err)
	}
	utc15 := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC) // 东八区 23:00
	if isNightIn(utc15, nil) {
		t.Error("UTC 15:00 按本地时区不应判夜间")
	}
	if !isNightIn(utc15, sh) {
		t.Error("东八区 23:00 应判夜间")
	}
	utc1 := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC) // 东八区 09:00
	if isNightIn(utc1, sh) {
		t.Error("东八区 09:00 不应判夜间")
	}
}

// TestRenderGovernanceKPI 渲染格式：空统计不输出，有统计给出两个比例与分子分母。
func TestRenderGovernanceKPI(t *testing.T) {
	if got := RenderGovernanceKPI(GovernanceStats{}); got != "" {
		t.Errorf("空统计不应输出治理行, got %q", got)
	}
	s := GovernanceStats{AlertsPushed: 3, AlertsSuppressed: 1, NightAlertsPushed: 2, NightFlaps: 1}
	line := RenderGovernanceKPI(s)
	for _, want := range []string{"推送 3", "收敛抑制 1", "抑制率 25%", "夜间误报率 50%", "1/2"} {
		if !strings.Contains(line, want) {
			t.Errorf("治理行应含 %q, got %q", want, line)
		}
	}
	// 追加不破坏原有报告结构
	text := appendGovernanceKPI("📊 test 指标报告\n正文\n", s)
	if !strings.HasPrefix(text, "📊 test 指标报告\n") || !strings.Contains(text, "抑制率 25%") {
		t.Errorf("追加治理行异常: %q", text)
	}
	// 无夜间告警时不得显示 "0%（0/0）"——0/0 比例无意义且像统计坏掉，
	// 应明确标"无夜间告警"。
	day := RenderGovernanceKPI(GovernanceStats{AlertsPushed: 2})
	if !strings.Contains(day, "无夜间告警") || strings.Contains(day, "0/0") {
		t.Errorf("无夜间告警应显示'无夜间告警'而非 0/0, got %q", day)
	}
}
