package metrics

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// gaugeRule kind 常量（避免 goconst 多处重复告警）。
const (
	gaugeRuleAbove  = "above"
	gaugeRuleEqZero = "eqZero"
)

// counterRateMinWindowSec Counter 按"次/分"折算速率的最小窗口（秒）。
// 纯数据有效性保护：窗口过短时单次错误换算速率会虚高（1 次/5s = 12 次/分）。
// 【不是链路分流开关】链路身份由 MetricSnapshot.RateEligible 显式声明：
// 快巡链恒 false（任何窗口都不抑制），周期链 true 且窗口够长才折算。
const counterRateMinWindowSec = 30

// ============================================================================
// 诊断引擎：分析窗口增量，产出诊断结论（code/level/描述）。
//
// 与网关 diagnose 同思路：code 是稳定的异常标识（不含计数），
// 用于 fastCheck 判断"结论是否变化"——code 变了才即时推送，防刷屏。
//
// 通用化：遍历所有组件指标自动诊断（错误率/P99 超阈值），
// 不依赖指标名白名单。
// ============================================================================

// DiagnosisLevel 诊断等级。
type DiagnosisLevel int

const (
	// DiagnosisOK 一切正常
	DiagnosisOK DiagnosisLevel = iota
	// DiagnosisWarn 有异常但不严重（错误率/P99 超警告阈值）
	DiagnosisWarn
	// DiagnosisCritical 严重异常（超严重阈值）
	DiagnosisCritical
)

// String 等级文案。
func (l DiagnosisLevel) String() string {
	switch l {
	case DiagnosisOK:
		return "正常"
	case DiagnosisWarn:
		return "警告"
	case DiagnosisCritical:
		return "严重"
	}
	return "未知"
}

// Diagnosis 诊断结论。
type Diagnosis struct {
	Level DiagnosisLevel
	// Code 稳定的异常标识（不含计数），用于判断"结论是否变化"。
	// 取【最严重的一项】，保持与 fastCheck 变化检测的兼容语义。
	// 例："redis:error-rate>5%"、"http:p99>1s"。正常时为 "ok"。
	Code string
	// Desc 主要异常描述（最严重项，含具体数值）。
	Desc string
	// Details 全部异常描述（多组件同时异常时不吞，供报告展示全景）。
	// 注意：不参与 Code 计算——fastCheck 只对"最严重项变化"做即时推送，
	// 避免某次要异常恢复也触发推送（刷屏）。
	Details []string
	// Evidence 支撑信号列表（如 "502=180, 副本摘除=2"）。
	// 只做解释展示、不参与 Code/Level 判定——结论解释"怎么了"，
	// evidence 给出"凭什么这么判"的原始信号（业务 hook 常用）。
	Evidence []string
}

// DiagnosisHook 业务定制诊断钩子。
// 输入框架快照（含业务注册进统一中心的全部指标），返回定制诊断；
// 返回 nil 表示不接管，继续走框架通用诊断（错误率/慢请求阈值）。
//
// 平台给能力、业务给规则：框架不掺业务语义（如网关的 502 下游异常、
// 三段耗时归因），业务用 hook 注入自己的判定，报告链/推送/防抖/巡检
// 全部复用框架。
type DiagnosisHook func(s *MetricSnapshot, th DiagnosisThresholds) *Diagnosis

// DiagnosisThresholds 诊断阈值（大厂标准：默认基线 + 可按业务覆盖）。
// 不同业务容忍度差异大——支付接口 P99 1s 即严重、静态资源 5s 仍正常，
// 硬编码无法适配，故开放配置。
type DiagnosisThresholds struct {
	// ErrRateWarn 错误率警告阈值（0~1，默认 0.05 = 5%）。
	ErrRateWarn float64
	// ErrRateCritical 错误率严重阈值（默认 0.20 = 20%）。
	ErrRateCritical float64
	// P99Warn P99 耗时警告阈值（秒，默认 1.0）。
	P99Warn float64
	// P99Critical P99 耗时严重阈值（秒，默认 5.0）。
	P99Critical float64
	// MinSamples 最小样本数：样本太少错误率不可信，不诊断（防偶发单次失败刷告警）。
	MinSamples uint64
	// GaugeAbove Gauge 阈值告警规则：key=指标名（base），value=above 阈值。
	// 配置的阈值【覆盖】componentSpecs 内置默认值；未配置的指标用内置值。
	//
	// 【配置规则（应用 yml 应据此推导阈值，勿拍脑袋写魔法数字）】
	//   ① 池类（有容量配置，如 DB/Redis 连接池）：阈值 = 容量 × 80%
	//      —— 80% 为泄漏早期信号，留 20% 余量给突发；容量变更时阈值同步调整。
	//   ② 排队/积压类（队列长度）：固定小值——排队本身即饱和信号，与池容量无关。
	//   ③ 进程类（goroutine/内存）：阈值 = 常态基线 × 3~5 倍
	//      —— 基线取稳定运行 P50，倍数留突发余量又能发现泄漏。
	//   【单位约定】本结构用字节（与 Prometheus 原始单位一致）。
	//   bytes 类指标（如 go_memstats_alloc_bytes）若配置用 MB，
	//   由应用层读 yml 时 ×1024×1024 转换后再传入（转换属配置层职责，非框架层）。
	//   key 必须与 componentSpecs 指标名一致，否则阈值静默失效
	//   （IsKnownGaugeKey 供启动校验）。
	// map 使 DiagnosisThresholds 不可比较（不能用 != 判断零值），
	// 配置层需用显式字段判断，见 internal/config.buildThresholds。
	GaugeAbove map[string]float64
	// CounterRateWarn Counter 类静默故障的速率阈值（次/分钟），单一正数语义。
	// 仅当快照 RateEligible=true（周期报告链）且 WindowSec >= 30 时按速率抑制
	// 低速率故障；快巡链恒不抑制（出现即告警，不漏报）。
	// 0 = 用框架基线；负数 / NaN / Inf 是配置错误，回落基线并留启动 WARN。
	CounterRateWarn float64
}

// DefaultDiagnosisThresholds 返回大厂常用基线阈值。
func DefaultDiagnosisThresholds() DiagnosisThresholds {
	return DiagnosisThresholds{
		ErrRateWarn:     0.05,
		ErrRateCritical: 0.20,
		P99Warn:         1.0,
		P99Critical:     5.0,
		MinSamples:      10,
		CounterRateWarn: 3, // 框架基线：周期链低于 3 次/分不告警（快巡链不受影响）
	}
}

// normalize 补零值（调用方只覆盖部分字段时，零值回落到默认）。
func (t DiagnosisThresholds) normalize() DiagnosisThresholds {
	d := DefaultDiagnosisThresholds()
	if t.ErrRateWarn > 0 {
		d.ErrRateWarn = t.ErrRateWarn
	}
	if t.ErrRateCritical > 0 {
		d.ErrRateCritical = t.ErrRateCritical
	}
	if t.P99Warn > 0 {
		d.P99Warn = t.P99Warn
	}
	if t.P99Critical > 0 {
		d.P99Critical = t.P99Critical
	}
	if t.MinSamples > 0 {
		d.MinSamples = t.MinSamples
	}
	// CounterRateWarn：0=用框架基线；正数才覆盖；负数 / NaN / Inf 一律回落基线
	// （NaN 不满足 >0，自然回落）。【非有限数必须回落】+Inf 会让
	// "ratePerMin < 阈值" 恒 true，Counter 静默故障【永不告警】。
	// 配置层另有启动 WARN，但运行期不能依赖运维看到日志——先兜住行为。
	if t.CounterRateWarn > 0 && !math.IsInf(t.CounterRateWarn, 0) {
		d.CounterRateWarn = t.CounterRateWarn
	}
	// GaugeAbove 是 map：normalize 从默认值 d 构造，必须显式复制，
	// 否则配置的 Gauge 阈值在 normalize 时被静默丢弃（配置了等于没配）。
	if t.GaugeAbove != nil {
		d.GaugeAbove = t.GaugeAbove
	}
	return d
}

// ToSLO 把配置 DTO（errRate/P99 口径）转成 SLO（可用性/延迟口径）。
//
// 用途：业务方拿到框架配置后，可直接用本转换结果调用 EvaluateSLO，
// 无需自己重复 1-errRate 的映射；配置层未来也可直接用它产出 SLO 对象。
// 映射关系：ErrRateWarn 5% → Availability 0.95；P99Warn 1s → LatencyP99 1s。
//
// 注意：SLO 是单目标模型，而诊断告警仍需 warn/critical 双档，故诊断引擎
// 内部用 SLI 作统一数据层 + 配置 DTO 的双档阈值；BurnRate 评估由业务方
// 按需调用 EvaluateSLO（单窗口下 BurnRate 与错误率线性相关，无独立告警价值）。
func (t DiagnosisThresholds) ToSLO() SLO {
	n := t.normalize()
	avail := 1 - n.ErrRateWarn
	// BurnRateCritical = Critical 档错误率 / 允许错误率（= ErrRateCritical / ErrRateWarn）。
	// 语义：错误率达到 Critical 档（20%）时的燃烧速率——默认 0.20/0.05 = 4.0（4 倍速耗预算）。
	// 防御除零：ErrRateWarn=1（100% 容忍）时允许错误率为 0，回落默认 14.4。
	burn := float64(0)
	if n.ErrRateWarn < 1 {
		burn = n.ErrRateCritical / (1 - avail)
	}
	return SLO{
		Availability:     avail,
		LatencyP99:       n.P99Warn,
		MinSamples:       n.MinSamples,
		BurnRateCritical: burn,
	}
}

// Diagnose 分析窗口增量，产出诊断结论（用默认阈值）。
func Diagnose(s *MetricSnapshot) Diagnosis {
	return DiagnoseWithThresholds(s, DefaultDiagnosisThresholds())
}

// DiagnoseWithThresholds 分析窗口增量，产出诊断结论。
// 遍历所有组件，取最严重的一个作为总体结论。
func DiagnoseWithThresholds(s *MetricSnapshot, th DiagnosisThresholds) Diagnosis {
	th = th.normalize()
	if s == nil {
		return Diagnosis{Level: DiagnosisOK, Code: "ok", Desc: "无数据"}
	}

	var worst = Diagnosis{Level: DiagnosisOK, Code: "ok", Desc: "正常"}
	var details []string

	// 遍历所有耗时指标，诊断错误率与 P99（拆出控制认知复杂度）
	worst, details = diagnoseDurationSLIs(s, th, worst, details)

	// Counter 类错误诊断：etcd_token_refresh / nacos_config_callback 等
	// 静默故障指标是 Counter（非 Histogram），上面的 Durations 循环看不到。
	// 这些是 Phase 1 特意加的"失败静默"指标——只展示不告警违背初衷。
	// 口径：窗口内出现 result=error 样本即 warn（此类操作低频，偶发错误就值得关注）。
	counterNames := make([]string, 0, len(s.Counters))
	for name := range s.Counters {
		counterNames = append(counterNames, name)
	}
	sort.Strings(counterNames)
	// 【跳过已有 Histogram SLI 覆盖的 Counter】http_request_count_total /
	// grpc_server_handled_total 的 result=error 与对应 Duration Histogram
	// 是同一批请求——错误率已由 SLI 诊断覆盖并判级（更精确，有阈值）。
	// Counter 再报一次"累计异常N次"属重复告警，会让值班人误以为两类问题
	// （实测 HTTP 错误率100%同时弹出2项异常）。Counter 诊断专注静默故障指标。
	//
	// 注意 key 必须写 Counter 的 metricBase：
	//   HTTP: http_request_count_total  → http_request_count
	//   gRPC: grpc_server_handled_total → grpc_server_handled
	// 不能写 Duration Histogram 的 grpc_server_handling_seconds
	// （base=grpc_server_handling）——那样白名单命中不到 Counter，
	// gRPC 错误会同时弹"错误率"和"累计异常N次"两条重复告警。
	sliCoveredCounters := map[string]bool{
		"http_request_count":  true,
		"grpc_server_handled": true,
	}
	for _, name := range counterNames {
		if sliCoveredCounters[metricBase(name)] {
			continue // 错误率已由 Duration SLI 诊断覆盖，避免重复告警
		}
		cm := s.Counters[name]
		var total, errs float64
		for key, v := range cm {
			total += v
			// 精确匹配 result=error（避免 result=error_timeout 等误判）
			if isErrorLabels(key) {
				errs += v
			}
		}
		if errs == 0 {
			continue
		}
		base := metricBase(name)
		// 速率抑制三重门，缺一不可：
		//   ① RateEligible：只有周期报告链被显式授权降噪；秒级快巡链恒不抑制
		//      （窗口累积到 30s+ 也不改变身份，避免低速持续故障被静默）。
		//   ② 阈值有效（>0）：脏值 / 回落由 normalize 兜住。
		//   ③ WindowSec >= 30：纯数据有效性保护，短窗折算速率会虚高。
		// 秒级链路的降噪统一交给 alertConvergeSec 指纹收敛 + 30s 防抖；
		// 未授权时描述不打印"速率"字样，避免伪装成已降噪。
		var rateNote string
		if s.RateEligible && th.CounterRateWarn > 0 && s.WindowSec >= counterRateMinWindowSec {
			ratePerMin := errs * 60 / s.WindowSec
			if ratePerMin < th.CounterRateWarn {
				continue
			}
			rateNote = fmt.Sprintf("（%.1f 次/分，阈值 %.0f 次/分）", ratePerMin, th.CounterRateWarn)
		}
		var desc string
		if total <= errs {
			// 只有 error 样本（如 panic_recovered_total / request_timeout_total，
			// 埋点只记 error 不记 ok）→ 没有失败率分母，显示 100% 会误导。
			// 改显示累计异常次数，语义准确。
			desc = fmt.Sprintf("%s 累计异常 %.0f 次", componentLabel(base), errs)
		} else {
			failRate := errs / total * 100
			desc = fmt.Sprintf("%s 失败 %.0f/%.0f 次（%.1f%%）", componentLabel(base), errs, total, failRate)
		}
		desc += rateNote
		d := Diagnosis{
			Level: DiagnosisWarn,
			Code:  fmt.Sprintf("%s:counter-error", base),
			Desc:  desc,
		}
		worst = worse(worst, d)
		details = append(details, d.Desc)
	}

	worst, details = diagnoseGauges(s, th, worst, details)

	worst.Details = details
	return worst
}

// diagnoseDurationSLIs 耗时指标的错误率/P99 诊断（从主诊断函数拆出，控制认知复杂度）。
// 口径与 ComputeSLI 一致：复用 sliFromAgg，再按 SLO 阈值判级；文案保持旧口径
// （运维熟悉 + fastCheck 变化检测稳定）。
func diagnoseDurationSLIs(s *MetricSnapshot, th DiagnosisThresholds, worst Diagnosis, details []string) (Diagnosis, []string) {
	type cand struct {
		name string
		agg  *DurationAgg
	}
	// 预分配：map 长度已知，消除 append 扩容（诊断在 fastCheck 里周期性执行）
	cands := make([]cand, 0, len(s.Durations))
	for name, agg := range s.Durations {
		cands = append(cands, cand{name, agg})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].name < cands[j].name })

	for _, c := range cands {
		if c.agg == nil {
			continue
		}
		base := metricBase(c.name)

		// 唯一语义：复用 sliFromAgg（与 ComputeSLI 同口径），再按 SLO 评估。
		// 直接构造单指标 SLI 而非调用 ComputeSLI——避免每指标分配 4 个 map。
		sli := sliFromAgg(c.agg)

		// Code/Desc 文案保持旧口径（运维熟悉 + fastCheck 变化检测稳定）
		if sli.TotalEvents >= th.MinSamples {
			errRate := float64(sli.BadEvents) / float64(sli.TotalEvents)
			if errRate >= th.ErrRateCritical {
				d := Diagnosis{Level: DiagnosisCritical,
					Code: fmt.Sprintf("%s:err-rate>%.0f%%", base, th.ErrRateCritical*100),
					Desc: fmt.Sprintf("%s 错误率 %.1f%%（阈值 %.0f%%）", componentLabel(base), errRate*100, th.ErrRateCritical*100)}
				worst = worse(worst, d)
				details = append(details, d.Desc)
			} else if errRate >= th.ErrRateWarn {
				d := Diagnosis{Level: DiagnosisWarn,
					Code: fmt.Sprintf("%s:err-rate>%.0f%%", base, th.ErrRateWarn*100),
					Desc: fmt.Sprintf("%s 错误率 %.1f%%（阈值 %.0f%%）", componentLabel(base), errRate*100, th.ErrRateWarn*100)}
				worst = worse(worst, d)
				details = append(details, d.Desc)
			}

			if sli.LatencyP99 > 0 {
				if sli.LatencyP99 >= th.P99Critical {
					d := Diagnosis{Level: DiagnosisCritical,
						Code: fmt.Sprintf("%s:p99>%.0fs", base, th.P99Critical),
						Desc: fmt.Sprintf("%s P99 %s（阈值 %s）", componentLabel(base), FormatDuration(sli.LatencyP99), FormatDuration(th.P99Critical))}
					worst = worse(worst, d)
					details = append(details, d.Desc)
				} else if sli.LatencyP99 >= th.P99Warn {
					d := Diagnosis{Level: DiagnosisWarn,
						Code: fmt.Sprintf("%s:p99>%.0fs", base, th.P99Warn),
						Desc: fmt.Sprintf("%s P99 %s（阈值 %s）", componentLabel(base), FormatDuration(sli.LatencyP99), FormatDuration(th.P99Warn))}
					worst = worse(worst, d)
					details = append(details, d.Desc)
				}
			}
		}
	}
	return worst, details
}

// diagnoseGauges Gauge 类阈值诊断（从主诊断函数拆出，控制复杂度）。
// 按 componentSpecs 声明的 gaugeRule 或 yml 配置（th.GaugeAbove）判定。
func diagnoseGauges(s *MetricSnapshot, th DiagnosisThresholds, worst Diagnosis, details []string) (Diagnosis, []string) {
	gaugeNames := make([]string, 0, len(s.Gauges))
	for name := range s.Gauges {
		gaugeNames = append(gaugeNames, name)
	}
	sort.Strings(gaugeNames)
	for _, name := range gaugeNames {
		base := metricBase(name)
		spec, specOK := componentSpecs[base]
		// 规则优先级：yml 配置（th.GaugeAbove）覆盖 componentSpecs 内置默认值；
		// 配置了但内置无规则也生效（配置即声明）；两者都没有则不诊断。
		var rule *gaugeRule
		if th.GaugeAbove != nil {
			if thVal, ok := th.GaugeAbove[base]; ok {
				rule = &gaugeRule{kind: gaugeRuleAbove, threshold: thVal, warnLevel: DiagnosisWarn}
			}
		}
		if rule == nil && specOK {
			rule = spec.gaugeRule
		}
		if rule == nil {
			continue
		}
		for key, value := range s.Gauges[name] {
			hit := false
			switch rule.kind {
			case gaugeRuleEqZero:
				hit = value == 0
			case gaugeRuleAbove:
				hit = value > rule.threshold
			default:
				// 未知 kind：启动时（StartReporter）已校验并打 ERROR，
				// 这里静默跳过——fastCheck 每 5s 跑一次，重复 WARN 会日志风暴
				continue
			}
			if !hit {
				continue
			}
			label := base
			unit := ""
			if specOK {
				label = spec.label
				unit = spec.unit
			}
			d := Diagnosis{
				Level: rule.warnLevel,
				// Code 不含当前值——只表示"哪类异常"，保证 fastCheck 变化检测稳定
				Code: fmt.Sprintf("%s:gauge-%s", base, rule.kind),
				// Desc 用中文描述 + 阈值：运维看到告警要知道"超了什么、阈值多少"。
				// bytes 类按字节单位展示，与报告指标行同口径。
				Desc: fmt.Sprintf("%s %s（当前 %s，阈值 %s%s）", label,
					gaugeRuleDesc(rule), formatGaugeValue(value, unit), formatGaugeThreshold(rule, unit),
					formatGaugeKeySuffix(key)),
			}
			worst = worse(worst, d)
			details = append(details, d.Desc)
		}
	}
	return worst, details
}

// formatGaugeValue Gauge 当前值格式化：整数不带小数（1683 而非 1683.0）。
// unit="bytes" 时按字节单位换算，与渲染层指标行（gaugeThresholdText /
// renderGaugeLine）同口径——否则同一份报告里指标行显示"1.0GB"而告警正文
// 显示"1073741824"，值班人无法对照（渲染层注释明写此坑）。
func formatGaugeValue(v float64, unit string) string {
	if unit == unitBytes {
		return FormatBytes(v)
	}
	if v == float64(int64(v)) {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.2f", v)
}

// formatGaugeKeySuffix 多 label 时追加维度后缀；单值/空 key 返回空（避免"，）"多余逗号）。
func formatGaugeKeySuffix(key string) string {
	if key == "" {
		return ""
	}
	return "，" + key
}

// gaugeRuleDesc 把规则类型转成中文告警描述。
func gaugeRuleDesc(rule *gaugeRule) string {
	switch rule.kind {
	case gaugeRuleEqZero:
		return "值异常（归零）"
	case gaugeRuleAbove:
		return "超过阈值"
	}
	return rule.kind
}

// formatGaugeThreshold 输出阈值文案（eqZero 无阈值）。
func formatGaugeThreshold(rule *gaugeRule, unit string) string {
	if rule.kind == gaugeRuleAbove {
		// 与当前值口径一致（formatGaugeValue 整数不带小数），运维看着统一。
		return formatGaugeValue(rule.threshold, unit)
	}
	return "0"
}

// worse 返回更严重的诊断（level 更高优先；同级保留先出现的稳定 code）。
func worse(a, b Diagnosis) Diagnosis {
	if b.Level > a.Level {
		return b
	}
	return a
}

// componentLabel 取组件中文名（未知返回 base）。
func componentLabel(base string) string {
	if spec, ok := componentSpecs[base]; ok {
		return spec.label
	}
	return base
}

// RenderDiagnosis 把诊断结论渲染成报告头部（正常不输出，异常输出告警行）。
func RenderDiagnosis(d Diagnosis) string {
	// OK 但带 Evidence：业务 hook 的正常摘要（如"全部信号正常：502=0"）也要展示；
	// 框架默认诊断 OK 时 Evidence 为空，行为不变。
	if d.Level == DiagnosisOK && len(d.Evidence) == 0 {
		return ""
	}
	icon := "⚠️"
	switch d.Level {
	case DiagnosisCritical:
		icon = "🔴"
	case DiagnosisOK:
		icon = "✅"
	}
	items := d.Details
	if len(items) == 0 && d.Level != DiagnosisOK {
		items = []string{d.Desc}
	}
	var b strings.Builder
	if len(items) > 0 {
		fmt.Fprintf(&b, "%s %s（%d 项）：\n", icon, d.Level.String(), len(items))
		for _, item := range items {
			b.WriteString("  · " + item + "\n")
		}
	}
	// Evidence 支撑信号：只展示、不参与判定
	if len(d.Evidence) > 0 {
		fmt.Fprintf(&b, "%s 信号：%s\n", icon, strings.Join(d.Evidence, "，"))
	}
	return b.String()
}

// renderStatusLine 系统状态总结行（大厂标准：一眼看懂系统状况）。
// 健康态：✅ + 关键指标（QPS/可用性/P99）；异常态：🔴 + 等级 + 主异常 + 原因分析。
// 原因分析取 Diagnosis.Evidence（支撑信号，如 "502=180,副本摘除=2"）说明异常根因。
func renderStatusLine(s *MetricSnapshot, sec float64, d Diagnosis, th DiagnosisThresholds) string {
	// KPI 口径 = 系统【入口流量】（HTTP服务端 + gRPC服务端），
	// 不含 Redis/定时任务/出站调用——否则"系统 QPS 0.5/P99 246ms"实际是
	// Redis+定时任务混算，值班人误以为是网关入口性能（曾实测误导）。
	kpi := renderEntryKPI(s, sec)

	// 样本不足时 KPI 不可信：如 9 个样本全错 → 可用性 0.00%，
	// 但 MinSamples=10 不诊断（正确），状态行却显示"✅ 正常 · 可用性0.00%"
	// 会让值班人误判系统全挂（实测 S1 边界场景）。必须显式标注样本不足。
	// 【用配置阈值而非默认值】诊断门槛是 th.MinSamples（业务可覆盖），
	// 拿 DefaultDiagnosisThresholds() 比较会在 minSamples≠10 时标注错位
	// （如配置 100、实际 50 样本：诊断不判，状态行却漏标"样本不足"）。
	minSamples := th.normalize().MinSamples
	if entrySamples := countEntrySamples(s); entrySamples > 0 && entrySamples < minSamples {
		kpi += fmt.Sprintf("（样本%d<%d，KPI仅供参考）", entrySamples, minSamples)
	}

	// 【关键】状态行必须自洽：异常态时入口 KPI 可能全绿（如 Redis P99 超阈值
	// 但入口正常），若只显示"⚠️ 警告 · 入口 QPS 4.0 · 可用性100%"会让值班人
	// 困惑"为什么告警"。异常态追加异常数 + 首要原因，与下方"异常原因"呼应。
	if d.Level != DiagnosisOK {
		issueCount := len(d.Details)
		if issueCount == 0 && d.Desc != "" {
			issueCount = 1
		}
		// 多项异常时在状态行显示首要原因（下方还有完整列表，不重复）；
		// 单项异常时下方"异常原因"已完整展示，状态行只标数量避免重复。
		var headline string
		if issueCount > 1 {
			headline = d.Desc
			if headline == "" && len(d.Details) > 0 {
				headline = d.Details[0]
			}
			// 首要原因完整展示，不做截断——长 label（如 city=xxx）含关键定位
			// 信息，截断会丢失排障线索。企微 2048 字节上限由 PushToWebhook
			// 统一兜底（truncateUTF8 到 1800 字节），此处无需重复截断。
		}
		if headline != "" {
			return fmt.Sprintf("%s %s · %d项异常 · %s · %s",
				levelIcon(d.Level), d.Level.String(), issueCount, kpi, headline)
		}
		return fmt.Sprintf("%s %s · %d项异常 · %s",
			levelIcon(d.Level), d.Level.String(), issueCount, kpi)
	}
	return fmt.Sprintf("✅ 正常 · %s", kpi)
}

// levelIcon 等级图标（统一状态行与诊断渲染，避免多处硬编码）。
func levelIcon(level DiagnosisLevel) string {
	switch level {
	case DiagnosisWarn:
		return "⚠️"
	case DiagnosisCritical:
		return "🔴"
	default:
		return "✅"
	}
}

// countEntrySamples 统计入口样本总数（HTTP服务端 + gRPC服务端）。
// 复用 entrySnapshot 的入口白名单，不自带第二份实现——注释曾声称"与
// renderEntryKPI 口径一致"，但两份白名单各自演化就会漂移（新增入口指标时
// 漏改一处，状态行"样本不足"标注的分母与 KPI 不同源）。
func countEntrySamples(s *MetricSnapshot) uint64 {
	var total uint64
	for _, agg := range entrySnapshot(s).Durations {
		if agg != nil {
			total += agg.Count
		}
	}
	return total
}

// renderEntryKPI 系统入口 KPI（HTTP服务端 + gRPC服务端耗时指标）。
// 只聚合入口指标，排除 Redis/定时任务/出站——口径对齐"系统对外服务能力"。
func renderEntryKPI(s *MetricSnapshot, sec float64) string {
	entry := entrySnapshot(s) // 入口口径与 ComputeEntrySLI 共用，避免两处漂移
	var totalCount uint64
	for _, agg := range entry.Durations {
		if agg == nil {
			continue
		}
		totalCount += agg.Count
	}
	if totalCount == 0 {
		// 不臆造 QPS 0.0；明确告知"无外部流量"而非"无数据"，
		// 值班人能区分"系统空载"与"监控断了"。
		return "无外部流量"
	}
	red := ComputeRED(entry, "", sec)
	sli := ComputeSLI(entry, "", sec)
	kpi := fmt.Sprintf("入口 QPS %.1f · 可用性 %.2f%%", red.Rate, sli.Availability*100)
	if red.Duration.P99 > 0 {
		kpi += fmt.Sprintf(" · P99 %s", FormatMs(red.Duration.P99))
	}
	return kpi
}

// renderCauseAnalysis 异常原因分析：列出所有异常项（指标+阈值）与支撑信号。
// 与状态行分工：状态行=等级+KPI(一眼看懂)，本行=具体根因(为什么异常)。
func renderCauseAnalysis(d Diagnosis) string {
	items := d.Details
	if len(items) == 0 && d.Level != DiagnosisOK {
		items = []string{d.Desc}
	}
	var b strings.Builder
	if len(items) > 0 {
		fmt.Fprintf(&b, "  异常原因（%d）:\n", len(items))
		for _, item := range items {
			b.WriteString("    · " + item + "\n")
		}
	}
	if len(d.Evidence) > 0 {
		fmt.Fprintf(&b, "  信号: %s\n", strings.Join(d.Evidence, "，"))
	}
	return b.String()
}

// mergeDiagnosisIntoReport 把状态总结 + 诊断详情插入报告标题后。
func mergeDiagnosisIntoReport(report string, d Diagnosis, s *MetricSnapshot, sec float64, th DiagnosisThresholds) string {
	// 1) 状态总结行（健康度 + 关键指标 + 异常原因）——值班人一眼看懂
	summary := renderStatusLine(s, sec, d, th)
	idx := strings.Index(report, "\n")
	if idx < 0 {
		return summary + "\n" + report
	}
	report = report[:idx+1] + "  " + summary + "\n" + report[idx+1:]

	// 2) 异常原因分析：状态行只有等级+KPI，这里列出具体异常项（含阈值），
	//    即"哪个指标异常 → 超了什么阈值"——让运维一眼看到根因。
	if d.Level == DiagnosisOK && len(d.Evidence) == 0 {
		return report
	}
	line := renderCauseAnalysis(d)
	if line == "" {
		return report
	}
	// 插入到健康摘要之后（重新定位换行，因 report 已被步骤1改写）
	idx = strings.Index(report, "\n")
	if idx < 0 {
		return line + report
	}
	// 定位到第二个换行（标题 + 摘要之后），把详情插在摘要下方
	second := strings.Index(report[idx+1:], "\n")
	if second < 0 {
		return report + line
	}
	pos := idx + 1 + second + 1
	return report[:pos] + line + report[pos:]
}
