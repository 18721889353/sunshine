package metrics

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// ============================================================================
// 报告渲染：把窗口增量 MetricSnapshot 渲染成企业微信文本。
//
// 通用设计：按指标名自动识别组件（componentOf），分组展示。
// 任何注册到统一中心的组件指标无需改渲染代码即可出现。
// ============================================================================

// gaugeRule Gauge 指标的异常判定规则（声明式，避免诊断引擎硬编码指标名）。
// 不同 gauge 语义不同：连接数"掉到 0"是故障、等待数"超过阈值"是故障，
// 统一阈值无法表达，故由 componentSpec 声明。
type gaugeRule struct {
	kind      string         // "eqZero"（值为 0 异常）/ "above"（超过阈值异常）
	threshold float64        // above 规则的阈值；eqZero 忽略
	warnLevel DiagnosisLevel // 命中的级别（Warn / Critical）
}

// componentSpec 组件展示规格：指标名 -> 中文名 + 分组。
type componentSpec struct {
	label     string     // 中文名（如 "Redis"）
	group     string     // 分组（如 "数据层"）
	kind      string     // "duration"(耗时) / "counter"(计数) / "cache"(带命中率) / "gauge"
	unit      string     // 计量单位（""=次）；如 uptime 的"分钟"
	gaugeRule *gaugeRule // Gauge 异常规则（仅 kind=gauge 有效，nil=不诊断）
}

// componentSpecs 指标名 -> 展示规格。key 为指标 base 名（去 _duration_seconds/_total 后缀）。
var componentSpecs = map[string]componentSpec{
	// HTTP
	"http_request": {label: "HTTP接入", group: groupHTTP, kind: kindDuration},
	"http_client":  {label: "HTTP出站", group: groupHTTP, kind: kindDuration},
	// gRPC（provider 用 grpc_code，采集层已归一化为 result=ok/error）
	"grpc_server_handling":           {label: "gRPC服务端耗时", group: groupHTTP, kind: kindDuration},
	"grpc_client_handling":           {label: "gRPC客户端耗时", group: groupHTTP, kind: kindDuration},
	"grpc_server_handled":            {label: "gRPC服务端调用", group: groupHTTP, kind: kindCounter},
	"grpc_client_handled":            {label: "gRPC客户端调用", group: groupHTTP, kind: kindCounter},
	"grpc_server_active_connections": {label: "gRPC服务端活跃连接", group: groupHTTP, kind: kindGauge},
	"grpc_client_active_connections": {label: "gRPC客户端活跃连接", group: groupHTTP, kind: kindGauge},
	// 数据层
	"redis_operation": {label: "Redis", group: groupData, kind: kindDuration},
	"cache_operation": {label: "Cache", group: groupData, kind: kindCache},
	"db_query":        {label: "DB查询", group: groupData, kind: kindDuration},
	"es_operation":    {label: "ES", group: groupData, kind: kindDuration},
	"es_connected":    {label: "ES连接", group: groupData, kind: kindGauge, gaugeRule: &gaugeRule{kind: gaugeRuleEqZero, warnLevel: DiagnosisCritical}},
	"query_build":     {label: "查询条件构建", group: groupData, kind: kindDuration},
	// 消息/任务
	"rabbitmq_publish":         {label: "RabbitMQ发布", group: groupMsgTask, kind: kindDuration},
	"rabbitmq_consume":         {label: "RabbitMQ消费", group: groupMsgTask, kind: kindDuration},
	"rabbitmq_connected":       {label: "RabbitMQ连接", group: groupMsgTask, kind: kindGauge, unit: "conn", gaugeRule: &gaugeRule{kind: gaugeRuleEqZero, warnLevel: DiagnosisCritical}},
	"rabbitmq_reconnect_count": {label: "RabbitMQ重连次数", group: groupMsgTask, kind: kindCounter},
	"rabbitmq_queue_messages":  {label: "RabbitMQ队列积压", group: groupMsgTask, kind: kindGauge, unit: "queues"},
	"cron_task":                {label: "定时任务", group: groupMsgTask, kind: kindDuration},
	// 基础设施
	"lock_acquire":          {label: "分布式锁", group: groupInfra, kind: kindDuration},
	"nacos_config_fetch":    {label: "Nacos配置拉取", group: groupInfra, kind: kindDuration},
	"etcd_connected":        {label: "etcd连接", group: groupInfra, kind: kindGauge, gaugeRule: &gaugeRule{kind: gaugeRuleEqZero, warnLevel: DiagnosisCritical}},
	"etcd_token_refresh":    {label: "etcd token刷新", group: groupInfra, kind: kindCounter},
	"nacos_config_callback": {label: "Nacos配置回调", group: groupInfra, kind: kindCounter},
	// 外呼通道（sms/email——业务关键链路，失败业务无感）
	"sms_send":   {label: "短信外呼", group: groupInfra, kind: kindDuration},
	"email_send": {label: "邮件外呼", group: groupInfra, kind: kindDuration},
	// 保护机制（限流/熔断——容量与下游故障的第一信号）
	"sentinel_block": {label: "限流熔断拦截", group: groupInfra, kind: kindCounter},
	// 韧性指标（P0/P1 补齐的系统故障信号）
	"gogroutine_pool_running":          {label: "协程池运行中", group: groupRuntime, kind: kindGauge},
	"gogroutine_pool_capacity":         {label: "协程池容量", group: groupRuntime, kind: kindGauge},
	"gogroutine_pool_waiting":          {label: "协程池排队", group: groupRuntime, kind: kindGauge},
	"panic_recovered":                  {label: "panic恢复", group: groupInfra, kind: kindCounter},
	"request_timeout":                  {label: "请求超时", group: groupInfra, kind: kindCounter},
	"request_retry":                    {label: "请求重试", group: groupInfra, kind: kindCounter},
	"kafka_publish":                    {label: "Kafka发布", group: groupMsgTask, kind: kindDuration},
	"kafka_consume":                    {label: "Kafka消费", group: groupMsgTask, kind: kindDuration},
	"db_pool_open_connections":         {label: "DB连接池总数", group: groupData, kind: kindGauge},
	"db_pool_in_use_connections":       {label: "DB连接池在用", group: groupData, kind: kindGauge, gaugeRule: &gaugeRule{kind: gaugeRuleAbove, threshold: 100, warnLevel: DiagnosisWarn}},
	"db_pool_wait_count":               {label: "DB连接等待次数", group: groupData, kind: kindCounter},
	"db_pool_wait_duration_seconds":    {label: "DB连接等待时长", group: groupData, kind: kindCounter, unit: "s"},
	"redis_pool_total_conns":           {label: "Redis连接池总数", group: groupData, kind: kindGauge},
	"redis_pool_idle_conns":            {label: "Redis连接池空闲", group: groupData, kind: kindGauge},
	"redis_pool_wait_count":            {label: "Redis连接等待次数", group: groupData, kind: kindCounter},
	"redis_pool_wait_duration_seconds": {label: "Redis连接等待时长", group: groupData, kind: kindCounter, unit: "s"},
	"redis_pool_timeouts":              {label: "Redis连接等待超时", group: groupData, kind: kindCounter},
	"gows_local_connections":           {label: "WebSocket连接", group: groupHTTP, kind: kindGauge},
	"gows_remote_uids":                 {label: "远端UID", group: groupHTTP, kind: kindGauge},
	// 运行时（gauge，不差分）
	"go_goroutines":                        {label: "goroutine", group: groupRuntime, kind: kindGauge},
	"go_memstats_alloc_bytes":              {label: "堆内存", group: groupRuntime, kind: kindGauge, unit: unitBytes},
	"logger_router_active_loggers":         {label: "活跃logger", group: groupRuntime, kind: kindGauge},
	"uptime":                               {label: "运行时长", group: groupRuntime, kind: kindCounter, unit: "分钟"},
	"metrics_reporter_last_push_timestamp": {label: "上次推送时间", group: groupRuntime, kind: kindGauge, unit: "datetime"},
	"logger_dropped_entries":               {label: "日志丢弃", group: groupInfra, kind: kindCounter},
}

// 分组名常量（goconst：避免重复字符串字面量）。
const (
	groupHTTP    = "HTTP/gRPC"
	groupData    = "数据层"
	groupMsgTask = "消息/任务"
	groupInfra   = "基础设施"
	groupRuntime = "运行时"
	kindDuration = "duration"
	kindCounter  = "counter"
	kindCache    = "cache"
	kindGauge    = "gauge"
	// unitBytes 字节计量单位（诊断与渲染同口径，勿散落字符串字面量）。
	unitBytes = "bytes"
)

// groupOrder 报告分组顺序。
var groupOrder = []string{groupHTTP, groupData, groupMsgTask, groupInfra, groupRuntime}

// componentPrefixes 配置段(yml顶层) → 该组件的指标前缀。
// 周期报告按当前应用 yml 启用的配置段展示对应指标（即使零值也展示，
// 让运维看到全貌——零值折叠会把"配置了但当前无流量"的组件藏掉）。
// 前缀为空串 = 恒展示（运行时/通用指标，任何应用都有）。
var componentPrefixes = map[string][]string{
	"http":       {"http_"},
	"grpc":       {"grpc_"},
	"redis":      {"redis_"},
	"database":   {"db_"},
	"rabbitmq":   {"rabbitmq_"},
	"kqRabbitmq": {"kafka_"},
	"etcdInfo":   {"etcd_"},
	"nacosInfo":  {"nacos_"},
	"goroutine":  {"gogroutine_"},
	"cron":       {"cron_"},
	"sentinel":   {"sentinel_"},
	"email":      {"email_"},
	"sms":        {"sms_"},
	"logger":     {"logger_"},
	// 恒展示（不依赖配置段）
	"": {"go_goroutines", "go_memstats_alloc_bytes", "uptime",
		"metrics_reporter_last_push_timestamp", "panic_recovered",
		"request_timeout", "request_retry", "lock_acquire",
		"query_build", "cache_operation", "gows_"},
}

// lastPushSpecKey 上次推送时间指标（放报告开头展示，分组渲染时排除避免重复）。
const lastPushSpecKey = "metrics_reporter_last_push_timestamp"

// renderLastPushLine 渲染"上次推送时间"行（报告开头）。
func renderLastPushLine(s *MetricSnapshot) string {
	for name, gm := range s.Gauges {
		if metricBase(name) != lastPushSpecKey {
			continue
		}
		for _, v := range gm {
			return fmt.Sprintf("上次推送时间: %s", FormatUnixMillis(v))
		}
	}
	return ""
}

// metricBase 从指标名提取 base（去单位后缀）。
// 顺序：先裁 _duration_seconds（标准耗时后缀），再裁 _seconds（gRPC 的
// _handling_seconds 等非标准耗时后缀），最后裁 _total。
// 不裁剪 _seconds 会导致 grpc_server_handling_seconds 的 base 不变、
// 无法命中 componentSpecs（走兜底丢中文标签/分组）。
func metricBase(name string) string {
	name = strings.TrimSuffix(name, "_duration_seconds")
	name = strings.TrimSuffix(name, "_seconds")
	name = strings.TrimSuffix(name, "_total")
	return name
}

// RenderReport 把窗口增量渲染成企业微信文本。
// window 为窗口时长（算 QPS）；instance 为实例标识。
func RenderReport(s *MetricSnapshot, window time.Duration, instance string, th DiagnosisThresholds, enabledComponents ...string) string {
	return RenderReportWithApp(s, window, instance, "sunshine", th, enabledComponents...)
}

// RenderReportWithApp 与 RenderReport 相同，但标题前缀用应用名（如 fuliApiGo）而非框架名。
// 【大厂标准】报告标题应标识"哪个服务"，而非"用什么框架写的"——
// 实测生产群收到 "sunshine 指标报告" 但那是 fuliApiGo 应用，值班人无法一眼识别。
func RenderReportWithApp(s *MetricSnapshot, window time.Duration, instance, appName string, th DiagnosisThresholds, enabledComponents ...string) string {
	if s == nil {
		return "指标快照为空"
	}
	sec := window.Seconds()
	if sec <= 0 {
		sec = 1
	}

	var b strings.Builder
	if appName == "" {
		appName = "sunshine" // 兼容：未设置时回落框架名
	}
	fmt.Fprintf(&b, "📊 %s 指标报告 · %s · %s\n", appName, FormatIntervalText(window), instance)
	b.WriteString(strings.Repeat("─", 28) + "\n")

	// 上次推送时间放开头（值班人第一眼看到最近推送，不用翻到运行时分组）
	if line := renderLastPushLine(s); line != "" {
		b.WriteString(line + "\n")
	}

	// 按启用组件展示（周期报告要全貌：配置了的组件指标都打印，含零值）。
	// enabledComponents 为空 = 展示全部 componentSpecs。
	allow := buildAllowSet(enabledComponents)
	for _, group := range groupOrder {
		lines := renderGroupAll(s, group, sec, allow, th)
		if len(lines) == 0 {
			continue
		}
		fmt.Fprintf(&b, "【%s】\n", group)
		for _, ln := range lines {
			b.WriteString(ln + "\n")
		}
	}

	// 未识别指标（新增组件未加 spec）：仍兜底展示，避免静默丢失
	if extra := renderUnrecognizedAll(s, sec, allow); len(extra) > 0 {
		b.WriteString("【其他】\n")
		for _, ln := range extra {
			b.WriteString(ln + "\n")
		}
	}
	return b.String()
}

// buildAllowSet 根据启用的配置段构建"允许展示的指标 base 集合"。
// enabledComponents 为空 = 全部 componentSpecs 允许展示。
// 匹配规则：指标 base 以该组件前缀开头，或属于恒展示清单。
func buildAllowSet(enabledComponents []string) map[string]bool {
	allow := map[string]bool{}
	// 恒展示清单（无条件）
	for _, p := range componentPrefixes[""] {
		allow[p] = true
	}
	if len(enabledComponents) == 0 {
		return nil // nil = 不过滤，展示全部
	}
	enabled := map[string]bool{}
	for _, c := range enabledComponents {
		enabled[c] = true
	}
	for comp, prefixes := range componentPrefixes {
		if comp == "" || !enabled[comp] {
			continue
		}
		for _, p := range prefixes {
			allow[p] = true
		}
	}
	return allow
}

// allowed 判断指标 base 是否在允许集合内（nil 集合 = 全部允许）。
func allowed(allow map[string]bool, base string) bool {
	if allow == nil {
		return true
	}
	for p := range allow {
		if strings.HasPrefix(base, p) {
			return true
		}
	}
	return false
}

// renderGroupAll 渲染分组内所有匹配允许集合的指标（含零值——周期报告要全貌）。
func renderGroupAll(s *MetricSnapshot, group string, sec float64, allow map[string]bool, th DiagnosisThresholds) []string {
	var lines []string
	type item struct {
		base string
		spec componentSpec
	}
	var items []item
	for name := range s.Durations {
		base := metricBase(name)
		spec, ok := componentSpecs[base]
		if ok && spec.group == group && allowed(allow, base) {
			items = append(items, item{base, spec})
		}
	}
	seen := map[string]bool{}
	for _, it := range items {
		seen[it.base] = true
	}
	appendItem := func(name string) {
		base := metricBase(name)
		if base == lastPushSpecKey {
			return // 上次推送时间已在报告开头展示，分组里跳过
		}
		spec, ok := componentSpecs[base]
		if !ok || spec.group != group || !allowed(allow, base) || seen[base] {
			return
		}
		seen[base] = true
		items = append(items, item{base, spec})
	}
	for name := range s.Counters {
		appendItem(name)
	}
	for name := range s.Gauges {
		appendItem(name)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].spec.label < items[j].spec.label })
	for _, it := range items {
		ln, isZero := renderItemMeaningful(s, it.base, it.spec, sec, th)
		if isZero || ln == "" {
			continue // 无样本/全零：不展示（配置了但无数据时分组仍出现，由 "-" 或跳过体现）
		}
		lines = append(lines, ln)
	}
	return lines
}

// renderQueuesLine 队列积压渲染：全 0 聚合为"N 个全部为 0"；
// 有积压只列非 0 的 top3（按积压量降序）+ 总数提示，突出异常队列。
func renderQueuesLine(label string, gm map[string]float64) string {
	if gaugeAllZero(gm) {
		return fmt.Sprintf("  %s: %d 个全部为 0", label, len(gm))
	}
	type kv struct {
		k string
		v float64
	}
	var nz []kv
	for k, v := range gm {
		if v != 0 {
			nz = append(nz, kv{k, v})
		}
	}
	sort.Slice(nz, func(i, j int) bool { return nz[i].v > nz[j].v })
	const maxShow = 3
	parts := make([]string, 0, maxShow+1)
	for i, it := range nz {
		if i >= maxShow {
			parts = append(parts, fmt.Sprintf("…共%d个有积压", len(nz)))
			break
		}
		parts = append(parts, fmt.Sprintf("%s=%.0f", compactLabelKey(it.k), it.v))
	}
	return fmt.Sprintf("  %s: %s", label, strings.Join(parts, ", "))
}

// gaugeThresholdText Gauge 指标的阈值展示文本：
// 优先 yml gaugeAbove 配置阈值（如 go_goroutines: 5000），其次 spec 内置 gaugeRule。
func gaugeThresholdText(base string, spec componentSpec, th DiagnosisThresholds) string {
	if th.GaugeAbove != nil {
		if v, ok := th.GaugeAbove[base]; ok && v > 0 {
			// 阈值单位与指标值一致：bytes 指标显示"阈值 1.0GB"而非"阈值 1073741824"
			// （同报告单位打架会让值班人算半天，实测堆内存踩坑）。
			if spec.unit == unitBytes {
				return fmt.Sprintf("阈值 %s", FormatBytes(v))
			}
			return fmt.Sprintf("阈值 %s", formatGaugeValue(v, spec.unit))
		}
	}
	if spec.gaugeRule != nil {
		return gaugeRuleText(spec.gaugeRule)
	}
	return ""
}

// gaugeRuleText Gauge 阈值规则的中文展示（如"阈值 50"/"掉0告警"）。
func gaugeRuleText(r *gaugeRule) string {
	switch r.kind {
	case gaugeRuleAbove:
		return fmt.Sprintf("阈值 %.0f", r.threshold)
	case gaugeRuleEqZero:
		return "掉0告警"
	}
	return ""
}

// renderItemMeaningful 渲染组件行并标记零值/无样本（周期报告过滤噪声用）：
//
//	Duration 无样本 / Counter 全零 / Gauge 无规则全零 → isZero=true（不展示）。
//	Gauge 有 gaugeRule 的 0 保留（断连等异常信号）。
func renderItemMeaningful(s *MetricSnapshot, base string, spec componentSpec, sec float64, th DiagnosisThresholds) (string, bool) {
	// 【必须按 spec.kind 选对应 map】不能无固定顺序遍历——
	// go_memstats_alloc_bytes(Gauge,当前堆内存) 与 go_memstats_alloc_bytes_total(Counter,累计分配)
	// 的 metricBase 相同；若先遍历 Counters 会取到累计总量（天文数字）并以 bytes 渲染，
	// 而非当前堆内存 MB（曾导致报告"堆内存: 64465672 bytes"）。
	// 按 kind 精确匹配可从根上消除同名跨类型冲突。
	switch spec.kind {
	case kindDuration, kindCache:
		for name, agg := range s.Durations {
			if metricBase(name) != base {
				continue
			}
			if agg == nil || agg.Count == 0 {
				return "", true // 无样本
			}
			line := renderDurationLine(spec.label, agg, sec, s.DurationsByLabel[name])
			if spec.kind == kindCache {
				if hitRate, ok := cacheHitRate(s); ok {
					line += fmt.Sprintf(" · 命中 %.1f%%", hitRate*100)
				}
			}
			return line, false
		}
	case kindCounter:
		for name, cm := range s.Counters {
			if metricBase(name) != base {
				continue
			}
			// Counter 零值也展示：连接池"0 次等待/0 超时"是有效信息，不是噪声。
			return renderCounterLine(spec.label, cm, sec, spec.unit), false
		}
	case kindGauge:
		for name, gm := range s.Gauges {
			if metricBase(name) != base {
				continue
			}
			// 队列积压（unit="queues"）：全 0 聚合、有积压只列非 0 top3。
			if spec.unit == "queues" && len(gm) > 1 {
				return renderQueuesLine(spec.label, gm), false
			}
			line := renderGaugeLine(spec.label, gm, spec.unit)
			// 有阈值的 Gauge 同显阈值：优先 yml gaugeAbove，其次 spec 内置 gaugeRule。
			if txt := gaugeThresholdText(base, spec, th); txt != "" {
				line += "（" + txt + "）"
			}
			return line, false
		}
	}
	return "", true // spec 登记但快照无数据
}

// gaugeAllZero 判断 Gauge 所有 label 值是否为 0。
func gaugeAllZero(gm map[string]float64) bool {
	if len(gm) == 0 {
		return true
	}
	for _, v := range gm {
		if v != 0 {
			return false
		}
	}
	return true
}

// renderUnrecognizedAll 兜底展示未登记但匹配允许集合的指标（含零值）。
func renderUnrecognizedAll(s *MetricSnapshot, sec float64, allow map[string]bool) []string {
	var lines []string
	var names []string
	seen := map[string]bool{}
	shouldRender := func(name string) bool {
		base := metricBase(name)
		if _, ok := componentSpecs[base]; ok {
			return false
		}
		if !allowed(allow, base) {
			return false
		}
		// go_/process_/reporter 噪声仍过滤（恒展示清单已含 go_goroutines 等关键项）
		if strings.HasPrefix(base, "go_") || strings.HasPrefix(base, "process_") ||
			strings.HasPrefix(base, "metrics_reporter_") {
			return false
		}
		if seen[base] {
			return false
		}
		seen[base] = true
		return true
	}
	for name := range s.Durations {
		if shouldRender(name) {
			names = append(names, name)
		}
	}
	for name := range s.Counters {
		if shouldRender(name) {
			names = append(names, name)
		}
	}
	for name := range s.Gauges {
		if shouldRender(name) {
			names = append(names, name)
		}
	}
	for name := range s.Summaries {
		if shouldRender(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		ln, isZero := renderUnrecognizedMeaningful(s, name, sec)
		if isZero || ln == "" {
			continue // 无样本/全零不进"其他"段（如 grpc_*_total 全 0）
		}
		lines = append(lines, ln)
	}
	return lines
}

// renderUnrecognizedMeaningful 兜底行 + 零值标记（与主渲染口径一致）。
func renderUnrecognizedMeaningful(s *MetricSnapshot, name string, sec float64) (string, bool) {
	if agg, ok := s.Durations[name]; ok {
		if agg == nil || agg.Count == 0 {
			return "", true
		}
		return renderDurationLine(name, agg, sec, s.DurationsByLabel[name]), false
	}
	if agg, ok := s.Summaries[name]; ok {
		if agg == nil || agg.Count == 0 {
			return "", true
		}
		return renderSummaryLine(name, agg, sec), false
	}
	if cm, ok := s.Counters[name]; ok {
		var total float64
		for _, v := range cm {
			total += v
		}
		if total == 0 {
			return "", true
		}
		return renderCounterLine(name, cm, sec), false
	}
	if gm, ok := s.Gauges[name]; ok {
		if gaugeAllZero(gm) {
			return "", true
		}
		return renderGaugeLine(name, gm, ""), false
	}
	return "", true
}

// renderDurationLine 渲染耗时组件行：QPS · 错误率 · P99。
// cache 类额外显示命中率（从 cache_hit_total/cache_miss_total 取）。
func renderDurationLine(label string, agg *DurationAgg, sec float64, breakdown map[string]*DurationAgg) string {
	if agg == nil || agg.Count == 0 {
		return fmt.Sprintf("  %s: 无样本", label)
	}
	// 统一走 RED 对象计算（与诊断 ComputeSLI/EvaluateSLO 同源口径）。
	// 构造单指标快照：ComputeRED 的 scope 是前缀匹配，这里用一个只用一次的临时快照。
	one := NewMetricSnapshot()
	one.Durations[label] = agg
	red := ComputeRED(one, label, sec)

	line := fmt.Sprintf("  %s: QPS %.1f · 错误 %.2f%%", label, red.Rate, red.ErrorRate*100)
	if red.Duration.P99 > 0 {
		line += fmt.Sprintf(" · P99 %s", FormatMs(red.Duration.P99))
	} else if mean := agg.MeanSec(); mean > 0 {
		line += fmt.Sprintf(" · 均值 %s", FormatMs(mean))
	}
	// 定时任务分链全展示：yml 里配了几个任务就显示几条（生产5个），
	// 不像 Redis/HTTP 有几十条需要 top3 截断——隐藏任务会让值班人无法确认其余任务健康。
	if label == "定时任务" {
		return line + renderBreakdown(breakdown, len(breakdown))
	}
	return line + renderBreakdown(breakdown)
}

// maxBreakdownItems 分链展示防御上限——正常业务远达不到，
// 仅防指标 label 异常高基数时刷屏（拆分推送兜底长度）。
const maxBreakdownItems = 200

// renderBreakdown 分链下钻：label 维度的耗时分解（如网关 api/notify 两条链、
// 副本维度的转发耗时）——聚合 P99 会把多条链混在一起，慢链被快链稀释后看不见。
//
// 显示条件：≥2 个 label 组合（1 个无信息量），按 P99 降序【全部展示】。
// 【大厂标准】有请求的分链就是排障线索，截掉 = 丢失信息——
// 实测 HTTP 两个接口、RabbitMQ 三个 Exchange 都被 top3 截掉过。
// 报告过长由 PushToWebhook 自动拆分多条（不再靠截断控制长度）。
// 仅保留 maxBreakdownItems 防御性上限，避免指标异常高基数刷屏。
func renderBreakdown(byLabel map[string]*DurationAgg, maxItems ...int) string {
	limit := maxBreakdownItems // 默认全展示（防御上限200）
	if len(maxItems) > 0 && maxItems[0] > 0 {
		limit = maxItems[0]
	}
	// 按第一个业务维度分组：labelsKey 含 result/status 等次要维度，
	// 直接用完整 key 会把同一条链（如 entry=api 的 ok/error）拆成多条。
	// 同维度合并桶后再算 P99，才是"每条链的真实耗时分布"。
	merged := make(map[string]*DurationAgg, len(byLabel))
	for lk, agg := range byLabel {
		if agg == nil || agg.Count == 0 {
			continue
		}
		k := breakdownKey(lk)
		// 过滤连接管理命令：ping/hello/client 是连接保活/握手，不是业务链路，
		// 混进分链会挤掉真正慢的 GET/SET/EVAL，误导排障。
		if isInfraCommand(k) {
			continue
		}
		dst := merged[k]
		if dst == nil {
			dst = &DurationAgg{Result: make(map[string]uint64)}
			merged[k] = dst
		}
		mergeDurationAgg(dst, agg)
	}
	n := len(merged)
	if n < 2 {
		return ""
	}
	type kv struct {
		k   string
		p99 float64
	}
	items := make([]kv, 0, n)
	for k, agg := range merged {
		if p99, ok := agg.P99Sec(); ok {
			items = append(items, kv{k, p99})
		}
	}
	if len(items) < 2 {
		return ""
	}
	sort.Slice(items, func(i, j int) bool { return items[i].p99 > items[j].p99 })
	if len(items) > limit {
		items = items[:limit]
	}
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, fmt.Sprintf("%s=%s", it.k, FormatMs(it.p99)))
	}
	return " · 分链 " + strings.Join(parts, ", ")
}

// mergeDurationAgg 累加窗口增量聚合（同指标同桶定义，Bounds 取首次）。
func mergeDurationAgg(dst, src *DurationAgg) {
	dst.Count += src.Count
	dst.SumSec += src.SumSec
	for r, n := range src.Result {
		dst.Result[r] += n
	}
	if len(dst.Bounds) == 0 && len(src.Bounds) > 0 {
		dst.Bounds = append([]float64(nil), src.Bounds...)
		dst.Counts = make([]uint64, len(src.Counts))
	}
	// 桶按索引对齐（同指标固定），长度不同时取较小值防越界
	for i := 0; i < len(src.Counts) && i < len(dst.Counts); i++ {
		dst.Counts[i] += src.Counts[i]
	}
}

// renderCounterLine 渲染计数组件行（如 etcd token 刷新、nacos 回调）。
func renderCounterLine(label string, cm map[string]float64, _ float64, unit ...string) string {
	u := "次"
	if len(unit) > 0 && unit[0] != "" {
		u = unit[0]
	}
	var total, errs float64
	for k, v := range cm {
		total += v
		// 精确匹配 result=error（避免 reason=error_timeout 等误判）
		if isErrorLabels(k) {
			errs += v
		}
	}
	if total == 0 {
		return fmt.Sprintf("  %s: 0 %s", label, u)
	}
	// 秒单位（累计等待时长）必须保留小数——%.0f 会把 0.5s 显示成 0 或 1。
	if u == "s" {
		line := fmt.Sprintf("  %s: %.3f s", label, total)
		if errs > 0 {
			line += fmt.Sprintf(" · 错误 %.0f", errs)
		}
		if dist := labelDistribution(cm, "result", 3); dist != "" {
			line += " · " + dist
		}
		return line
	}
	line := fmt.Sprintf("  %s: %.0f %s", label, total, u)
	if errs > 0 {
		line += fmt.Sprintf(" · 错误 %.0f", errs)
	}
	// 非 result 维度的分布（如 status=502 / reason=xxx）：按值降序展示 top3，
	// 否则多 label counter 被聚合成单值，运维丢关键信号（如 5xx 分布）。
	if dist := labelDistribution(cm, "result", 3); dist != "" {
		line += " · " + dist
	}
	return line
}

// labelDistribution 提取 labelKey 中指定维度的分布，按值降序取前 limit 个，
// 渲染为 "502=17 · 200=100"。skipKey 跳过的维度（如 result 已并入错误率）。
// 只有一个 key 或全为同值时不输出（避免噪音）。
func labelDistribution(cm map[string]float64, skipKey string, limit int) string {
	type kv struct {
		k string
		v float64
	}
	var items []kv
	seen := map[string]bool{}
	for lk, v := range cm {
		// 提取除 skipKey（result，已并入错误率）之外的维度值
		val := nonResultValue(lk, skipKey)
		if val == "" {
			continue // 只有 result 维度或无维度
		}
		if seen[val] {
			// 同值多 key（如多副本同状态）：累加
			for i := range items {
				if items[i].k == val {
					items[i].v += v
					break
				}
			}
			continue
		}
		seen[val] = true
		items = append(items, kv{val, v})
	}
	if len(items) <= 1 {
		return "" // 单值分布无信息量（total 已表达）
	}
	sort.Slice(items, func(i, j int) bool { return items[i].v > items[j].v })
	if len(items) > limit {
		items = items[:limit]
	}
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, fmt.Sprintf("%s=%.0f", it.k, it.v))
	}
	return strings.Join(parts, " · ")
}

// renderGaugeLine 渲染 gauge 行（运行时当前值）。
func renderGaugeLine(label string, gm map[string]float64, unit string) string {
	if len(gm) == 0 {
		return fmt.Sprintf("  %s: -", label)
	}
	// 连接类 Gauge（rabbitmq_connected 等多实例）：逐个列 URL 会刷屏，
	// 聚合为"总数/异常数"——运维关心的是"几个连接、断了几个"。
	if unit == "conn" {
		abnormal := 0
		for _, v := range gm {
			if v <= 0 {
				abnormal++
			}
		}
		if abnormal > 0 {
			return fmt.Sprintf("  %s: %d 个 · ⚠️ %d 个断开", label, len(gm), abnormal)
		}
		return fmt.Sprintf("  %s: %d 个 · 全部正常", label, len(gm))
	}
	// 单值（key 为空或唯一）：按 spec.unit 格式化
	if len(gm) == 1 {
		for _, v := range gm {
			switch unit {
			case unitBytes:
				return fmt.Sprintf("  %s: %s", label, FormatBytes(v))
			case "datetime":
				// Unix 秒时间戳 → 年月日时分秒毫秒（本地时区）
				return fmt.Sprintf("  %s: %s", label, FormatUnixMillis(v))
			default:
				// 与诊断异常原因口径一致（formatGaugeValue）——
				// 否则 120.5 在指标行显示120、异常原因显示120.50，同报告数值打架。
				return fmt.Sprintf("  %s: %s", label, formatGaugeValue(v, unit))
			}
		}
	}
	// 多 label（如副本健康态 replica=a:1, replica=b:0）：逐 key 渲染，
	// 绝不能只取第一个（会丢维度——4 副本只显示 1 个是信息丢失）。
	// 0 值必须显示（副本=0 是掉线信号），与队列积压（0=正常）语义不同，
	// 队列积压的聚合在 renderItemMeaningful 按 unit="queues" 特判。
	keys := make([]string, 0, len(gm))
	for k := range gm {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	const maxShow = 4
	parts := make([]string, 0, len(keys))
	for i, k := range keys {
		if i >= maxShow {
			parts = append(parts, fmt.Sprintf("…共%d个", len(keys)))
			break
		}
		parts = append(parts, fmt.Sprintf("%s=%s", compactLabelKey(k), formatGaugeValue(gm[k], unit)))
	}
	return fmt.Sprintf("  %s: %s", label, strings.Join(parts, ", "))
}

// isInfraCommand 判定"基础设施命令"——连接保活/握手/客户端内部操作，
// 不是业务链路，不应出现在分链下钻里（会挤掉真正慢的业务命令）。
func isInfraCommand(key string) bool {
	switch key {
	case "ping", "hello", "client", "auth", "select", "info", "quit":
		return true
	}
	return false
}

// breakdownKey 从 labelsKey 提取"业务主键维度"的值，用于分链聚合。
//
// 为什么不能用 compactLabelKey（取字母序第一个维度）：labelsKey 按维度名排序，
// 首维常是结果/协议维度而非业务维度——gRPC 首维是 grpc_code（结果码），
// HTTP 首维是 method（HTTP 方法）。按它们分桶会把不同 path/service 的样本
// 混算 P99，慢链被快链稀释，与"看最慢链"的初衷完全相反。
// 跳过这些次要维度，取第一个非结果维度（path/grpc_method/service/replica 等）。
func breakdownKey(lk string) string {
	for _, pair := range strings.Split(lk, ",") {
		name, value, ok := strings.Cut(pair, "=")
		if !ok || value == "" {
			continue
		}
		if isResultDimension(name) {
			continue
		}
		return value
	}
	// 全是结果维度（如纯 result=ok/error）→ 退回原 key（至少不丢信息）
	return lk
}

// isResultDimension 判定"结果/协议类"维度——它们描述调用结果而非业务链路，
// 不适合作为分链主键（同一条链的 ok/error 应合并）。
func isResultDimension(name string) bool {
	switch name {
	case "result", "status", "grpc_code", "grpc_status", "code", "method", "http_method":
		return true
	}
	return false
}

// compactLabelKey 压缩 labelKey 为可读短键：取第一个维度的值
// （labelsKey 按维度名排序，多 key 场景第一个维度通常是区分主键，
// 如副本健康态的 replica=a:80；重复的公共维度如 route=order 省略）。
func compactLabelKey(lk string) string {
	first, _, ok := strings.Cut(lk, ",")
	if !ok {
		first = lk // 单维度
	}
	if _, v, ok := strings.Cut(first, "="); ok {
		return v
	}
	return first
}

// renderUnrecognizedLine 渲染兜底指标行 + 零值标记。

// renderSummaryLine 渲染 Summary 家族（如 *_size_bytes）：均值按字节/通用值展示，
// 绝不套用耗时的 ms 或错误率/P99 口径。
func renderSummaryLine(name string, agg *DurationAgg, sec float64) string {
	if agg == nil || agg.Count == 0 {
		return fmt.Sprintf("  %s: 无样本", name)
	}
	mean := agg.SumSec / float64(agg.Count)
	unit := "B"
	if !strings.Contains(name, "_bytes") {
		unit = "" // 非字节 Summary：只渲染裸均值，不臆测单位
	}
	if unit == "B" {
		return fmt.Sprintf("  %s: 均值 %s/次 · QPS %.1f", name, FormatBytes(mean), float64(agg.Count)/sec)
	}
	return fmt.Sprintf("  %s: 均值 %.2f/次 · QPS %.1f", name, mean, float64(agg.Count)/sec)
}

// nonResultValue 提取 labelKey 中最后一个非 skipKey 维度的值。
// labelsKey 按维度名排序，业务惯例把告警关键维度（status/reason）放最后——
// 取末位得到 "200"/"502" 这类干净的分布键；只有 skipKey（result，已并入
// 错误率）时返回空。
func nonResultValue(labelKey, skipKey string) string {
	last := ""
	for _, pair := range strings.Split(labelKey, ",") {
		k, v, ok := strings.Cut(pair, "=")
		if !ok || k == skipKey {
			continue
		}
		last = v
	}
	return last
}

// cacheHitRate 从 cache_hit_total/cache_miss_total 计算命中率。
// 返回 (命中率, 是否有数据)。
func cacheHitRate(s *MetricSnapshot) (float64, bool) {
	var hit, miss float64
	found := false
	for name, cm := range s.Counters {
		base := metricBase(name)
		if base == "cache_hit" {
			for _, v := range cm {
				hit += v
			}
			found = true
		}
		if base == "cache_miss" {
			for _, v := range cm {
				miss += v
			}
			found = true
		}
	}
	if !found || hit+miss == 0 {
		return 0, false
	}
	return hit / (hit + miss), true
}

// IsKnownGaugeKey 校验 gaugeAbove 配置 key 是否匹配已知指标 base。
// 【配置防御】yml 里 gaugeAbove 的 key 必须与实际指标名一致，否则阈值静默失效
// （曾实测 yml 配 go_memstats_heap_alloc_bytes 而实际指标是 go_memstats_alloc_bytes，
// 1GB 堆内存阈值完全不生效）。供启动时校验配置用。
func IsKnownGaugeKey(key string) bool {
	_, ok := componentSpecs[key]
	return ok
}
