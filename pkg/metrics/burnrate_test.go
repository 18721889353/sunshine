package metrics

import (
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestBurnRateTracker_InvalidPolicyWarns 非法 SLO 配置必须留 WARN（配置错误不能静默）。
// 对照代码库既定哲学（validateRawThresholds/validateThresholds 都对脏配置留启动 WARN）：
// NewBurnRateTrackerWithPolicy 收到非法 Availability（>1/NaN/Inf）时，EvaluateAt 会
// 静默返回 Valid=false（BurnRate 告警彻底失效），若不提示则业务方无从排查。
// 修复前：静默 → 本测试 FAIL；修复后：留 WARN → PASS。行为仍为"不判定"（不误报）。
func TestBurnRateTracker_InvalidPolicyWarns(t *testing.T) {
	original := logWarnFn.Load()
	t.Cleanup(func() { logWarnFn.Store(original) })

	var warned atomic.Bool
	SetLogWarnFn(func(string) { warned.Store(true) })

	// 非法：>1 → 应 WARN（对照 EvaluateSLO 的 invalid-availability 可见标记）
	_ = NewBurnRateTrackerWithPolicy(BurnRateWindow{}, BurnRateWindow{}, SLO{Availability: 1.5})
	if !warned.Load() {
		t.Error("非法 Availability(>1) 应留 WARN，不能静默")
	}

	// 非法：NaN → 应 WARN
	warned.Store(false)
	_ = NewBurnRateTrackerWithPolicy(BurnRateWindow{}, BurnRateWindow{}, SLO{Availability: math.NaN()})
	if !warned.Load() {
		t.Error("非法 Availability(NaN) 应留 WARN，不能静默")
	}

	// 合法：0.99 → 不应误报 WARN
	warned.Store(false)
	_ = NewBurnRateTrackerWithPolicy(BurnRateWindow{}, BurnRateWindow{}, SLO{Availability: 0.99})
	if warned.Load() {
		t.Error("合法 SLO 不应误报 WARN")
	}

	// 合法：1（零容忍，有专门分支处理）→ 不应误报 WARN
	warned.Store(false)
	_ = NewBurnRateTrackerWithPolicy(BurnRateWindow{}, BurnRateWindow{}, SLO{Availability: 1})
	if warned.Load() {
		t.Error("Availability=1（零容忍）不应误报 WARN")
	}
}

// TestBurnRateTracker_MultiWindow 守护 P2：短窗+长窗同时超速才确认，
// 单窗超速（刚启动的瞬时抖动）不确认。
func TestBurnRateTracker_MultiWindow(t *testing.T) {
	// 默认策略即 0.99 可用性 + 14.4x（与文档一致，不再从 ToSLO 推导）
	now := time.Now()
	hot := SLI{GoodEvents: 70, BadEvents: 30, TotalEvents: 100}  // 30% → 30x
	cool := SLI{GoodEvents: 100, BadEvents: 0, TotalEvents: 100} // 0%

	// 1. 两窗都热 → 确认
	tr := NewBurnRateTracker(BurnRateWindow{}, BurnRateWindow{})
	for i := 0; i < 3; i++ {
		tr.Observe(now.Add(-time.Duration(i)*time.Minute), hot)
	}
	r := tr.EvaluateAt(now)
	if !r.Valid || !r.Alerting {
		t.Fatalf("双窗超速应确认, got %+v", r)
	}
	if len(r.Windows) != 2 {
		t.Fatalf("应有短/长两个窗口, got %d", len(r.Windows))
	}

	// 2. 只有短窗热（长窗历史是冷的）→ 不确认
	tr2 := NewBurnRateTracker(BurnRateWindow{}, BurnRateWindow{})
	for i := 10; i < 50; i += 10 {
		tr2.Observe(now.Add(-time.Duration(i)*time.Minute), cool)
	}
	tr2.Observe(now.Add(-time.Minute), hot)
	r2 := tr2.EvaluateAt(now)
	if r2.Alerting {
		t.Errorf("仅短窗超速不应确认, got %+v", r2)
	}
	if len(r2.Windows) == 2 && !(r2.Windows[0].Alerting && !r2.Windows[1].Alerting) {
		t.Errorf("短窗应超速、长窗应正常, got %+v", r2.Windows)
	}

	// 3. 无样本不误报；真正非法的 SLO 不判定
	empty := NewBurnRateTracker(BurnRateWindow{}, BurnRateWindow{}).EvaluateAt(now)
	if empty.Alerting || RenderMultiWindowBurnRate(empty) != "" {
		t.Errorf("无样本不应告警/渲染, got %+v", empty)
	}
	// Availability=1 是"零错误容忍"：任何错误都应告警，不能静默不判定
	// （静默会让"配了 100% 可用性"的业务永远收不到告警且无任何提示）
	tolerance := NewBurnRateTrackerWithPolicy(BurnRateWindow{}, BurnRateWindow{}, SLO{Availability: 1}).EvaluateAt(now)
	if !tolerance.Valid {
		t.Error("Availability=1 应按零错误容忍判定，不应静默")
	}
	// 真正非法（>1）才不判定，避免误报
	invalid := NewBurnRateTrackerWithPolicy(BurnRateWindow{}, BurnRateWindow{}, SLO{Availability: 1.5}).EvaluateAt(now)
	if invalid.Valid {
		t.Error("Availability>1 应判为非法目标")
	}
}

// TestRenderMultiWindowBurnRate 渲染格式与追加行为。
func TestRenderMultiWindowBurnRate(t *testing.T) {
	r := MultiWindowResult{
		Valid: true, Alerting: true,
		Windows: []WindowBurn{
			{Name: "5m", BurnRate: 30, Alerting: true, Samples: 100},
			{Name: "1h", BurnRate: 20, Alerting: true, Samples: 1000},
		},
	}
	line := RenderMultiWindowBurnRate(r)
	for _, want := range []string{"5m 30.0x", "1h 20.0x", "多窗口确认"} {
		if !strings.Contains(line, want) {
			t.Errorf("应含 %q, got %q", want, line)
		}
	}
	text := appendMultiWindowBurnRate("📊 test 指标报告\n正文\n", r)
	if !strings.HasPrefix(text, "📊 test 指标报告\n") || !strings.Contains(text, "BurnRate") {
		t.Errorf("追加 BurnRate 行异常: %q", text)
	}
}

// TestMergeBurnRateDiagnosis 选项开启后才并入诊断，Code 稳定不含数值。
func TestMergeBurnRateDiagnosis(t *testing.T) {
	now := time.Now()
	tr := NewBurnRateTracker(BurnRateWindow{}, BurnRateWindow{})
	hot := SLI{GoodEvents: 70, BadEvents: 30, TotalEvents: 100}
	for i := 0; i < 3; i++ {
		tr.Observe(now.Add(-time.Duration(i)*time.Minute), hot)
	}
	d := Diagnosis{Level: DiagnosisWarn, Code: "http_request:err-rate>5%"}

	// 默认关闭：不合并
	(&Reporter{burnTracker: tr}).mergeBurnRateDiagnosis(&d)
	if d.Code != "http_request:err-rate>5%" {
		t.Errorf("默认不应合并 BurnRate, got %q", d.Code)
	}
	// 开启后合并为 Critical；Code 必须保留业务指纹（组合指纹），
	// 否则 BurnRate 持续告警期间业务诊断变化会被固定的 burn code 吞掉。
	(&Reporter{burnTracker: tr, burnRateAlerting: true}).mergeBurnRateDiagnosis(&d)
	if d.Level != DiagnosisCritical ||
		!strings.Contains(d.Code, "burn-rate:multi-window") ||
		!strings.Contains(d.Code, "http_request:err-rate>5%") {
		t.Errorf("开启后应升级为 BurnRate 严重告警且保留业务指纹, got %+v", d)
	}
}

// TestBurnRate_ZeroErrorTolerance Availability=1（零错误容忍）不能静默不判定。
func TestBurnRate_ZeroErrorTolerance(t *testing.T) {
	now := time.Now()
	tr := NewBurnRateTrackerWithPolicy(BurnRateWindow{}, BurnRateWindow{}, SLO{Availability: 1})
	tr.Observe(now.Add(-30*time.Minute), SLI{GoodEvents: 0, BadEvents: 1})
	tr.Observe(now, SLI{GoodEvents: 0, BadEvents: 1})
	r := tr.EvaluateAt(now)
	if !r.Valid {
		t.Fatal("Availability=1 应能判定（任何错误都告警），不应静默")
	}
	if !r.Alerting {
		t.Errorf("零错误容忍下有任何错误都应告警, got %+v", r)
	}
}

// TestBurnRateWindowNameFallback 窗口展示名必须与实际时长一致。
func TestBurnRateWindowNameFallback(t *testing.T) {
	tr := NewBurnRateTrackerWithPolicy(
		BurnRateWindow{Duration: 2 * time.Hour}, BurnRateWindow{}, SLO{Availability: 0.99})
	if tr.long.Name != tr.long.Duration.String() {
		t.Errorf("长窗口名应与时长一致（%q vs %q）", tr.long.Name, tr.long.Duration.String())
	}
	if tr.long.Duration <= tr.short.Duration {
		t.Errorf("长窗口应大于短窗口: short=%v long=%v", tr.short.Duration, tr.long.Duration)
	}
}
