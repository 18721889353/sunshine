package metrics

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// ============================================================================
// 指标报告器：周期采集 → 窗口差分 → 诊断 → 渲染 → 企微推送。
//
// 双节奏（从网关移植，线上验证）：
//   - 周期推送（默认 60s）：完整报告，含运行时指标
//   - 快速巡检（5s）：诊断结论变化就即时补推，异常秒级发现，不等下个周期
//
// 关键不变量：
//   - prev/prevPeriodic/lastCode/lastFastAt/lastPeriodicAt 只在【推送成功】后推进
//     （例外：fastCheck 的恢复 / 收敛抑制分支推进快照基准；"结论未变"分支
//      按【样本数】推进——累积约 MinSamples 个窗口样本或超过一个报告间隔才重置，
//      否则低 QPS 接口每轮 delta 被清零、MinSamples 永远无法满足而漏报。
//      这些都不是"等待重试"：基准长期停滞会让突发错误被历史正常流量稀释。）
//     ——推送失败、防抖中、失败退避中保留现场，下个巡检点重试，
//     否则一次推送失败会吞掉异常告警。
//   - 防抖：两次即时推送至少间隔 30s（企微限频 20 条/分钟）。
// ============================================================================

const (
	// defaultReportInterval 默认报告间隔。
	defaultReportInterval = 60 * time.Second
	// minReportInterval 最小间隔：企微限频 20 条/分钟，低于 10s 有风险，钳制。
	minReportInterval = 10 * time.Second
	// fastCheckInterval 快速巡检节奏：异常要秒级发现。
	fastCheckInterval = 5 * time.Second
	// fastPushDebounce 即时推送防抖（周期推送不刷新该计时）。
	fastPushDebounce = 30 * time.Second
	// defaultAlertConvergeWindow 夜间误报率统计的兜底窗口（5 分钟）：
	// 夜间告警后短时间内恢复视为抖动；该统计独立于收敛开关。
	// 收敛功能默认不启用（见 effectiveConvergeWindow），此常量不作收敛默认值。
	defaultAlertConvergeWindow = 5 * time.Minute
	// maxReportInterval 最大报告间隔：超过 1 天的周期报告没有运维意义，
	// 且 intervalSec*time.Second 在超大值时 int64 溢出会静默产生异常 ticker
	// （监控自己停摆却无感知）。钳到上限并留 WARN。
	maxReportInterval = 24 * time.Hour
)

// ============================================================================
// 报告器自监控指标（大厂标准：监控系统必须自监控）
//
// 为什么必须有：报告器是"监控的监控"。它自身故障（webhook 持续失败/被限频/
// 网络断）时只有被限流的 WARN 日志，Prometheus 无法告警"报告器挂了"——
// 运维分不清"群里没消息"是业务正常还是报告器故障。
//
// 三个指标覆盖，【口径严格分离】（Prometheus 规范：同一指标同一 label 值
// 必须是同一计数单位，否则失败率分子分母不同单位）：
//   - push_total{result=ok/error/partial}：【纯 URL 粒度】实际 HTTP 推送结果，
//     一次 push() 对 N 个目标推送 → 计 N 次。三者同单位：
//     · ok = 该 URL 全部拆条送达
//     · partial = 该 URL 拆条部分送达（ErrPartialPush），既不是完全成功
//     也不是全部失败，必须单列，否则记 ok 会让失败率低估
//     · error = 该 URL 全部失败
//     失败率 = (error+partial)/(ok+error+partial)，分母不含"没推送"的调用。
//   - push_skipped_total{reason=unrouted}：【按次】因无路由跳过的 push() 调用。
//     "推送未发生"与"推送结果"是两种度量，混进 push_total 会让失败率分母
//     混入不同单位的计数（1 次调用 vs N 次 URL），做失败率告警时会算错。
//   - last_push_timestamp_seconds：time()-值 过大 = 报告器停摆/从未成功推送
//
// ============================================================================
var (
	// reporterPushTotal 推送结果计数（result=ok/error/partial），【纯 URL 粒度】。
	// 只统计真实发生的 HTTP 推送；未发生推送的（无路由）走 push_skipped_total。
	reporterPushTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "metrics_reporter_push_total",
		Help: "Metric reporter webhook push attempts by result (ok/error/partial), per target URL.",
	}, []string{labelResult})

	// reporterPushSkippedTotal 跳过的推送计数（reason=unrouted），【按次】。
	// 与 push_total 分开：unrouted 是"配置漏配导致没推"，按 push() 调用次数计，
	// 不是 URL 粒度——混进 push_total 会污染失败率口径（见上方口径说明）。
	reporterPushSkippedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "metrics_reporter_push_skipped_total",
		Help: "Metric reporter webhook pushes skipped by reason (unrouted), per call.",
	}, []string{labelReason})

	// reporterLastPushTimestamp 上次【至少部分送达】的 Unix 时间戳（gauge）。
	// 监控表达式：time() - metrics_reporter_last_push_timestamp_seconds > 180
	// = 报告器停摆（或从未成功推送，值为 0）。partial 也刷新：该 URL
	// 确有消息送达，报告器仍在工作，不应误报"停摆"。
	reporterLastPushTimestamp = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "metrics_reporter_last_push_timestamp_seconds",
		Help: "Unix timestamp of last successful (including partially delivered) metrics report push (0 if never).",
	})
)

func init() {
	MustRegister(reporterPushTotal, reporterPushSkippedTotal, reporterLastPushTimestamp)
}

// observeReporterPush 记录【一个目标 URL】的推送结果（自监控埋点）。
// ErrPartialPush（拆条部分送达）单列 result="partial"：记成 ok 会让
// error/(ok+error) 把降级当完全成功（失败率低估），记成 error 又会与
// "全部失败"混淆。三者仍是同一计数单位（每目标 URL 一次），口径不混。
func observeReporterPush(err error) {
	result := "ok"
	switch {
	case errors.Is(err, ErrPartialPush):
		result = "partial"
	case err != nil:
		result = "error"
	}
	reporterPushTotal.WithLabelValues(result).Inc()
	if result != "error" {
		reporterLastPushTimestamp.SetToCurrentTime()
	}
}

// 报告类型枚举（yml webhookRoutes 的 types 值，配置与代码匹配的单一来源）。
const (
	ReportTypePeriodic = "periodic" // 周期体检报告
	ReportTypeAlert    = "alert"    // 异常即时告警
)

// 诊断级别键枚举（yml webhookRoutes 的 levels 值）。
const (
	LevelKeyOK       = "ok"
	LevelKeyWarn     = "warn"
	LevelKeyCritical = "critical"
)

// WebhookRoute 一条推送路由规则（对齐 upstreamRoutes 的"按顺序先命中先生效"语义）。
// types / levels 为空表示不限制该维度；urls 可多个（同时推送到多个群）。
type WebhookRoute struct {
	Types    []string // 报告类型：periodic（周期体检）/ alert（异常即时告警），空=不限
	Levels   []string // 诊断级别：ok / warn / critical，空=不限
	Urls     []string // 目标 webhook 地址（多个则全部推送）
	Mentions []string // @ 人列表（企微 userid 或 "@all"）
}

// matches 判断本规则是否命中当前推送场景。
func (r WebhookRoute) matches(reportType string, level DiagnosisLevel) bool {
	if len(r.Types) > 0 && !containsString(r.Types, reportType) {
		return false
	}
	if len(r.Levels) > 0 && !containsString(r.Levels, levelKey(level)) {
		return false
	}
	return len(r.Urls) > 0
}

// levelKey 把诊断级别转成稳定的配置键（ok/warn/critical）。
// 不用 level.String()——那是中文展示文案（"正常"/"警告"/"严重"），
// 配置枚举必须是稳定的英文，否则改文案就会破坏线上配置。
func levelKey(level DiagnosisLevel) string {
	switch level {
	case DiagnosisOK:
		return LevelKeyOK
	case DiagnosisWarn:
		return LevelKeyWarn
	case DiagnosisCritical:
		return LevelKeyCritical
	}
	return "unknown"
}

func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// Reporter 持有报告器生命周期状态。
// prev/prevPeriodic/lastCode/lastFastAt/lastPeriodicAt 等只在 push 成功后推进
// （失败保留现场；结论未变/恢复/被收敛抑制时只推进快照基准，见 fastCheck）。
type Reporter struct {
	routes   []WebhookRoute // 推送路由规则（按顺序先命中先生效）
	interval time.Duration
	prev     *MetricSnapshot // fastCheck 上次成功推送快照（GatherFast 口径），仅 run goroutine 访问
	// prevPeriodic 周期报告专用快照（GatherDefault 口径）。必须与 prev 隔离：
	// GatherFast ⊆ GatherDefault，共用会让周期报告对 default-only 指标
	// （go_gc_duration_seconds / process_cpu_seconds_total）把累计全量当窗口增量。
	prevPeriodic        *MetricSnapshot
	lastRuntime         map[string]map[string]float64 // 最近一次周期采集的 runtime gauges（fastCheck 告警补上下文用）
	lastCode            string                        // 上次诊断 code，仅 run goroutine 访问
	lastPeriodicAt      time.Time                     // 上次周期报告快照时间（周期窗口基准）
	lastFastAt          time.Time                     // 上次 fastCheck 快照时间（即时告警窗口基准）
	lastImmediatePushAt time.Time                     // 上次即时推送时间（防抖）
	lastFailAt          time.Time                     // 上次推送失败时间（失败退避）
	instance            string                        // 实例标识（hostname）
	appName             string                        // 应用名（标题前缀，如 fuliApiGo；空=回落 sunshine）
	enabledComponents   []string                      // 启用的配置段（周期报告按此展示指标；空=全部）
	thresholds          DiagnosisThresholds           // 诊断阈值（零值 → 用默认）
	hook                DiagnosisHook                 // 业务定制诊断钩子（nil → 走框架通用诊断）
	// alertFingerprints 每个异常指纹（diag.Code）上次成功告警的时间。
	// 用于收敛"异常→恢复→再异常"的抖动刷屏；仅 run goroutine 访问。
	alertFingerprints map[string]time.Time
	// lastSuppressedCode 当前处于收敛抑制中的异常指纹。
	// 收敛分支不更新 lastCode（窗口过期后仍要能推送），同一复发事件会被
	// 5s 巡检反复命中；用它保证 AlertsSuppressed 按【事件】而非巡检轮次累加。
	lastSuppressedCode string
	convergeWindow     time.Duration    // 收敛窗口：0/负数=不收敛；正数=收敛窗口，见 effectiveConvergeWindow
	gov                GovernanceStats  // 告警治理 KPI 计数（信号比/夜间误报率）
	burnTracker        *BurnRateTracker // 多窗口 BurnRate 样本跟踪器
	burnRateAlerting   bool             // 是否把多窗口 BurnRate 并入告警诊断
	lastAlertAt        time.Time        // 上次即时告警时间（夜间抖动判定）
	lastAlertNight     bool             // 上次即时告警是否发生在夜间
	nightLoc           *time.Location   // 夜间判定时区（nil=本地时区，见 WithNightTimezone）
	// consecutiveGatherFails fastCheck 链连续采集失败次数；periodicGatherFails
	// 周期链独立计数。两条链读的是不同 Registry（GatherDefault=全局默认含 go_*/process_*，
	// GatherFast=自定义 Fast），不能共用一个计数器：fastCheck 每 5s 成功一次就会把
	// 周期链的失败计数清零，导致 GatherDefault 单独失效时永远达不到告警阈值。
	consecutiveGatherFails int
	periodicGatherFails    int
	collectorAlertAt       time.Time                       // 上次"采集失败"告警时间（独立限流）
	gatherFn               func() (*MetricSnapshot, error) // 测试注入；nil 走 GatherFast
	done                   chan struct{}
	// ctx/cancel：push 的生命周期上下文——Stop 时 cancel 可立即中断在途 webhook 请求，
	// 不必等满 webhookTimeout(5s)；context.Background() 不感知 done，无法取消
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

var (
	reportMu       sync.Mutex
	reportInstance *Reporter

	// 日志限流：gather 持续失败时（如 registry 异常），periodic+fastCheck
	// 每 5s 会刷一条 WARN——日志风暴会淹没其他告警，且浪费 IO。
	// 大厂标准：同类错误周期内只打一条，被抑制的计数在下一条日志里汇总。
	gatherLogMu      sync.Mutex
	gatherLogLastAt  time.Time
	gatherLogSkipped int
)

// logGatherError 限流输出 gather 失败日志（同一类错误 logRateLimit 内只打一条）。
func logGatherError(stage string, err error) {
	gatherLogMu.Lock()
	defer gatherLogMu.Unlock()
	now := time.Now()
	if !gatherLogLastAt.IsZero() && now.Sub(gatherLogLastAt) < logRateLimit {
		gatherLogSkipped++
		return
	}
	skipped := gatherLogSkipped
	gatherLogSkipped = 0
	gatherLogLastAt = now
	if skipped > 0 {
		logWarnf("%s failed: %v ( suppressed %d similar errors in last %s )", stage, err, skipped, logRateLimit)
		return
	}
	logWarnf("%s failed: %v", stage, err)
}

// logRateLimit 同类 gather 错误日志的最小间隔。
const logRateLimit = time.Minute

// collectorFailThreshold 连续采集失败多少次后发"监控失明"告警。
// 5s 巡检 × 3 = 15s 持续失败；单次 GC 抖动/瞬时 registry 错误不会误报。
const collectorFailThreshold = 3

// collectorAlertThrottle "采集失明"自监控告警的最小推送间隔。
// 【必须独立于告警收敛配置】yml 写 alertConvergeSec:-1 显式关闭收敛时，
// effectiveConvergeWindow() 返回 0；若拿它当节流窗口，条件恒不成立，
// 采集持续失败会每 5s 推一条 Critical（实测 6 轮推 4 条），撞企微
// 20 条/分钟限频并把真正有价值的告警挤掉。
const collectorAlertThrottle = 5 * time.Minute

// handleGatherFailure 限流记录采集失败，并在持续失败时通过 alert 路由告知值班人。
// 【为什么必须有】报告器是"监控的监控"：采集链断了就没有快照可诊断，
// 若只打日志，alert 路由永远收不到异常——群里安静会被误读为"业务正常"，
// 实际是监控已经瞎了。本告警本身是 Critical，不参与指纹收敛，
// 用独立时间戳固定节流，避免持续失败时每 5s 刷一条。
// fails 必须是【调用链自己的】计数器：两条采集链读不同 Registry，
// 共用会让 5s 一次的 fastCheck 成功把周期链的失败次数清零（漏报）。
func (r *Reporter) handleGatherFailure(stage string, err error, fails *int) {
	logGatherError(stage, err)
	if fails == nil {
		return
	}
	*fails++
	if *fails < collectorFailThreshold {
		return
	}
	if !r.collectorAlertAt.IsZero() && time.Since(r.collectorAlertAt) < collectorAlertThrottle {
		return
	}
	d := Diagnosis{
		Level: DiagnosisCritical,
		Code:  "metrics-collector-down",
		Desc:  fmt.Sprintf("指标采集连续失败 %d 次，监控系统可能失去观测能力", *fails),
		Details: []string{
			fmt.Sprintf("%s: %s", stage, RedactWebhookError(err, "")),
		},
	}
	empty := NewMetricSnapshot()
	text := mergeDiagnosisIntoReport(
		RenderReportWithApp(empty, 0, r.instance, r.appName, r.thresholds, r.enabledComponents...),
		d, empty, 0, r.thresholds)
	if pushErr := r.push(text, ReportTypeAlert, d.Level); pushErr != nil {
		logWarnf("collector-down alert push failed: %s", pushErr)
		return // 推送失败不记时间，下轮重试
	}
	r.collectorAlertAt = time.Now()
}

var (
	routeMissLogMu      sync.Mutex
	routeMissLogLastAt  time.Time
	routeMissLogSkipped int
)

// logRouteMiss 限流输出"无匹配路由"日志。
// fastCheck 每 5s 一轮，配置漏配时不能每轮刷一条 WARN（会淹没其他告警）。
func logRouteMiss(reportType string, level DiagnosisLevel) {
	routeMissLogMu.Lock()
	defer routeMissLogMu.Unlock()
	now := time.Now()
	if !routeMissLogLastAt.IsZero() && now.Sub(routeMissLogLastAt) < logRateLimit {
		routeMissLogSkipped++
		return
	}
	skipped := routeMissLogSkipped
	routeMissLogSkipped = 0
	routeMissLogLastAt = now
	if skipped > 0 {
		logWarnf("无匹配路由 type=%s level=%v，跳过推送（同类抑制 %d 条/%s）",
			reportType, level, skipped, logRateLimit)
		return
	}
	logWarnf("无匹配路由 type=%s level=%v，跳过推送", reportType, level)
}

// validateRawThresholds 校验【原始配置】里的脏值（负值/NaN/Inf）。
//
// 为什么单独校验：normalize() 对 "值 <= 0" 一律回落默认，会把负阈值和 NaN
// 静默吞掉——运维配置错误无人知晓。零值合法（表示"用默认"），只查显式非0字段。
func validateRawThresholds(th DiagnosisThresholds) {
	check := func(name string, v float64) {
		if v == 0 {
			return // 零值 = 未配置，合法
		}
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			logWarnf("%s 阈值非有限数或负数（%v）：该值将被回落为默认值，请检查 yml", name, v)
		}
	}
	check("错误率warn", th.ErrRateWarn)
	check("错误率critical", th.ErrRateCritical)
	check("P99warn", th.P99Warn)
	check("P99critical", th.P99Critical)
	// counterRateWarn 是单一正数阈值：负数 / NaN / Inf 都是脏值，统一由
	// normalize() 回落框架基线，并在启动期 WARN。+Inf 会让 "ratePerMin < 阈值"
	// 恒真 → Counter 静默故障永不告警，不能无声运行。
	check("counterRateWarn", th.CounterRateWarn)
}

// validateThresholds 校验最终生效阈值的 warn < critical 关系。
func validateThresholds(th DiagnosisThresholds) {
	check := func(name string, warn, critical float64) {
		if warn >= critical {
			logWarnf("%s 阈值 warn(%.3f) >= critical(%.3f)，告警级别可能失效，请检查 yml", name, warn, critical)
		}
	}
	check("错误率", th.ErrRateWarn, th.ErrRateCritical)
	check("P99", th.P99Warn, th.P99Critical)

	// 有限数校验：NaN 比较恒 false（静默失效）；Inf/负值会让告警永远命中（刷屏）。
	finite := func(name string, vals ...float64) {
		for _, v := range vals {
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				logWarnf("%s 阈值非有限数或负数（%v）：NaN 会静默失效，Inf/负值会导致告警刷屏", name, v)
			}
		}
	}
	finite("错误率", th.ErrRateWarn, th.ErrRateCritical)
	finite("P99", th.P99Warn, th.P99Critical)

	// 绝对值范围：错误率语义 0~1，配置 >1 等于永不告警（静默失效）。
	if th.ErrRateWarn > 1 || th.ErrRateCritical > 1 {
		logWarnf("错误率阈值应 0~1，当前 warn=%.3f critical=%.3f（>1 将永不告警）", th.ErrRateWarn, th.ErrRateCritical)
	}
}

// WithEnabledComponents 按应用 yml 启用的配置段过滤周期报告指标
// （如 ["redis","database","rabbitmq"] 只展示这些组件的指标，含零值）。
// 不设置 = 展示全部 componentSpecs。
func WithEnabledComponents(comps ...string) ReporterOption {
	return func(r *Reporter) {
		r.enabledComponents = comps
	}
}

// WithAppName 设置报告标题中的应用名（如 fuliApiGo）。
// 未设置时回落框架名 "sunshine" 作兜底，但应用接入时【应设置】——
// 标题应显示"哪个服务"，instance(hostname) 显示"哪台机器"。
func WithAppName(name string) ReporterOption {
	return func(r *Reporter) {
		r.appName = name
	}
}

// ReporterOption Reporter 配置选项。
type ReporterOption func(*Reporter)

// WithDiagnosisThresholds 覆盖诊断阈值（不同业务容忍度不同：
// 支付 P99 1s 即严重，静态资源 5s 仍正常）。未覆盖的字段回落默认值。
func WithDiagnosisThresholds(th DiagnosisThresholds) ReporterOption {
	return func(r *Reporter) {
		r.thresholds = th
	}
}

// WithDiagnosisHook 注入业务定制诊断钩子。
// 返回 nil 表示不接管（继续框架通用诊断）；hook panic 会被保护并回落通用诊断，
// 业务诊断 bug 不应打挂整个报告链。
func WithDiagnosisHook(h DiagnosisHook) ReporterOption {
	return func(r *Reporter) {
		r.hook = h
	}
}

// WithWebhookRoutes 配置推送路由规则（按顺序先命中先生效）。
// 由 yml 的 webhookRoutes 经 internal/config 转换传入。
func WithWebhookRoutes(routes []WebhookRoute) ReporterOption {
	return func(r *Reporter) {
		r.routes = routes
	}
}

// WithNightTimezone 设置"夜间误报率"KPI 的判定时区（如 time.LoadLocation("Asia/Shanghai")）。
// 默认 nil = 用告警发生时的本地时区；UTC 服务器 + 东八区值班人必须显式设置，
// 否则 22:00-08:00 夜间窗口整体偏移 8 小时，夜间误报率完全失真。
func WithNightTimezone(loc *time.Location) ReporterOption {
	return func(r *Reporter) {
		r.nightLoc = loc
	}
}

// WithAlertConvergeWindow 设置告警指纹收敛窗口（同一异常恢复后反复出现的抑制时长）。
// 0 / 负数 = 不收敛（每次异常复发都告警）；正数 = 收敛窗口（如 5 分钟）。
// 启用后 warn 级重复告警被抑制，仅用于需要防抖动刷屏的场景。
func WithAlertConvergeWindow(d time.Duration) ReporterOption {
	return func(r *Reporter) {
		r.convergeWindow = d
	}
}

// effectiveConvergeWindow 返回最终生效的收敛窗口；返回 0 表示不收敛。
// 默认必须是 0：收敛分支不更新 lastCode，若默认给正数窗口，异常复发会被静默。
func (r *Reporter) effectiveConvergeWindow() time.Duration {
	if r.convergeWindow > 0 {
		return r.convergeWindow
	}
	return 0
}

// WithBurnRateAlerting 是否把多窗口 BurnRate 确认结果并入告警诊断。
// 默认关闭（只在报告里展示 BurnRate 数值）；开启后短窗+长窗同时超速会产生
// Critical 诊断，Code 为组合指纹（业务 Code + burn-rate:multi-window），
// 保证 BurnRate 持续告警期间业务诊断变化仍能被 fastCheck 感知，不吞业务告警。
func WithBurnRateAlerting(enabled bool) ReporterOption {
	return func(r *Reporter) {
		r.burnRateAlerting = enabled
	}
}

// mergeBurnRateDiagnosis 合并多窗口 BurnRate 诊断（仅在开启时生效）。
func (r *Reporter) mergeBurnRateDiagnosis(d *Diagnosis) {
	if r == nil || d == nil || !r.burnRateAlerting || r.burnTracker == nil {
		return
	}
	res := r.burnTracker.Evaluate()
	if !res.Alerting {
		return
	}
	burn := Diagnosis{
		Level: DiagnosisCritical,
		Code:  "burn-rate:multi-window",
		Desc:  RenderMultiWindowBurnRate(res),
	}
	if burn.Level > d.Level {
		// 【不能整体替换】业务诊断的 Desc/Details 是值班人定位故障的依据
		// （哪个接口错误率高、P99 多少）。BurnRate 只是"燃烧速度"的补充证据，
		// 整体替换会把故障定位信息丢掉，只剩一行 "5m 20x · 1h 15x"。
		if d.Level == DiagnosisOK {
			d.Desc = burn.Desc
		} else {
			d.Desc = burn.Desc + "；" + d.Desc
		}
		d.Level = burn.Level
		// 【不能覆盖业务 Code】fastCheck 靠 "Code 是否变化" 判断结论变化并触发即时告警。
		// 若统一改成固定的 burn-rate 指纹，BurnRate 持续告警期间业务诊断从 A 变成 B
		// 会被吞掉（Code 恒等于 lastCode）→ 业务故障漏报（已实测复现）。
		// 组合 Code 同时表达"业务身份 + BurnRate 状态"：
		//   · 业务正常 → burn-rate:multi-window（BurnRate 首次确认能触发告警）
		//   · 业务异常 → 原Code|burn-rate:multi-window（业务变化仍可被感知）
		if d.Code == "" || d.Code == "ok" {
			d.Code = burn.Code
		} else {
			d.Code = d.Code + "|" + burn.Code
		}
		d.Details = append(d.Details, burn.Desc)
	}
}

// diagnose 先跑业务 hook，nil 或 panic 则回落框架通用诊断。
func (r *Reporter) diagnose(s *MetricSnapshot) (d Diagnosis) {
	if r.hook != nil {
		defer func() {
			if rec := recover(); rec != nil {
				logWarnf("diagnosis hook panic, fallback to default: %v", rec)
				d = DiagnoseWithThresholds(s, r.thresholds)
			}
		}()
		if custom := r.hook(s, r.thresholds); custom != nil {
			return *custom
		}
	}
	return DiagnoseWithThresholds(s, r.thresholds)
}

// ReporterSettings 报告器启动设置（业务配置 → 框架的映射）。
// 业务侧（如网关）无法 import 框架 internal/config（Go internal 限制），
// 用本结构体传配置，避免业务复制"总开关 + webhook 校验 + 阈值回落"逻辑。
type ReporterSettings struct {
	Enabled     bool                // 指标体系总开关（false → 不启动，与采集端装配语义一致）
	Routes      []WebhookRoute      // 推送路由规则（按顺序先命中先生效）
	IntervalSec int                 // 周期报告间隔（<=0 默认 60s，<10s 钳到 10s）
	Thresholds  DiagnosisThresholds // 诊断阈值（零值字段自动回落框架默认，见 normalize）
}

// StartWithSettings 按设置启动报告器（幂等）。
// 与框架 internal/config.StartMetricsReporter 同语义——后者供框架模板用，
// 本函数供无法 import internal 的业务模块用；业务 opts 追加在后（可覆盖设置）。
func StartWithSettings(st ReporterSettings, opts ...ReporterOption) {
	if !st.Enabled {
		logWarnln("指标体系总开关关闭（enabled=false），报告器不启动")
		return
	}
	all := []ReporterOption{WithWebhookRoutes(st.Routes), WithDiagnosisThresholds(st.Thresholds)}
	all = append(all, opts...)
	StartReporter(st.IntervalSec, all...)
}

// sanitizeWebhookRoutes 校验并过滤路由：丢弃非法 URL、清理空白、对占位 key
// 留 WARN（不拦截，避免误杀私有化部署）。全空的路由整条丢弃。
// 返回新 slice，不就地复用入参数组：routes 由业务侧通过 WithWebhookRoutes /
// StartWithSettings 传入并持有，就地改写会让业务侧再次读取时看到错位数据。
func sanitizeWebhookRoutes(routes []WebhookRoute) []WebhookRoute {
	out := make([]WebhookRoute, 0, len(routes))
	for _, route := range routes {
		validUrls := make([]string, 0, len(route.Urls))
		for _, u := range route.Urls {
			u = strings.TrimSpace(u)
			host, err := extractWebhookHost(u)
			if err != nil {
				logErrorf("路由 webhook URL 非法，跳过: %v", err)
				continue
			}
			if !IsWeComWebhookHost(host) {
				// 非企微域名仍可用（私有化部署/测试 server），但与主 webhook 同标准留 WARN
				logWarnf("路由 webhook 非企微地址 host=%s（私有化/测试环境可忽略）", host)
			}
			// 生产就绪守卫：模板占位 key 静默通过校验会导致推送失败但启动无感知。
			if isPlaceholderWebhookKey(u) {
				// 绝不打印完整 URL——webhook key 是敏感凭据，泄露进日志=可被盗用推送。
				logWarnf("路由 webhook key 疑似占位值（host=%s），生产部署前必须替换真实 key", host)
			}
			validUrls = append(validUrls, u)
		}
		if len(validUrls) > 0 {
			route.Urls = validUrls
			out = append(out, route)
		}
	}
	return out
}

// StartReporter 按配置启动指标报告器（幂等，重复调用只生效一次）。
// 推送目标由 WithWebhookRoutes 注入（路由规则数组）；无有效路由则 no-op 并留 WARN。
// interval<=0 取默认 60s，低于 10s 钳到 10s（企微限频）。
func StartReporter(intervalSec int, opts ...ReporterOption) {
	// 先钳制秒数再乘 time.Second：超大 intervalSec 直接相乘会 int64 溢出，
	// 溢出成负数会被 <=0 分支兜底成 60s（语义错误），溢出成正数则 ticker 异常。
	maxSec := int(maxReportInterval / time.Second)
	if intervalSec > maxSec {
		logWarnf("intervalSec=%d 超过上限（%d 秒），钳制为 %d 秒——请检查配置单位（是否误填毫秒）", intervalSec, maxSec, maxSec)
		intervalSec = maxSec
	}
	interval := time.Duration(intervalSec) * time.Second
	if interval <= 0 {
		interval = defaultReportInterval
	}
	if interval < minReportInterval {
		interval = minReportInterval
	}

	reportMu.Lock()
	defer reportMu.Unlock()
	if reportInstance != nil {
		return
	}
	pushCtx, pushCancel := context.WithCancel(context.Background())
	r := &Reporter{
		interval:          interval,
		instance:          instanceHostname(),
		done:              make(chan struct{}),
		ctx:               pushCtx,
		cancel:            pushCancel,
		alertFingerprints: make(map[string]time.Time),
		burnTracker:       NewBurnRateTracker(BurnRateWindow{}, BurnRateWindow{}),
	}
	for _, opt := range opts {
		opt(r)
	}
	// 路由校验：非法 URL 的路由直接丢弃（配置错误不该静默运行，更不能推到外部地址）。
	// 校验在 opt 应用之后——routes 由 WithWebhookRoutes 注入，此时才有值。
	r.routes = sanitizeWebhookRoutes(r.routes)
	if len(r.routes) == 0 {
		// 提前返回必须 cancel：context.WithCancel 的 cancel 不调用会泄漏
		// （Go 官方文档要求必须调用；此处父 context 是 Background 不会真泄漏，
		// 但保持与 StopReporter 一致的生命周期语义，避免后续改父 context 时踩坑）。
		pushCancel()
		logWarnln("无有效 webhook 路由，指标报告未启动（群机器人不会收到任何消息）")
		return
	}
	// Gauge 规则 kind 校验：配置错误必须在启动时暴露（未知 kind 的规则会永久失效）。
	for name, spec := range componentSpecs {
		if spec.gaugeRule == nil {
			continue
		}
		switch spec.gaugeRule.kind {
		case gaugeRuleEqZero, gaugeRuleAbove:
		default:
			logErrorf("指标 %s 的 gaugeRule.kind=%q 未知（仅支持 eqZero/above），该规则永久失效", name, spec.gaugeRule.kind)
		}
	}
	// 路由类型覆盖检查：fastCheck 只在"进入异常"时即时推送，若无 alert 类型路由，
	// 异常告警会被静默跳过且 lastCode 仍会更新（下次不再提醒）——运维完全无感知。
	// 启动时显式 WARN，把配置缺失暴露出来。
	var hasPeriodic, hasAlert bool
	for _, route := range r.routes {
		if len(route.Types) == 0 {
			// 空 types = 不限类型，视为同时覆盖
			hasPeriodic, hasAlert = true, true
			break
		}
		if containsString(route.Types, ReportTypePeriodic) {
			hasPeriodic = true
		}
		if containsString(route.Types, ReportTypeAlert) {
			hasAlert = true
		}
	}
	if !hasPeriodic {
		logWarnln("webhook 路由未覆盖 periodic 类型，周期体检报告不会推送")
	}
	if !hasAlert {
		logWarnln("webhook 路由未覆盖 alert 类型，异常即时告警不会推送（静默）")
	}
	// 告警级别覆盖检查：fastCheck 只在"进入异常"时推 alert，若 alert 路由
	// 的 levels 漏配某个级别，该级别告警无路由（push 返回 error 并重试）。
	// 启动时显式 WARN，让配置缺失在部署阶段就暴露，而不是等故障发生。
	var alertWarn, alertCritical bool
	for _, route := range r.routes {
		if len(route.Types) > 0 && !containsString(route.Types, ReportTypeAlert) {
			continue
		}
		if len(route.Levels) == 0 {
			alertWarn, alertCritical = true, true
			continue
		}
		if containsString(route.Levels, LevelKeyWarn) {
			alertWarn = true
		}
		if containsString(route.Levels, LevelKeyCritical) {
			alertCritical = true
		}
	}
	if hasAlert && !alertWarn {
		logWarnln("alert 路由未覆盖 warn 级别：warn 级异常告警无路由，将重试且不推进状态")
	}
	if hasAlert && !alertCritical {
		logWarnln("alert 路由未覆盖 critical 级别：P0/P1 严重告警无路由，将重试且不推进状态")
	}
	// 配置校验（大厂标准：启动时快速发现错误配置，不能静默运行）。
	// 校验 normalize 后的【最终生效值】——只覆盖 warn 而没覆盖 critical 时，
	// critical 回落默认值可能与 warn 反转（如 P99Warn=10s、critical 默认 5s），
	// 告警级别将永远失效。只留 WARN 不阻塞启动：报告器是旁路监控，
	// 不该因阈值配错拖垮主服务。
	validateRawThresholds(r.thresholds) // 先查原始配置（脏值会被 normalize 静默吞掉）
	validateThresholds(r.thresholds.normalize())
	r.wg.Add(1)
	go r.run()
	reportInstance = r
}

// StopReporter 停止报告器并等待在途推送结束。幂等。
func StopReporter() {
	reportMu.Lock()
	r := reportInstance
	reportInstance = nil
	reportMu.Unlock()
	if r == nil {
		return
	}
	// 先 cancel：中断在途 webhook 请求（不必等满 5s webhookTimeout），
	// 再 close(done) 让 run 主循环退出
	r.cancel()
	close(r.done)
	r.wg.Wait()
}

// run 主循环：周期报告 + 快速巡检两个 ticker。
func (r *Reporter) run() {
	defer r.wg.Done()
	periodic := time.NewTicker(r.interval)
	fast := time.NewTicker(fastCheckInterval)
	defer periodic.Stop()
	defer fast.Stop()

	// 启动后立即做一次周期报告（首推 prev=nil，报告全量）。
	// 【必须走 safeRun】首推同样经过采集/诊断/渲染/推送全链路，任一 panic
	// 若穿透 run() 会让推送循环在启动瞬间静默死亡——后续所有 tick 永不执行，
	// 服务健康但指标报告永久停发（与循环内 tick 必须包裹 safeRun 同理）。
	r.safeRun(r.pushReportOnce)

	for {
		select {
		case <-r.done:
			return
		case <-periodic.C:
			r.safeRun(r.pushReportOnce)
		case <-fast.C:
			r.safeRun(r.fastCheck)
		}
	}
}

// safeRun 包裹单次报告任务：panic 只终止本次，不杀整个推送循环。
// 【必须有】run goroutine 若无 recover，pushReportOnce/fastCheck 任一 panic
// 会让推送循环静默死亡——服务健康但指标报告永久停发（曾实测 push_total 卡住）。
func (r *Reporter) safeRun(fn func()) {
	defer func() {
		if e := recover(); e != nil {
			logWarnf("reporter task panic (recovered, next tick retries): %v\n%s", e, debug.Stack())
		}
	}()
	fn()
}

// pushReportOnce 周期报告：采集 → 差分 → 诊断 → 渲染 → 推送。
// 推送成功才推进 prevPeriodic/lastPeriodicAt（lastCode 仅首推初始化）；
// 失败保留现场下轮重试。不碰 fastCheck 的 prev/lastFastAt——两条链采集源
// 不同（GatherDefault ⊃ GatherFast），共用会把 default-only 累计值当窗口增量。
func (r *Reporter) pushReportOnce() {
	cur, err := r.gatherPeriodic()
	if err != nil {
		r.handleGatherFailure("periodic gather", err, &r.periodicGatherFails)
		return
	}
	r.periodicGatherFails = 0 // 周期链采集恢复：只清自己的计数
	// 缓存 runtime gauges：fastCheck 用 GatherFast 不含 go_goroutines/go_memstats，
	// 告警报告会缺运行时上下文（曾实测告警时 goroutine/堆内存行消失）。
	r.cacheRuntime(cur)
	// 【窗口基准独立】周期报告用自己的 lastPeriodicAt，不能与 fastCheck 共用
	// 一个基准——否则谁先推进，另一条的"近 N 秒"标签就与差分窗口对不上。
	window := r.windowSince(r.lastPeriodicAt, r.interval)
	// 【双节奏快照隔离】周期报告必须与 fastCheck 用各自的 prev：
	// GatherFast ⊆ GatherDefault，若共用，周期报告对 default-only 指标
	// （process_cpu_seconds_total / go_gc_duration_seconds 等）因 prev 无该 key
	// 会把累计全量当窗口增量，报告数字严重失真（不会误告警，但排障时被误导）。
	delta := WindowDeltaMetric(r.prevPeriodic, cur)
	// 【首推不判速率】prevPeriodic=nil 时 delta 是全量累计值而非窗口增量，
	// 用名义窗口折算会把累计错误当成窗口内爆发，速率严重高估 → 误告警。
	// 只有真实窗口增量才同时具备"窗口时长"和"速率抑制授权"。
	if r.prevPeriodic != nil {
		delta.WindowSec = window.Seconds()
		delta.RateEligible = true // 周期报告链：唯一允许按速率降噪的链路
	}
	diag := r.diagnose(delta)
	// 【首推不 Observe BurnRate】首推 delta 是全量累计，"近 60s"只是名义窗口，
	// 把累计入口量当 60s 样本灌进 tracker 会污染长窗 1h 内所有样本——
	// 进程运行越久污染越重，BurnRate 永久虚高且首推后 1h 内无法自愈。
	if r.burnTracker != nil && r.prevPeriodic != nil {
		r.burnTracker.Observe(time.Now(), ComputeEntrySLI(delta, window.Seconds()))
	}
	r.mergeBurnRateDiagnosis(&diag)
	text := mergeDiagnosisIntoReport(RenderReportWithApp(delta, window, r.instance, r.appName, r.thresholds, r.enabledComponents...), diag, delta, window.Seconds(), r.thresholds)
	text = appendGovernanceKPI(text, r.gov)
	text = appendMultiWindowBurnRate(text, r.burnTracker.Evaluate())

	if err := r.push(text, ReportTypePeriodic, diag.Level); err != nil {
		logWarnf("push failed, window kept for retry: %s", err)
		r.lastFailAt = time.Now()
		return
	}
	// 推送成功才提交状态（周期报告只推进自己的 prevPeriodic，不碰 fastCheck 的 prev）
	r.prevPeriodic = cur
	// 【lastCode 只由 fastCheck 管理，但首推需初始化】——
	// 若首推不设 lastCode，fastCheck 首次跑时 lastCode="" != code 会
	// 重复推送与首推相同的内容（实测 9:49:06 首推 + 9:49:11 重复告警）。
	// 后续周期仍不更新：否则周期先吃掉异常 code，fastCheck 看到相同 code
	// 会 return，即时告警(alert)永不触发（曾实测：告警时 alert 路由零推送）。
	//
	// 【前提：周期报告确实推送出去】上面的 push 在"无匹配 periodic 路由"时
	// 返回 nil（配置选择，不算故障），并未真正外发。若此时仍把 diag.Code 写进
	// lastCode，一个从未推送的异常会被标记为"已告警"：此后 fastCheck 每轮诊断
	// 同码 → "结论未变"分支 return → 启动即异常时值班人永远收不到告警。
	// 关闭 periodic（3 台小规模部署只留 alert）是合法配置，该场景必须让
	// fastCheck 首轮把异常经 alert 路由推出去。故仅在有 periodic 路由命中时初始化。
	if r.lastCode == "" {
		if _, routed := r.matchRoute(ReportTypePeriodic, diag.Level); routed {
			r.lastCode = diag.Code
		}
	}
	now := time.Now()
	r.lastPeriodicAt = now
	// 周期推送成功说明 webhook 已恢复，清掉失败退避
	r.lastFailAt = time.Time{}
}

// cacheRuntime 缓存周期采集的运行时 Gauge（goroutine/堆内存等）。
// 仅 run goroutine 访问，无锁。
func (r *Reporter) cacheRuntime(s *MetricSnapshot) {
	if s == nil {
		return
	}
	r.lastRuntime = make(map[string]map[string]float64, 2)
	for name, gm := range s.Gauges {
		base := metricBase(name)
		if base == "go_goroutines" || base == "go_memstats_alloc_bytes" {
			cp := make(map[string]float64, len(gm))
			for k, v := range gm {
				cp[k] = v
			}
			r.lastRuntime[name] = cp
		}
	}
}

// mergeRuntime 把缓存的运行时 Gauge 补进 fastCheck 快照——
// GatherFast 刻意不含 runtime（避免 ReadMemStats STW），但告警报告
// 缺 goroutine/堆内存会让值班人失去关键上下文，故用最近一次周期值填充。
func (r *Reporter) mergeRuntime(s *MetricSnapshot) {
	if s == nil || len(r.lastRuntime) == 0 {
		return
	}
	for name, gm := range r.lastRuntime {
		if _, exists := s.Gauges[name]; !exists {
			s.Gauges[name] = gm
		}
	}
}

// fastCheck 快速巡检：诊断结论一变化就立刻补推，不等下个报告周期。
//
// 四重门防刷屏：
//  1. code 变了才算变化（code 不含计数，同级计数增长不算）；
//  2. 只在【进入异常】时即时推——恢复交给周期报告兜底，避免重复；
//  3. 指纹收敛：同一异常恢复后短时间内再次出现不重复推（critical 除外）；
//  4. 距上次即时推送至少 fastPushDebounce。
//
// 关键：lastCode 只在【推送成功/恢复】后更新——推送失败、防抖、退避、
// 被收敛抑制时都不更新，否则异常会被标记为已送达而永远不再告警。
// 快照基准 prev/lastFastAt 则在"结论未变 / 恢复 / 收敛抑制"时也推进
// （这些不是等待重试），只有失败/防抖/退避保留现场。
func (r *Reporter) fastCheck() {
	cur, err := r.gatherFast()
	if err != nil {
		// 【采集失败必须告警】gatherFast 持续失败时没有快照可诊断，
		// 若只打日志，alert 路由永远收不到异常——监控系统静默失效。
		r.handleGatherFailure("fast check gather", err, &r.consecutiveGatherFails)
		return
	}
	r.consecutiveGatherFails = 0 // fast 链采集恢复：只清自己的计数
	// 补 runtime 上下文：GatherFast 不含运行时指标，告警报告必须能看 goroutine/内存。
	r.mergeRuntime(cur)
	// fastCheck 用 lastFastAt 算窗口（上次即时告警快照），不受周期报告推进影响。
	window := r.windowSince(r.lastFastAt, r.interval)
	delta := WindowDeltaMetric(r.prev, cur)
	// 与 pushReportOnce 同口径：首推 prev=nil 时 delta 是全量累计，不判速率。
	// 【快巡链不设 RateEligible】秒级链路恒为"出现即告警"，即使窗口因样本
	// 累积超过 30s 也不做速率抑制——降噪只由指纹收敛 / 防抖承担。
	if r.prev != nil {
		delta.WindowSec = window.Seconds()
	}
	diag := r.diagnose(delta)
	r.mergeBurnRateDiagnosis(&diag)
	if diag.Code == r.lastCode {
		// 结论没变（正常，或已告警的异常仍在持续）。
		// 【推进条件必须是"样本充足"而非"每轮固定推进"】：
		//   · 每轮都推进 → 中低流量接口（每轮 < MinSamples 样本）的错误率诊断
		//     永远被样本不足挡住——delta 每 5s 清零，MinSamples=10 永远无法满足，
		//     "异常秒级发现"对低 QPS 接口完全失效（实测每轮 2 样本时永不告警）。
		//   · 从不推进 → delta 跨越大量历史正常流量，突发错误被稀释漏报
		//    （实测 delta 跨 9000 正常样本时 100 个错误仅占 1.1%）。
		// 按样本数推进两头兼顾：正常流量下每累积约 MinSamples 个样本就重置
		// （delta 里正常样本有限，突发错误占比高，不会被稀释）；低流量下
		// 样本持续累积（MinSamples 可满足）。时间上限兜底防极端长窗口。
		// 推送失败路径在前面已 return，不会走到这里，"失败保留现场"语义不变。
		minSamples := r.thresholds.normalize().MinSamples
		var totalSamples uint64
		for _, agg := range delta.Durations {
			if agg != nil {
				totalSamples += agg.Count
			}
		}
		if totalSamples >= minSamples || time.Since(r.lastFastAt) >= r.interval {
			r.prev = cur
			r.lastFastAt = time.Now()
		}
		return
	}
	if diag.Level == DiagnosisOK {
		// 恢复：不即时推，只更新 code，由周期报告兜底告知
		// 治理 KPI：夜间告警后短时间内恢复视为抖动（误报）。
		// 统计窗口独立于收敛开关——关闭收敛只是不抑制告警，不代表
		// "短时间恢复"这个统计口径消失，否则夜间误报率恒为 0。
		flapWindow := r.effectiveConvergeWindow()
		if flapWindow <= 0 {
			flapWindow = defaultAlertConvergeWindow
		}
		if r.lastAlertNight && !r.lastAlertAt.IsZero() &&
			time.Since(r.lastAlertAt) < flapWindow {
			r.gov.NightFlaps++
		}
		r.lastAlertNight = false
		r.lastCode = diag.Code
		r.lastSuppressedCode = "" // 异常已结束，下次复发是新的抑制事件
		// 恢复后同样重置基准，避免下次异常从旧快照差分被稀释
		r.prev = cur
		r.lastFastAt = time.Now()
		return
	}
	// 告警指纹收敛：同一异常恢复后在收敛窗口内再次出现视为抖动，不重复推送。
	// 不更新 lastCode——窗口过期后若异常仍在，下个巡检点会正常推送。
	// 【critical 不收敛】P0/P1 故障必须立刻触达，不能因"恢复后复发"被静默；
	// 收敛只用于压掉 warn 级抖动噪声。
	converge := r.effectiveConvergeWindow()
	if converge > 0 && diag.Level < DiagnosisCritical {
		if last, ok := r.alertFingerprints[diag.Code]; ok && time.Since(last) < converge {
			// 收敛分支不更新 lastCode，同一复发事件会被 5s 巡检反复命中；
			// KPI 必须按【事件】计一次，否则 5min 窗口内累加约 60 次，
			// "收敛抑制 M / 抑制率"虚高到完全失真。
			if r.lastSuppressedCode != diag.Code {
				r.gov.AlertsSuppressed++ // 收敛掉的噪声也计入 KPI 分母
				r.lastSuppressedCode = diag.Code
			}
			// 【收敛不是推送失败】快照基准照常推进：若让 prev/lastFastAt
			// 停在恢复时刻，窗口过期后推送的 delta 会跨整个收敛窗口，
			// 错误率被期间的正常流量稀释，秒级告警退化成 5 分钟粒度。
			// 与防抖/失败退避不同：那两处是等待重试，必须保留现场。
			r.prev = cur
			r.lastFastAt = time.Now()
			return
		}
	}
	if time.Since(r.lastImmediatePushAt) < fastPushDebounce {
		return // 防抖中：不更新 code，下个巡检点重试
	}
	if !r.lastFailAt.IsZero() && time.Since(r.lastFailAt) < fastPushDebounce {
		return // 上次推送失败，退避期内不再打（避免风暴）
	}

	text := mergeDiagnosisIntoReport(RenderReportWithApp(delta, window, r.instance, r.appName, r.thresholds, r.enabledComponents...), diag, delta, window.Seconds(), r.thresholds)
	// 即时告警标题与周期报告区分——两者窗口语义不同（本条=距上次推送，
	// 周期=固定间隔），混用"指标报告·近0秒"会让值班人困惑"为何0秒"。
	appLabel := r.appName
	if appLabel == "" {
		appLabel = "sunshine"
	}
	text = strings.Replace(text, "📊 "+appLabel+" 指标报告", "⚡ "+appLabel+" 即时告警", 1)
	// 【治理信息只进周期报告】即时告警正文逼近企微 1800 字节截断线，
	// 追加信号比/BurnRate 会把真正的异常明细截掉——值班人要的是故障，不是治理统计。
	if err := r.push(text, ReportTypeAlert, diag.Level); err != nil {
		logWarnf("immediate push failed, will retry: %s", err)
		r.lastFailAt = time.Now()
		return // 现场保留：prev/lastCode 不动，下个巡检点按同一窗口重试
	}
	r.prev = cur
	r.lastCode = diag.Code
	now := time.Now()
	r.lastImmediatePushAt = now
	r.lastFailAt = time.Time{}
	// 治理 KPI 计数（推送成功才计，失败保留现场由下轮重试）
	r.gov.AlertsPushed++
	r.lastSuppressedCode = "" // 新告警已送达，收敛抑制事件结束
	r.lastAlertAt = now
	r.lastAlertNight = isNightIn(now, r.nightLoc)
	if r.lastAlertNight {
		r.gov.NightAlertsPushed++
	}
	// 记录指纹供收敛判定；顺带清理过期条目，防长期运行 map 无限增长。
	if r.alertFingerprints == nil {
		r.alertFingerprints = make(map[string]time.Time)
	}
	r.alertFingerprints[diag.Code] = now
	r.lastFastAt = now // fastCheck 的窗口基准只由自己的成功推送推进
	for code, at := range r.alertFingerprints {
		if now.Sub(at) > 2*converge {
			delete(r.alertFingerprints, code)
		}
	}
}

// gatherFast 快速巡检（5s）：只读 Fast Registry（自定义指标，无 go_*），
// 避免 Go collector 的 ReadMemStats 触发 runtime STW 停顿。
// 测试可注入 gatherFn 替换真实采集。
func (r *Reporter) gatherFast() (*MetricSnapshot, error) {
	if r.gatherFn != nil {
		return r.gatherFn()
	}
	fams, err := Default().GatherFast()
	if err != nil {
		return nil, err
	}
	return CollectFromFamilies(fams), nil
}

// gatherPeriodic 周期报告：读 Default Registry（含 go_goroutines/go_memstats
// 运行时指标，Fast 不含）——60s 一次的 ReadMemStats STW 可接受，且运维报告
// 依赖 goroutine/内存（能力对齐旧版自建报告器，否则报告丢运行时数据）。
func (r *Reporter) gatherPeriodic() (*MetricSnapshot, error) {
	if r.gatherFn != nil {
		return r.gatherFn()
	}
	fams, err := Default().GatherDefault()
	if err != nil {
		return nil, err
	}
	return CollectFromFamilies(fams), nil
}

// push 推送报告文本到 webhook，并统一打自监控埋点。
// 埋点集中在此，避免两处调用点漏打（自监控必须与真实推送严格同步）。
// push 按路由规则推送报告：按顺序先命中先生效，命中规则的 urls 全部推送。
// reportType 为 ReportTypePeriodic/ReportTypeAlert，level 为本次诊断级别。
// 推送失败返回聚合错误（error 已经 webhook 脱敏，见 PushToWebhookWithMentions）。
func (r *Reporter) push(text, reportType string, level DiagnosisLevel) error {
	// ctx 可能为 nil（测试直接构造 &Reporter{}），降级 Background 防 WithTimeout panic
	pushCtx := r.ctx
	if pushCtx == nil {
		pushCtx = context.Background()
	}
	route, ok := r.matchRoute(reportType, level)
	if !ok {
		// 自监控：无路由 = 推送未发生，计入独立的 skipped 指标（按次），
		// 不混入 push_total（URL 粒度）——两者口径不同，混用会污染失败率。
		// 配置漏配在 push_skipped_total{reason="unrouted"} 里可见。
		reporterPushSkippedTotal.WithLabelValues("unrouted").Inc()
		// 【告警不能静默吞掉】fastCheck 只在"推送成功"后推进 lastCode/prev。
		// 若无路由仍返回 nil，该异常会被标记为已推送，恢复前永不再告警——
		// 分级路由一旦 levels 漏配某个级别，告警就无声消失且无任何埋点。
		// 故 alert 类型返回 error：保留现场、下轮重试；埋点走上面的
		// push_skipped_total（没有 URL 推送，按"纯 URL 粒度"的 push_total
		// 不应记 error，否则失败率分母又混进"未发生推送"的计数）。
		// periodic 无路由属配置选择（不想要周期报告），返回 nil 不算故障。
		logRouteMiss(reportType, level)
		if reportType == ReportTypeAlert && level != DiagnosisOK {
			return fmt.Errorf("无匹配告警路由(type=%s level=%v)：告警未送达，状态保留待重试", reportType, level)
		}
		return nil
	}
	var errs []string
	delivered := 0
	for _, webhookURL := range route.Urls {
		err := PushToWebhookWithMentions(pushCtx, webhookURL, text, route.Mentions)
		// 部分送达：告警已触达，不计入失败退避——否则下轮重试会把已成功
		// 送达的条目再推一遍（拆多条 + 企微限频下极易触发）。
		if errors.Is(err, ErrPartialPush) {
			delivered++
			// 传原 error（不是 nil）：observeReporterPush 据此记 result="partial"，
			// 既不把降级算成完全成功，也不与"全部失败"混淆。
			observeReporterPush(err)
			logWarnf("webhook 部分送达: %s", RedactWebhookError(err, webhookURL))
			continue
		}
		// 自监控：必须与真实推送严格同步（报告器是"监控的监控"，自身故障必须可见）
		observeReporterPush(err)
		if err != nil {
			// 错误统一脱敏（URL 含 key 不能进日志）
			errs = append(errs, RedactWebhookError(err, webhookURL))
			continue
		}
		delivered++
	}
	// 全部目标失败才返回 error（保留现场待重试）；部分目标失败视为已送达。
	if delivered == 0 {
		return fmt.Errorf("全部 %d 个目标推送失败: %s", len(route.Urls), strings.Join(errs, "; "))
	}
	if len(errs) > 0 {
		logWarnf("部分目标推送失败（%d/%d 已送达）: %s", delivered, len(route.Urls), strings.Join(errs, "; "))
	}
	return nil
}

// matchRoute 按顺序返回第一条命中的路由。
func (r *Reporter) matchRoute(reportType string, level DiagnosisLevel) (WebhookRoute, bool) {
	for _, route := range r.routes {
		if route.matches(reportType, level) {
			return route, true
		}
	}
	return WebhookRoute{}, false
}

// windowSince 按指定链的快照时间算窗口，未推送过用名义间隔。
// 周期链与 fastCheck 链必须各自计时（lastPeriodicAt / lastFastAt）：
// 若共用一个基准，先到的那条链会推进时间基准，另一条的"近 N 秒"标签
// 就与其差分窗口对不上（报告数字与标签不一致）。
func (r *Reporter) windowSince(at time.Time, fallback time.Duration) time.Duration {
	if at.IsZero() {
		return fallback
	}
	return time.Since(at)
}

// isPlaceholderWebhookKey 检测配置模板里的占位 key（防止直接带模板上生产）。
// 只匹配显式占位标记 + 缺 key，避免误判真实 key（企微 key 是随机串）。
func isPlaceholderWebhookKey(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	key := strings.ToUpper(u.Query().Get("key"))
	if key == "" {
		return true // 缺 key 必无法推送
	}
	for _, marker := range []string{"REPLACE", "YOUR_", "EXAMPLE", "PLACEHOLDER", "CHANGE_ME"} {
		if strings.Contains(key, marker) {
			return true
		}
	}
	return false
}

// extractWebhookHost 从 URL 提取 host（判是否企微域名）。
// 用标准库 url.Parse 而非字符串切割：正确处理 userinfo/端口/编码/大小写。
// 非法 URL 返回 error，调用方据此拒绝启动（配置错误不该静默运行）。
func extractWebhookHost(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		// 不走 %w：调用方（buildReporterOptions）直接 %v 打印本 error，
		// 而 url.Error 的 Error() 带原始 URL（含 key=敏感凭据）→ 日志泄露。
		// 这里只留错误类型（排障够用：知道是 parse 失败即可）；
		// 推送路径的 error 则在出口统一经 RedactWebhookError 脱敏。
		return "", fmt.Errorf("parse webhook URL failed: %T", err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", fmt.Errorf("webhook URL scheme 必须是 http/https, got %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("webhook URL 缺少 host")
	}
	// Hostname() 已剥离端口和 userinfo；DNS 大小写不敏感，统一转小写便于比较
	return strings.ToLower(u.Hostname()), nil
}

// instanceHostname 返回实例标识（hostname）。
func instanceHostname() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "unknown"
	}
	return h
}
