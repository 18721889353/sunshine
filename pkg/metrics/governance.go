package metrics

import (
	"fmt"
	"strings"
	"time"
)

// ============================================================================
// 告警治理 KPI：信号比 + 夜间误报率
//
// 来源：报告器自身的推送/收敛状态（进程内累计，重启清零），不依赖外部存储。
// 目的：让"告警有没有价值"可观测——只知道"发了多少告警"不够，
// 还要知道其中多少是真信号、多少是夜间抖动。
// ============================================================================

// GovernanceStats 告警治理计数（仅 run goroutine 访问，无锁）。
type GovernanceStats struct {
	// AlertsPushed 实际推送的即时告警数（有效信号）。
	AlertsPushed uint64
	// AlertsSuppressed 被指纹收敛抑制的重复告警数（噪声）。
	AlertsSuppressed uint64
	// NightAlertsPushed 夜间（22:00-08:00）实际推送的告警数。
	NightAlertsPushed uint64
	// NightFlaps 夜间告警后在收敛窗口内恢复的次数（视为误报/抖动）。
	NightFlaps uint64
}

// SignalRatio 信号比 = 实际推送 / (实际推送 + 被抑制)。
// 越高说明告警越干净；没有告警时视为 1（无噪声）。
// 注意：持续抖动时被抑制数会远大于推送数，比值会跌到个位数——
// 渲染时用"抑制率"表述更不易被误读为"告警质量差"，见 RenderGovernanceKPI。
func (s GovernanceStats) SignalRatio() float64 {
	total := s.AlertsPushed + s.AlertsSuppressed
	if total == 0 {
		return 1
	}
	return float64(s.AlertsPushed) / float64(total)
}

// NightFalseRate 夜间误报率 = 夜间抖动恢复数 / 夜间推送数。
// 没有夜间告警时返回 0（分母为 0 不臆造比例）。
func (s GovernanceStats) NightFalseRate() float64 {
	if s.NightAlertsPushed == 0 {
		return 0
	}
	rate := float64(s.NightFlaps) / float64(s.NightAlertsPushed)
	if rate > 1 {
		return 1 // 防御：统计口径异常时不超过 100%
	}
	return rate
}

// isNightIn 用指定时区判夜间窗口；loc=nil 用 t 自身时区。
// 【为什么可配置】UTC 服务器上本地时区是 UTC，值班人却在东八区：
// 直接用 t.Hour() 会把"夜间窗口"整体偏移 8 小时，夜间误报率毫无意义。
func isNightIn(t time.Time, loc *time.Location) bool {
	if loc != nil {
		t = t.In(loc)
	}
	h := t.Hour()
	return h >= 22 || h < 8
}

// RenderGovernanceKPI 渲染治理 KPI 行；无告警统计时返回空（不打扰正常报告）。
// 不接收 now：夜间判定发生在告警推送时（fastCheck 的 isNightIn(now, nightLoc)），
// 渲染时按当前时间重判会让"23:59 告警、00:01 恢复"这类跨夜场景统计错位。
func RenderGovernanceKPI(s GovernanceStats) string {
	if s.AlertsPushed == 0 && s.AlertsSuppressed == 0 {
		return ""
	}
	// 【口径澄清】"推送 N · 收敛抑制 M" 比直接给"信号比"更不易误读：
	// 持续抖动时抑制数远大于推送数，直接显示"信号比 3%"会让运维以为告警全废，
	// 实际含义是"重复告警被压掉了多少"（治理成效，不是告警质量）。
	night := "无夜间告警"
	if s.NightAlertsPushed > 0 {
		night = fmt.Sprintf("%.0f%%（%d/%d）", s.NightFalseRate()*100, s.NightFlaps, s.NightAlertsPushed)
	}
	return fmt.Sprintf("📈 告警治理：推送 %d · 收敛抑制 %d（抑制率 %.0f%%）· 夜间误报率 %s",
		s.AlertsPushed, s.AlertsSuppressed, (1-s.SignalRatio())*100, night)
}

// appendGovernanceKPI 把治理 KPI 追加到报告末尾（不改动既有报告结构）。
func appendGovernanceKPI(text string, s GovernanceStats) string {
	line := RenderGovernanceKPI(s)
	if line == "" {
		return text
	}
	return strings.TrimRight(text, "\n") + "\n" + line + "\n"
}
