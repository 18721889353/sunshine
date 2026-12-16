package metrics

import (
	"math"
	"strings"
	"testing"
)

// TestDiagnose_OK 正常
func TestDiagnose_OK(t *testing.T) {
	s := NewMetricSnapshot()
	s.Durations["redis_operation_duration_seconds"] = &DurationAgg{
		Count: 1000, SumSec: 2, Result: map[string]uint64{"ok": 1000},
	}
	d := Diagnose(s)
	if d.Level != DiagnosisOK {
		t.Errorf("应正常, got %v (%s)", d.Level, d.Desc)
	}
}

// TestDiagnose_ErrorRate 错误率超阈值
func TestDiagnose_ErrorRate(t *testing.T) {
	s := NewMetricSnapshot()
	// 100 样本 10% 错误 → warn（>=5%）
	s.Durations["redis_operation_duration_seconds"] = &DurationAgg{
		Count: 100, SumSec: 2, Result: map[string]uint64{"ok": 90, "error": 10},
	}
	d := Diagnose(s)
	if d.Level != DiagnosisWarn {
		t.Errorf("应警告, got %v", d.Level)
	}
	if d.Code == "" || d.Code == "ok" {
		t.Errorf("异常 code 不应为 ok, got %q", d.Code)
	}
}

// TestDiagnose_Critical 严重错误率
func TestDiagnose_Critical(t *testing.T) {
	s := NewMetricSnapshot()
	// 100 样本 30% 错误 → critical（>=20%）
	s.Durations["http_request_duration_seconds"] = &DurationAgg{
		Count: 100, SumSec: 2, Result: map[string]uint64{"ok": 70, "error": 30},
	}
	d := Diagnose(s)
	if d.Level != DiagnosisCritical {
		t.Errorf("应严重, got %v", d.Level)
	}
}

// TestDiagnose_MinSamples 样本太少不诊断
func TestDiagnose_MinSamples(t *testing.T) {
	s := NewMetricSnapshot()
	// 5 样本 100% 错误 → 样本 < 10，不诊断
	s.Durations["x_duration_seconds"] = &DurationAgg{
		Count: 5, Result: map[string]uint64{"error": 5},
	}
	d := Diagnose(s)
	if d.Level != DiagnosisOK {
		t.Errorf("样本太少应不诊断, got %v", d.Level)
	}
}

// TestDiagnose_CodeStable 同一异常 code 稳定（fastCheck 依赖）
func TestDiagnose_CodeStable(t *testing.T) {
	mk := func(errCnt uint64) Diagnosis {
		s := NewMetricSnapshot()
		s.Durations["redis_operation_duration_seconds"] = &DurationAgg{
			Count: 100, Result: map[string]uint64{"ok": 100 - errCnt, "error": errCnt},
		}
		return Diagnose(s)
	}
	d1 := mk(6) // 6% → warn(5%~20%)
	d2 := mk(8) // 8% → 仍 warn，计数变了但 code 应稳定
	if d1.Level != DiagnosisWarn || d2.Level != DiagnosisWarn {
		t.Fatalf("两者应同为 warn: %v / %v", d1.Level, d2.Level)
	}
	if d1.Code != d2.Code {
		t.Errorf("同级异常 code 应稳定: %q vs %q", d1.Code, d2.Code)
	}
}

// TestWorse 取更严重
func TestWorse(t *testing.T) {
	ok := Diagnosis{Level: DiagnosisOK, Code: "ok"}
	warn := Diagnosis{Level: DiagnosisWarn, Code: "w"}
	crit := Diagnosis{Level: DiagnosisCritical, Code: "c"}
	if worse(ok, warn).Level != DiagnosisWarn {
		t.Error("warn 应胜过 ok")
	}
	if worse(warn, crit).Level != DiagnosisCritical {
		t.Error("critical 应胜过 warn")
	}
	if worse(crit, warn).Level != DiagnosisCritical {
		t.Error("critical 应保持")
	}
}

// TestDiagnose_CounterError Counter 类静默故障应触发告警
// （etcd_token_refresh / nacos_config_callback 是 Phase 1 特意加的失败静默指标）
func TestDiagnose_CounterError(t *testing.T) {
	s := NewMetricSnapshot()
	s.Counters["etcd_token_refresh_total"] = map[string]float64{
		"result=ok":    10,
		"result=error": 2, // 刷新失败 2 次 → 静默故障，应告警
	}
	d := Diagnose(s)
	if d.Level != DiagnosisWarn {
		t.Errorf("Counter error 应触发警告, got %v", d.Level)
	}
	if d.Code != "etcd_token_refresh:counter-error" {
		t.Errorf("code 应含 counter-error, got %q", d.Code)
	}
}

// TestDiagnose_CounterNoError Counter 无 error 不告警
func TestDiagnose_CounterNoError(t *testing.T) {
	s := NewMetricSnapshot()
	s.Counters["etcd_token_refresh_total"] = map[string]float64{"result=ok": 10}
	d := Diagnose(s)
	if d.Level != DiagnosisOK {
		t.Errorf("全 ok 不应告警, got %v", d.Level)
	}
}

// TestDiagnose_MultipleIssues 多来源同级异常时，Code 取稳定先者（duration 遍历在 counter 前）
func TestDiagnose_MultipleIssues(t *testing.T) {
	s := NewMetricSnapshot()
	// redis duration warn
	s.Durations["redis_operation_duration_seconds"] = &DurationAgg{
		Count: 100, Result: map[string]uint64{"ok": 90, "error": 10},
	}
	// etcd counter error warn
	s.Counters["etcd_token_refresh_total"] = map[string]float64{"result=error": 1}
	d := Diagnose(s)
	if d.Level != DiagnosisWarn {
		t.Errorf("应警告, got %v", d.Level)
	}
	// 诊断取最严重，同级取先出现（duration 遍历在 counter 前）
	if d.Code != "redis_operation:err-rate>5%" {
		t.Errorf("同级应保留先出现的稳定 code, got %q", d.Code)
	}
}

// TestDiagnoseWithThresholds_Custom 自定义阈值生效（大厂标准：业务可覆盖基线）
func TestDiagnoseWithThresholds_Custom(t *testing.T) {
	s := NewMetricSnapshot()
	// 10% 错误率：默认(5% warn)会告警，自定义阈值(20% warn)不告警
	s.Durations["redis_operation_duration_seconds"] = &DurationAgg{
		Count: 100, Result: map[string]uint64{"ok": 90, "error": 10},
	}
	// 默认阈值 → warn
	if d := Diagnose(s); d.Level != DiagnosisWarn {
		t.Errorf("默认阈值 10%% 应 warn, got %v", d.Level)
	}
	// 自定义更宽松 → ok
	宽松 := DiagnosisThresholds{ErrRateWarn: 0.30, ErrRateCritical: 0.50}
	if d := DiagnoseWithThresholds(s, 宽松); d.Level != DiagnosisOK {
		t.Errorf("自定义阈值 30%% 应 ok, got %v", d.Level)
	}
	// 自定义更严格 → critical
	严格 := DiagnosisThresholds{ErrRateWarn: 0.01, ErrRateCritical: 0.05}
	if d := DiagnoseWithThresholds(s, 严格); d.Level != DiagnosisCritical {
		t.Errorf("自定义阈值 5%% 应 critical, got %v", d.Level)
	}
}

// TestDiagnosisThresholds_Normalize 零值字段回落默认
func TestDiagnosisThresholds_Normalize(t *testing.T) {
	partial := DiagnosisThresholds{ErrRateWarn: 0.10} // 只覆盖一个字段
	n := partial.normalize()
	if n.ErrRateWarn != 0.10 {
		t.Errorf("覆盖的字段应保留, got %v", n.ErrRateWarn)
	}
	if n.MinSamples != 10 {
		t.Errorf("未覆盖字段应回落默认 10, got %v", n.MinSamples)
	}
	if n.P99Warn != 1.0 {
		t.Errorf("未覆盖字段应回落默认 1.0, got %v", n.P99Warn)
	}
	if n.CounterRateWarn != 3 {
		t.Errorf("未覆盖字段应回落框架基线 3 次/分, got %v", n.CounterRateWarn)
	}
}

// TestDiagnoseWithThresholds_CounterRateNonFiniteFallsBack 守护 counterRateWarn
// 脏值防御：NaN 不满足 >0、+Inf 会让 "ratePerMin < 阈值" 恒真（Counter 静默
// 故障永不告警）。非有限数与负数一律回落框架基线 3 次/分，不静默运行。
func TestDiagnoseWithThresholds_CounterRateNonFiniteFallsBack(t *testing.T) {
	s := NewMetricSnapshot()
	s.Counters["etcd_token_refresh_total"] = map[string]float64{"result=error": 10}
	s.WindowSec = 60
	s.RateEligible = true // 周期链：真正会走速率判定的路径
	if d := DiagnoseWithThresholds(s, DiagnosisThresholds{}); d.Level != DiagnosisWarn {
		t.Fatalf("前置条件：10 次/分 应告警, got %+v", d)
	}
	want := DefaultDiagnosisThresholds().CounterRateWarn
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -1} {
		th := DiagnosisThresholds{CounterRateWarn: v}
		if got := th.normalize().CounterRateWarn; got != want {
			t.Errorf("counterRateWarn=%v 脏值应回落基线 %v, got %v", v, want, got)
		}
		if d := DiagnoseWithThresholds(s, th); d.Level != DiagnosisWarn {
			t.Errorf("counterRateWarn=%v 不得吞掉 Counter 静默故障告警, got %+v", v, d)
		}
	}
}

// TestDiagnose_MultipleDetails 多组件异常全部进 Details（不吞次要异常）
// 但 Code 仍是单一最严重项——fastCheck 变化检测语义不变。
func TestDiagnose_MultipleDetails(t *testing.T) {
	s := NewMetricSnapshot()
	// 三个 warn 项：两个 duration 错误率 + 一个 counter 错误
	s.Durations["redis_operation_duration_seconds"] = &DurationAgg{
		Count: 100, Result: map[string]uint64{"ok": 85, "error": 15}, // 15% → warn
	}
	s.Durations["http_request_duration_seconds"] = &DurationAgg{
		Count: 100, Result: map[string]uint64{"ok": 90, "error": 10}, // 10% → warn
	}
	s.Counters["etcd_token_refresh_total"] = map[string]float64{"result=error": 3} // counter warn

	d := Diagnose(s)
	if d.Level != DiagnosisWarn {
		t.Fatalf("应 warn, got %v", d.Level)
	}
	if len(d.Details) < 3 {
		t.Errorf("应收集全部 3 项异常, got %d: %v", len(d.Details), d.Details)
	}
	// Code 仍是单一值（fastCheck 兼容）
	if strings.Contains(d.Code, ",") {
		t.Errorf("Code 应保持单一稳定值, got %q", d.Code)
	}
	// 渲染应展示全部
	text := RenderDiagnosis(d)
	if !strings.Contains(text, "3 项") {
		t.Errorf("报告应展示异常项数, got %q", text)
	}
	if !strings.Contains(text, "etcd") {
		t.Errorf("报告应含 etcd 异常, got %q", text)
	}
}

// TestRenderDiagnosis_Evidence Evidence 渲染：OK 带证据也要展示，异常时信号跟在明细后。
func TestRenderDiagnosis_Evidence(t *testing.T) {
	// OK + Evidence：业务 hook 正常摘要
	ok := Diagnosis{Level: DiagnosisOK, Evidence: []string{"502=0", "副本=3"}}
	line := RenderDiagnosis(ok)
	if !strings.Contains(line, "502=0") || !strings.Contains(line, "副本=3") {
		t.Errorf("OK+Evidence 应渲染信号, got %q", line)
	}

	// 无 Evidence 的 OK：返回空（框架默认行为不变）
	if got := RenderDiagnosis(Diagnosis{Level: DiagnosisOK}); got != "" {
		t.Errorf("空 OK 应返回空, got %q", got)
	}

	// 异常 + Evidence：明细 + 信号都渲染
	crit := Diagnosis{
		Level: DiagnosisCritical, Code: "downstream_down", Desc: "下游异常",
		Details: []string{"502=180"}, Evidence: []string{"502=180", "摘除=2"},
	}
	line = RenderDiagnosis(crit)
	if !strings.Contains(line, "502=180") || !strings.Contains(line, "摘除=2") {
		t.Errorf("异常应渲染明细+信号, got %q", line)
	}
}

// TestDiagnose_GRPCCounterNotDuplicated 守护 gRPC 去重白名单：
// grpc_server_handled_total(Counter) 与 grpc_server_handling_seconds(Histogram)
// 是同一批请求，错误只能由 SLI 错误率告警一次。
//
// 历史 bug：白名单误写 grpc_server_handling_count（不存在的指标），
// 导致 gRPC 错误同时弹出"错误率"和"累计异常N次"两条告警。
func TestDiagnose_GRPCCounterNotDuplicated(t *testing.T) {
	s := NewMetricSnapshot()
	s.Durations["grpc_server_handling_seconds"] = &DurationAgg{
		Count: 100, SumSec: 2,
		Result: map[string]uint64{"ok": 90, "error": 10}, // 10% → warn
		Bounds: []float64{0.005, 0.01, 1e300},
		Counts: []uint64{50, 80, 100},
	}
	s.Counters["grpc_server_handled_total"] = map[string]float64{
		"grpc_code=OK,grpc_method=Ping":       90,
		"grpc_code=Internal,grpc_method=Ping": 10,
	}

	d := Diagnose(s)
	if d.Level != DiagnosisWarn {
		t.Fatalf("10%% gRPC 错误率应 warn, got %+v", d)
	}
	if !strings.Contains(d.Code, "grpc_server_handling:err-rate") {
		t.Errorf("应由 Histogram SLI 告警, got Code=%q", d.Code)
	}
	for _, detail := range d.Details {
		if strings.Contains(detail, "累计异常") || strings.Contains(detail, "gRPC服务端调用 失败") {
			t.Errorf("gRPC Counter 不应重复告警, details=%v", d.Details)
		}
	}
}

// TestDiagnosisHook Hook 类型契约：返回 nil 表示不接管。
func TestDiagnosisHook(t *testing.T) {
	var h DiagnosisHook = func(s *MetricSnapshot, th DiagnosisThresholds) *Diagnosis {
		if s == nil {
			t.Error("hook 应收到快照")
		}
		return &Diagnosis{Level: DiagnosisCritical, Code: "biz:custom", Desc: "业务定制", Evidence: []string{"x=1"}}
	}
	d := h(NewMetricSnapshot(), DiagnosisThresholds{})
	if d == nil || d.Code != "biz:custom" || len(d.Evidence) != 1 {
		t.Errorf("hook 返回契约不符: %+v", d)
	}
	// nil 回落语义
	var nilHook DiagnosisHook = func(*MetricSnapshot, DiagnosisThresholds) *Diagnosis { return nil }
	if nilHook(NewMetricSnapshot(), DiagnosisThresholds{}) != nil {
		t.Error("nil hook 应回落")
	}
}

// TestDiagnose_CounterRateThreshold 守护「链路身份显式授权」的速率判定模型：
//
//	· 周期报告链（RateEligible=true）+ 窗口 >= 30s → 按"次/分"抑制低速率故障；
//	· 秒级快巡链（RateEligible=false）→ 任何窗口都不抑制，出现即告警；
//	· 窗口 < 30s 即使被授权也不折算（单次错误换算速率虚高，数据有效性保护）。
//
// 链路身份不再由窗口时长猜测：快巡窗口因样本累积超过 30s 时仍不得降噪。
func TestDiagnose_CounterRateThreshold(t *testing.T) {
	// rateEligible 显式声明链路身份，杜绝"用窗口秒数猜链路"
	mk := func(errs, windowSec float64, rateEligible bool) *MetricSnapshot {
		s := NewMetricSnapshot()
		s.WindowSec = windowSec
		s.RateEligible = rateEligible
		s.Counters["sentinel_block_total"] = map[string]float64{
			"result=error": errs,
			"result=ok":    100,
		}
		return s
	}
	rateTh := DiagnosisThresholds{CounterRateWarn: 3}

	// 未授权（快巡链）：出现即告警，与阈值、窗口都无关
	if d := Diagnose(mk(1, 60, false)); d.Level != DiagnosisWarn {
		t.Errorf("快巡链 1 次错误必须告警, got %+v", d)
	}
	if d := DiagnoseWithThresholds(mk(1, 60, false), rateTh); d.Level != DiagnosisWarn {
		t.Errorf("快巡链不得被速率阈值抑制, got %+v", d)
	}

	// 周期链 + 长窗：1 次/60s = 1/min < 3 → 不告警
	if d := DiagnoseWithThresholds(mk(1, 60, true), rateTh); d.Level != DiagnosisOK {
		t.Errorf("周期链偶发 1 次不应告警, got %+v", d)
	}
	// 4 次/60s = 4/min >= 3 → warn，且描述带速率
	d := DiagnoseWithThresholds(mk(4, 60, true), rateTh)
	if d.Level != DiagnosisWarn {
		t.Fatalf("周期链 4 次/分应 warn, got %+v", d)
	}
	if !strings.Contains(d.Details[0], "次/分") {
		t.Errorf("描述应含速率, got %q", d.Details[0])
	}

	// 5s 快巡：1 次也必须告警（12 次/分持续故障不得被静默），且不伪装成已降噪
	short := DiagnoseWithThresholds(mk(1, 5, false), rateTh)
	if short.Level != DiagnosisWarn {
		t.Errorf("快巡 5s/1 次错误应告警, got %+v", short)
	} else if len(short.Details) > 0 && strings.Contains(short.Details[0], "次/分") {
		t.Errorf("快巡不应标注速率口径, got %q", short.Details[0])
	}
	burst := DiagnoseWithThresholds(mk(4, 5, false), rateTh)
	if burst.Level != DiagnosisWarn {
		t.Fatalf("快巡密集爆发应秒级告警, got %+v", burst)
	}
	if len(burst.Details) > 0 && strings.Contains(burst.Details[0], "次/分") {
		t.Errorf("快巡不应标注速率口径, got %q", burst.Details[0])
	}

	// 数据有效性：被授权但窗口 < 30s 也不折算；>= 30s 才判速率
	if d := DiagnoseWithThresholds(mk(1, 29.9, true), rateTh); d.Level != DiagnosisWarn {
		t.Errorf("授权链 29.9s 窗口不足以折算速率，应出现即告警, got %+v", d)
	}
	if d := DiagnoseWithThresholds(mk(1, 30, true), rateTh); d.Level != DiagnosisOK {
		t.Errorf("30s 窗口 1 次 = 2 次/分 < 3 应被抑制, got %+v", d)
	}
	if d := DiagnoseWithThresholds(mk(2, 30, true), rateTh); d.Level != DiagnosisWarn {
		t.Errorf("30s 窗口 2 次 = 4 次/分 >= 3 应告警, got %+v", d)
	}

	// 自定义阈值 0.5/min：1 次/60s 应 warn
	if d := DiagnoseWithThresholds(mk(1, 60, true), DiagnosisThresholds{CounterRateWarn: 0.5}); d.Level != DiagnosisWarn {
		t.Errorf("自定义速率阈值应生效, got %+v", d)
	}
	// 负数是脏值 → 回落基线 3 次/分；1 次/60s 仍应被抑制
	if d := DiagnoseWithThresholds(mk(1, 60, true), DiagnosisThresholds{CounterRateWarn: -1}); d.Level != DiagnosisOK {
		t.Errorf("负阈值应回落基线 3 次/分（1 次/60s 被抑制）, got %+v", d)
	}
	// 首推 / 直接调用：WindowSec=0 且未授权 → 出现即告警
	s := NewMetricSnapshot()
	s.Counters["etcd_token_refresh_total"] = map[string]float64{"result=error": 1}
	if d := Diagnose(s); d.Level != DiagnosisWarn {
		t.Errorf("全量累计快照应出现即告警, got %+v", d)
	}
}

// TestDiagnose_FastCheckAccumulatedWindowNoRateSuppression 守护链路身份不被
// 窗口时长覆盖：fastCheck 在"结论未变且样本不足"时不推进基准，窗口会累积到
// 30s 以上；若用窗口时长猜链路身份，这一轮的低速率故障会被速率阈值静默
// （上一版 C 的残留：有界延迟）。显式 RateEligible=false 后必须仍然告警。
func TestDiagnose_FastCheckAccumulatedWindowNoRateSuppression(t *testing.T) {
	th := DiagnosisThresholds{CounterRateWarn: 3}
	for _, windowSec := range []float64{30, 45, 60, 120} {
		s := NewMetricSnapshot()
		s.WindowSec = windowSec
		s.RateEligible = false // 快巡链：窗口再长也没有降噪授权
		s.Counters["sentinel_block_total"] = map[string]float64{"result=error": 1, "result=ok": 100}
		if d := DiagnoseWithThresholds(s, th); d.Level != DiagnosisWarn {
			t.Errorf("快巡窗口累积到 %.0fs 仍不得抑制告警, got %+v", windowSec, d)
		}
	}
}

// TestDiagnose_CounterRateShortWindowNoSilentDrop 守护 P1 回归：
// 「counterRateWarn: 3 + 只留 alert 路由」部署下，12 次/分的持续 Counter 故障
// 曾被永久静默——5s 快巡按绝对次数兜底（每轮 1 次 < 阈值 3 → OK），而周期链
// 的诊断结果只经 periodic 路由外发，关闭 periodic 后两条链都没有出口。
// 修复后快巡链无降噪授权，5s/1 次即告警；周期链 30s/6 次按 12 次/分同样告警。
func TestDiagnose_CounterRateShortWindowNoSilentDrop(t *testing.T) {
	th := DiagnosisThresholds{CounterRateWarn: 3}
	for _, tc := range []struct {
		name         string
		errs         float64
		windowSec    float64
		rateEligible bool
	}{
		{"5s 快巡 1 次（12 次/分）", 1, 5, false},
		{"30s 周期 6 次（12 次/分）", 6, 30, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewMetricSnapshot()
			s.WindowSec = tc.windowSec
			s.RateEligible = tc.rateEligible
			s.Counters["sentinel_block_total"] = map[string]float64{
				"result=error": tc.errs,
				"result=ok":    100,
			}
			if d := DiagnoseWithThresholds(s, th); d.Level != DiagnosisWarn {
				t.Errorf("12 次/分持续故障不得被速率阈值静默, got %+v", d)
			}
		})
	}
}

// TestDiagnoseGaugeBytesUnitConsistent 守护 bytes 类 Gauge 的单位口径：
// 报告指标行（render.gaugeThresholdText / renderGaugeLine）对 unit="bytes"
// 做了 FormatBytes 换算（注释明写"同报告单位打架会让值班人算半天，实测
// 堆内存踩坑"），但诊断告警正文仍输出字节原值——同一份报告里
// "堆内存: 1.0GB（阈值 1.0GB）" 与 "当前 1073741825，阈值 1073741824" 并存。
// 修复后告警正文必须与指标行同单位。
func TestDiagnoseGaugeBytesUnitConsistent(t *testing.T) {
	const threshold = float64(1024 * 1024 * 1024) // 1GB
	s := NewMetricSnapshot()
	s.Gauges["go_memstats_alloc_bytes"] = map[string]float64{"": threshold + 1}
	th := DiagnosisThresholds{GaugeAbove: map[string]float64{"go_memstats_alloc_bytes": threshold}}

	d := DiagnoseWithThresholds(s, th)
	if d.Level != DiagnosisWarn {
		t.Fatalf("堆内存超阈值应告警, got %+v", d)
	}
	if len(d.Details) == 0 {
		t.Fatal("应有告警详情")
	}
	got := d.Details[0]
	// 告警正文不得出现字节原值（值班人无法心算 1073741824 = 1GB）
	if strings.Contains(got, "1073741824") || strings.Contains(got, "1073741825") {
		t.Errorf("告警正文不得输出字节原值（应与指标行同单位）, got %q", got)
	}
	if !strings.Contains(got, "GB") {
		t.Errorf("告警正文应按字节单位展示（与指标行一致）, got %q", got)
	}
}
