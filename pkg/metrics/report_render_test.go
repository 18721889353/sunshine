package metrics

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestRenderReport_ZeroFolding 全零/无样本指标折叠，非零指标保留。

// TestRenderReport_ConnAggregation 多连接 Gauge 聚合，不逐个列 URL。
func TestRenderReport_ConnAggregation(t *testing.T) {
	s := NewMetricSnapshot()
	gm := map[string]float64{}
	for i := 1; i <= 20; i++ {
		gm[fmt.Sprintf("url=amqp://host/#%d", i)] = 1
	}
	s.Gauges["rabbitmq_connected"] = gm

	out := RenderReport(s, 59*time.Second, "test", DiagnosisThresholds{})
	if !strings.Contains(out, "20 个 · 全部正常") {
		t.Errorf("连接应聚合, got:/n%s", out)
	}
	if strings.Contains(out, "amqp://host/#1=") {
		t.Errorf("不应逐个列连接 URL, got:/n%s", out)
	}
}

// TestRenderReport_HealthSummary 健康摘要永远显示（OK 也有），单项异常不重复展开。
func TestRenderReport_HealthSummary(t *testing.T) {
	s := NewMetricSnapshot()
	s.Gauges["go_goroutines"] = map[string]float64{"": 1680}
	report := RenderReport(s, 59*time.Second, "test", DiagnosisThresholds{})

	ok := mergeDiagnosisIntoReport(report, Diagnosis{Level: DiagnosisOK}, s, 59)
	if !strings.Contains(ok, "✅ 正常") {
		t.Errorf("OK 也应有健康摘要, got:/n%s", ok)
	}

	crit := mergeDiagnosisIntoReport(report, Diagnosis{
		Level:   DiagnosisCritical,
		Desc:    "Redis 错误率 30%",
		Details: []string{"Redis 错误率 30%"}, // 单项 → 不重复展开
	}, s, 59)
	if !strings.Contains(crit, "🔴") || !strings.Contains(crit, "Redis 错误率 30%") {
		t.Errorf("严重摘要应含等级与描述, got:/n%s", crit)
	}
	if strings.Count(crit, "Redis 错误率 30%") != 1 {
		t.Errorf("单项异常不应重复展开, got:/n%s", crit)
	}
}

// TestIsInfraCommand 连接管理命令不进分链。
func TestIsInfraCommand(t *testing.T) {
	for _, cmd := range []string{"ping", "hello", "client", "auth"} {
		if !isInfraCommand(cmd) {
			t.Errorf("%s 应判为基础命令", cmd)
		}
	}
	for _, cmd := range []string{"GET", "SET", "EVAL", "order"} {
		if isInfraCommand(cmd) {
			t.Errorf("%s 不应判为基础命令", cmd)
		}
	}
}

// TestRenderItemMeaningful_KindPriority 同名跨类型指标必须按 spec.kind 选对应 map。
// go_memstats_alloc_bytes(Gauge,当前堆内存) vs go_memstats_alloc_bytes_total(Counter,累计分配)
// metricBase 相同——若先遍历 Counters 会取到累计总量(天文数字 bytes)，必须取 Gauge。
func TestRenderItemMeaningful_KindPriority(t *testing.T) {
	s := NewMetricSnapshot()
	s.Gauges["go_memstats_alloc_bytes"] = map[string]float64{"": 64983840}
	s.Counters["go_memstats_alloc_bytes_total"] = map[string]float64{"": 999999999999}

	spec := componentSpecs["go_memstats_alloc_bytes"]
	line, isZero := renderItemMeaningful(s, "go_memstats_alloc_bytes", spec, 60, DiagnosisThresholds{})
	if isZero {
		t.Fatal("不应折叠")
	}
	if line != "  堆内存: 62.0MB" {
		t.Errorf("应取 Gauge 当前值渲染 MB，got %q", line)
	}
}

// TestRenderStatusLine_SelfConsistent 入口健康但组件异常时，状态行必须自洽：
// 显示异常数 + 首要原因，与下方"异常原因"呼应，避免"QPS高/可用性100%却告警"的困惑。
func TestRenderStatusLine_SelfConsistent(t *testing.T) {
	s := NewMetricSnapshot()
	s.Durations["http_request_duration_seconds"] = &DurationAgg{
		Count: 100, SumSec: 2, Result: map[string]uint64{"ok": 100},
		Bounds: []float64{0.01, 0.1, 1, 1e300}, Counts: []uint64{20, 80, 100, 100}}
	s.Durations["redis_operation_duration_seconds"] = &DurationAgg{
		Count: 50, SumSec: 100, Result: map[string]uint64{"ok": 50},
		Bounds: []float64{0.01, 0.1, 1, 1e300}, Counts: []uint64{0, 0, 0, 50}}
	s.Gauges["go_goroutines"] = map[string]float64{"": 1681}
	th := DiagnosisThresholds{P99Warn: 1, P99Critical: 5, MinSamples: 10,
		GaugeAbove: map[string]float64{"go_goroutines": 100}}
	d := DiagnoseWithThresholds(s, th)

	line := renderStatusLine(s, 30, d)
	if !strings.Contains(line, "项异常") {
		t.Errorf("多项异常状态行应标注异常数, got %q", line)
	}
	if !strings.Contains(line, "入口") {
		t.Errorf("状态行应含入口KPI, got %q", line)
	}
	// 单项异常：状态行不重复完整描述（下方异常原因区已展示）
	d1 := Diagnosis{Level: DiagnosisWarn, Desc: "Redis 错误率 30%", Details: []string{"Redis 错误率 30%"}}
	line1 := renderStatusLine(s, 30, d1)
	if strings.Count(line1, "Redis 错误率 30%") != 0 {
		t.Errorf("单项异常状态行不应重复描述, got %q", line1)
	}
}

// TestRenderStatusLine_UTF8Headline 状态行 headline 必须完整展示且 UTF-8 无损。
// 长 label 含关键定位信息，截断会丢失排障线索；企微长度上限由 PushToWebhook 兜底。
func TestRenderStatusLine_UTF8Headline(t *testing.T) {
	s := NewMetricSnapshot()
	s.Gauges["go_goroutines"] = map[string]float64{"": 1681}
	longDesc := "HTTP接入 错误率 30.0%（阈值 20%）· 分链 /api/order 错误率 45% 且 P99 超阈值"
	d := Diagnosis{Level: DiagnosisCritical, Desc: longDesc, Details: []string{
		longDesc, "Redis 错误率 25%（阈值 20%）", "goroutine 超过阈值",
	}}
	line := renderStatusLine(s, 30, d)
	// 有效 UTF-8：不应有替换字符 U+FFFD
	if strings.ContainsRune(line, '\uFFFD') {
		t.Errorf("状态行含 UTF-8 损坏字符: %q", line)
	}
	// 完整展示：长描述不应被截断（无省略号）
	if strings.Contains(line, "…") {
		t.Errorf("headline 应完整展示不截断: %q", line)
	}
	if !strings.Contains(line, longDesc) {
		t.Errorf("headline 缺完整描述: %q", line)
	}
}

// TestRenderStatusLine_FewSamplesLabeled 样本不足时 KPI 不可信，必须标注——
// 实测 S1 场景 9 样本全错 → "✅ 正常 · 可用性0.00%" 让值班人误判系统全挂。
func TestRenderStatusLine_FewSamplesLabeled(t *testing.T) {
	s := NewMetricSnapshot()
	s.Durations["http_request_duration_seconds"] = &DurationAgg{
		Count: 9, SumSec: 1, Result: map[string]uint64{"error": 9},
		Bounds: []float64{0.01, 0.1, 1, 1e300}, Counts: []uint64{1, 5, 9, 9}}
	line := renderStatusLine(s, 30, Diagnosis{Level: DiagnosisOK})
	if !strings.Contains(line, "样本9<10") {
		t.Errorf("样本不足应标注, got %q", line)
	}
	// 样本充足时不标注
	s.Durations["http_request_duration_seconds"].Count = 100
	s.Durations["http_request_duration_seconds"].Result = map[string]uint64{"ok": 100}
	line2 := renderStatusLine(s, 30, Diagnosis{Level: DiagnosisOK})
	if strings.Contains(line2, "样本") {
		t.Errorf("样本充足不应标注, got %q", line2)
	}
}

// TestGaugeFormatConsistency 同一 Gauge 值在指标行与异常原因必须显示一致——
// 实测 V3 场景 120.5：指标行 %.0f→"120"，异常原因 formatGaugeValue→"120.50"，同报告打架。
func TestGaugeFormatConsistency(t *testing.T) {
	s := NewMetricSnapshot()
	s.Gauges["db_pool_in_use_connections"] = map[string]float64{"db=mysql": 120.5}
	th := DiagnosisThresholds{GaugeAbove: map[string]float64{"db_pool_in_use_connections": 100}}
	rep := RenderReport(s, 30*time.Second, "test", th, "database")
	d := DiagnoseWithThresholds(s, th)
	text := mergeDiagnosisIntoReport(rep, d, s, 30)

	// 指标行与异常原因都应显示 120.50
	if strings.Count(text, "120.50") < 2 {
		t.Errorf("指标行与异常原因都应显示120.50，got:/n%s", text)
	}
	if strings.Contains(text, "120（阈值") {
		t.Errorf("指标行不应四舍五入成120，got:/n%s", text)
	}
	// 多label场景
	s2 := NewMetricSnapshot()
	s2.Gauges["db_pool_in_use_connections"] = map[string]float64{"db=mysql": 120.5, "db=slave": 50}
	rep2 := RenderReport(s2, 30*time.Second, "test", th, "database")
	if !strings.Contains(rep2, "120.50") {
		t.Errorf("多label指标行也应显示120.50, got:/n%s", rep2)
	}
}

// TestGaugeThresholdTextUnit 阈值显示须与指标值单位一致——
// 堆内存 1GB 阈值原显示"阈值 1073741824"，指标行却显示"26.5MB"，同报告单位打架。
func TestGaugeThresholdTextUnit(t *testing.T) {
	th := DiagnosisThresholds{GaugeAbove: map[string]float64{
		"go_memstats_alloc_bytes": 1073741824,
		"go_goroutines":           5000,
	}}
	// bytes 指标 → 人类可读
	spec := componentSpec{label: "堆内存", unit: "bytes"}
	got := gaugeThresholdText("go_memstats_alloc_bytes", spec, th)
	if !strings.Contains(got, "GB") || strings.Contains(got, "1073741824") {
		t.Errorf("bytes阈值应显示GB, got %q", got)
	}
	// 普通指标 → 整数
	got2 := gaugeThresholdText("go_goroutines", componentSpec{label: "goroutine"}, th)
	if got2 != "阈值 5000" {
		t.Errorf("普通阈值应显示整数, got %q", got2)
	}
}
