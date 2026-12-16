package metrics

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// ============================================================================
// 多窗口 BurnRate：Google SRE 短窗 + 长窗联合判定
//
// 单窗口 BurnRate 与错误率线性相关（旧 EvaluateSLO 已诚实说明），
// 独立告警没有额外价值；多窗口要求【短窗正在燃烧】且【长窗持续燃烧】
// 同时成立，才能过滤掉瞬时抖动。
//
// 【阈值口径】燃烧策略刻意与 DiagnosisThresholds 解耦：
//   - DiagnosisThresholds 描述"单窗口错误率告警"（5%/20% 双档）
//   - BurnRateTracker 描述"错误预算燃烧速度"（允许错误率 + 倍数）
//   用 ToSLO() 推导会让 BurnRateCritical = 20%/5% = 4x——与文档承诺的
//   Google SRE 14.4x 不符，且 4x 等于"错误率到 20% 就确认"，失去
//   多窗口过滤抖动的意义。故本类型自带策略，默认 0.99 可用性 + 14.4x。
//
// 样本来源：周期报告的窗口差分（不额外拉 Prometheus），进程内累计、
// 重启清零——不引入外部存储依赖。
// ============================================================================

const (
	defaultShortBurnWindow = 5 * time.Minute
	defaultLongBurnWindow  = time.Hour
	maxBurnSamples         = 4096 // 1h 窗口 / 1s 最小报告间隔的防御上限
)

// BurnRateWindow 一个观察窗口。Name 为空时用时长生成展示名。
type BurnRateWindow struct {
	Name     string
	Duration time.Duration
}

// burnSample 一个报告窗口的入口事件计数（增量，不是累计）。
type burnSample struct {
	at   time.Time
	good uint64
	bad  uint64
}

// BurnRateTracker 保存最近长窗内的入口 SLI 样本，供多窗口评估。
// 仅报告器 run goroutine 访问，无锁。
type BurnRateTracker struct {
	short BurnRateWindow
	long  BurnRateWindow
	// policy 燃烧判定策略（允许错误率 + 倍数阈值），与诊断阈值解耦。
	policy  SLO
	samples []burnSample
}

// NewBurnRateTracker 构造跟踪器；窗口零值回落默认 5m/1h，策略用框架基线。
func NewBurnRateTracker(short, long BurnRateWindow) *BurnRateTracker {
	return NewBurnRateTrackerWithPolicy(short, long, defaultSLO())
}

// NewBurnRateTrackerWithPolicy 构造跟踪器并指定燃烧策略（业务可覆盖默认基线）。
func NewBurnRateTrackerWithPolicy(short, long BurnRateWindow, policy SLO) *BurnRateTracker {
	if short.Duration <= 0 {
		short = BurnRateWindow{Name: "5m", Duration: defaultShortBurnWindow}
	} else if short.Name == "" {
		short.Name = short.Duration.String()
	}
	if long.Duration <= 0 || long.Duration <= short.Duration {
		long = BurnRateWindow{Name: "1h", Duration: defaultLongBurnWindow}
		if long.Duration <= short.Duration {
			if short.Duration > math.MaxInt64/12 {
				// 溢出防御：极短窗口名推导长窗口时 *12 可能溢出成负值，
				// 负窗口会让 EvaluateAt 的 cutoff 落在未来 → 永不告警且无提示。
				long = BurnRateWindow{Name: "1h", Duration: defaultLongBurnWindow}
			} else {
				long = BurnRateWindow{Name: (short.Duration * 12).String(), Duration: short.Duration * 12}
			}
		}
	} else if long.Name == "" {
		long.Name = long.Duration.String()
	}
	p := policy.normalize()
	// 【配置错误必须可见】非法 Availability（>1/NaN/Inf）会让 EvaluateAt 静默返回
	// Valid=false（BurnRate 告警彻底失效），与 EvaluateSLO 的 "invalid-availability"
	// 可见标记不一致，也违背本库"脏配置留启动 WARN"的既定哲学（见 validateRawThresholds）。
	// 行为仍为"不判定"（不误报），此处只补可见性让业务方能排查。
	// Availability==1 是合法的"零容忍"分支（见 EvaluateAt），不在告警之列。
	if p.Availability > 1 || math.IsNaN(p.Availability) || math.IsInf(p.Availability, 0) {
		logWarnf("BurnRate SLO.Availability 非法（%v）：应为 0~1 有限数；多窗口 BurnRate 将不判定，请检查配置", p.Availability)
	}
	return &BurnRateTracker{short: short, long: long, policy: p}
}

// Observe 记录一个报告窗口的入口 SLI（good/bad 为该窗口增量）。
func (t *BurnRateTracker) Observe(now time.Time, sli SLI) {
	if t == nil {
		return
	}
	t.samples = append(t.samples, burnSample{at: now, good: sli.GoodEvents, bad: sli.BadEvents})
	t.prune(now)
}

// prune 清理超出长窗的样本，并限制总长度防无限增长。
func (t *BurnRateTracker) prune(now time.Time) {
	cutoff := now.Add(-t.long.Duration)
	i := 0
	for i < len(t.samples) && t.samples[i].at.Before(cutoff) {
		i++
	}
	if i > 0 {
		t.samples = append([]burnSample(nil), t.samples[i:]...)
	}
	if len(t.samples) > maxBurnSamples {
		t.samples = append([]burnSample(nil), t.samples[len(t.samples)-maxBurnSamples:]...)
	}
}

// WindowBurn 单个窗口的燃烧结果。
type WindowBurn struct {
	Name     string
	Duration time.Duration
	BurnRate float64 // 1 = 按目标速率消耗预算，>阈值倍数 = 超速
	Alerting bool
	Samples  uint64
}

// MultiWindowResult 多窗口联合评估结果。
type MultiWindowResult struct {
	Windows  []WindowBurn
	Alerting bool // 短窗与长窗同时超速才为 true
	Valid    bool // SLO 配置非法时为 false（不误报）
}

// Evaluate 按当前样本与当前时间计算多窗口 BurnRate。
func (t *BurnRateTracker) Evaluate() MultiWindowResult {
	return t.EvaluateAt(time.Now())
}

// EvaluateAt 按注入时间计算多窗口 BurnRate（可测试；与 prune 共用时间基准）。
// 长窗样本不足（无数据）时短窗即使超速也不确认——防启动初期误报。
func (t *BurnRateTracker) EvaluateAt(now time.Time) MultiWindowResult {
	if t == nil {
		return MultiWindowResult{}
	}
	p := t.policy.normalize()
	allowed := 1 - p.Availability
	if allowed <= 0 || allowed > 1 || math.IsNaN(allowed) || math.IsInf(allowed, 0) {
		// 零错误容忍（Availability=1）：允许错误率视为极小值，任何错误都会得到
		// 超大 BurnRate 并告警——不能静默不判定。静默会让"配了 100% 可用性"的
		// 业务永远收不到告警，且报告里连"无数据"都不显示，无任何提示。
		if p.Availability != 1 {
			return MultiWindowResult{} // 非法配置 → 不判定（避免误报）
		}
		allowed = 1e-9
	}

	result := MultiWindowResult{Valid: true}
	for _, w := range []BurnRateWindow{t.short, t.long} {
		var good, bad uint64
		cutoff := now.Add(-w.Duration)
		for _, s := range t.samples {
			if !s.at.Before(cutoff) {
				good += s.good
				bad += s.bad
			}
		}
		wb := WindowBurn{Name: w.Name, Duration: w.Duration, Samples: good + bad}
		if wb.Samples > 0 {
			errRate := float64(bad) / float64(wb.Samples)
			wb.BurnRate = errRate / allowed
			wb.Alerting = wb.BurnRate >= p.BurnRateCritical
		}
		result.Windows = append(result.Windows, wb)
	}
	if len(result.Windows) == 2 {
		// 短窗与长窗都必须有样本；否则"刚启动的短窗超速"会被误判为持续燃烧。
		result.Alerting = result.Windows[0].Alerting && result.Windows[1].Alerting &&
			result.Windows[0].Samples > 0 && result.Windows[1].Samples > 0
	}
	return result
}

// entrySnapshot 提取系统入口指标快照（HTTP 服务端 + gRPC 服务端），
// 排除 Redis/定时任务/出站调用。renderEntryKPI 与 ComputeEntrySLI 共用本函数，
// 避免"入口口径"两处实现各自演化后漂移。
func entrySnapshot(s *MetricSnapshot) *MetricSnapshot {
	entry := NewMetricSnapshot()
	if s == nil {
		return entry
	}
	for name, agg := range s.Durations {
		base := metricBase(name)
		if base == "http_request" || base == "grpc_server_handling" {
			entry.Durations[name] = agg
		}
	}
	return entry
}

// ComputeEntrySLI 与 renderEntryKPI 同口径：只统计系统入口。
func ComputeEntrySLI(s *MetricSnapshot, sec float64) SLI {
	return ComputeSLI(entrySnapshot(s), "", sec)
}

// RenderMultiWindowBurnRate 渲染 BurnRate 行；无样本时不输出。
func RenderMultiWindowBurnRate(r MultiWindowResult) string {
	if !r.Valid || len(r.Windows) == 0 {
		return ""
	}
	parts := make([]string, 0, len(r.Windows))
	hasData := false
	for _, w := range r.Windows {
		if w.Samples == 0 {
			parts = append(parts, fmt.Sprintf("%s 无数据", w.Name))
			continue
		}
		hasData = true
		mark := ""
		if w.Alerting {
			mark = "⚠"
		}
		parts = append(parts, fmt.Sprintf("%s %.1fx%s", w.Name, w.BurnRate, mark))
	}
	if !hasData {
		return ""
	}
	verdict := "未确认"
	if r.Alerting {
		verdict = "多窗口确认"
	}
	return "🔥 BurnRate：" + strings.Join(parts, " · ") + "（" + verdict + "）"
}

// appendMultiWindowBurnRate 把 BurnRate 行追加到报告末尾。
func appendMultiWindowBurnRate(text string, r MultiWindowResult) string {
	line := RenderMultiWindowBurnRate(r)
	if line == "" {
		return text
	}
	return strings.TrimRight(text, "\n") + "\n" + line + "\n"
}
