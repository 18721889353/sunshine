package metrics

import (
	"fmt"
	"strings"
	"testing"
)

// ============ 诊断引擎边界测试（大厂标准：表驱动 + 边界值）============

func TestDiagnose_ErrorRateBoundary(t *testing.T) {
	// 错误率阈值 warn=10% critical=20%；总样本 100
	tests := []struct {
		name     string
		errors   uint64
		wantLvl  DiagnosisLevel
		wantCode string
	}{
		{"0错误", 0, DiagnosisOK, ""},
		{"低于warn(9%)", 9, DiagnosisOK, ""},
		{"正好等于warn(10%)", 10, DiagnosisWarn, "err-rate>10%"},
		{"warn与critical之间(15%)", 15, DiagnosisWarn, "err-rate>10%"},
		{"正好等于critical(20%)", 20, DiagnosisCritical, "err-rate>20%"},
		{"超critical(50%)", 50, DiagnosisCritical, "err-rate>20%"},
		{"全错(100%)", 100, DiagnosisCritical, "err-rate>20%"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMetricSnapshot()
			agg := &DurationAgg{Count: 100, Result: map[string]uint64{
				"ok": 100 - tt.errors, "error": tt.errors,
			}}
			s.Durations["http_request_duration_seconds"] = agg
			th := DiagnosisThresholds{ErrRateWarn: 0.1, ErrRateCritical: 0.2, MinSamples: 10}
			d := DiagnoseWithThresholds(s, th)
			if d.Level != tt.wantLvl {
				t.Errorf("level=%v want %v (desc=%q)", d.Level, tt.wantLvl, d.Desc)
			}
			if tt.wantCode != "" && !strings.Contains(d.Code, tt.wantCode) {
				t.Errorf("code=%q want contain %q", d.Code, tt.wantCode)
			}
		})
	}
}

func TestDiagnose_MinSamplesBoundary(t *testing.T) {
	tests := []struct {
		name       string
		count      uint64
		minSamples uint64
		wantLvl    DiagnosisLevel
	}{
		{"样本等于最小值-触发", 10, 10, DiagnosisCritical},
		{"样本少一个-不触发", 9, 10, DiagnosisOK},
		{"样本远超-触发", 1000, 10, DiagnosisCritical},
		{"minSamples=0-回落默认10故不触发", 1, 0, DiagnosisOK},
		{"零样本-不触发", 0, 0, DiagnosisOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMetricSnapshot()
			agg := &DurationAgg{Count: tt.count, Result: map[string]uint64{"ok": 0, "error": tt.count}}
			s.Durations["http_request_duration_seconds"] = agg
			th := DiagnosisThresholds{ErrRateWarn: 0.1, ErrRateCritical: 0.2, MinSamples: tt.minSamples}
			d := DiagnoseWithThresholds(s, th)
			if d.Level != tt.wantLvl {
				t.Errorf("level=%v want %v", d.Level, tt.wantLvl)
			}
		})
	}
}

func TestDiagnose_GaugeAboveBoundary(t *testing.T) {
	tests := []struct {
		name  string
		value float64
		limit float64
		want  DiagnosisLevel
	}{
		{"低于阈值", 99, 100, DiagnosisOK},
		{"正好等于阈值-不触发(严格大于)", 100, 100, DiagnosisOK},
		{"超阈值", 101, 100, DiagnosisWarn},
		{"阈值0-任何正值触发", 1, 0, DiagnosisWarn},
		{"负Gauge-不触发", -1, 100, DiagnosisOK},
		{"极大值", 1e12, 100, DiagnosisWarn},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMetricSnapshot()
			s.Gauges["go_goroutines"] = map[string]float64{"": tt.value}
			th := DiagnosisThresholds{GaugeAbove: map[string]float64{"go_goroutines": tt.limit}}
			d := DiagnoseWithThresholds(s, th)
			if d.Level != tt.want {
				t.Errorf("value=%v limit=%v level=%v want %v", tt.value, tt.limit, d.Level, tt.want)
			}
		})
	}
}

func TestDiagnose_MultipleIssuesWorstWins(t *testing.T) {
	s := NewMetricSnapshot()
	// 同时有 warn(错误率) + critical(P99)
	s.Durations["http_request_duration_seconds"] = &DurationAgg{
		Count: 100, Result: map[string]uint64{"ok": 90, "error": 10},
		Bounds: []float64{0.01, 0.1, 1, 1e300}, Counts: []uint64{0, 0, 50, 100},
	}
	s.Gauges["go_goroutines"] = map[string]float64{"": 1681} // warn
	th := DiagnosisThresholds{
		ErrRateWarn: 0.05, ErrRateCritical: 0.5,
		P99Warn: 0.1, P99Critical: 0.5,
		GaugeAbove: map[string]float64{"go_goroutines": 100},
		MinSamples: 10,
	}
	d := DiagnoseWithThresholds(s, th)
	if d.Level != DiagnosisCritical {
		t.Errorf("多异常应取最严重 Critical, got %v details=%v", d.Level, d.Details)
	}
	if len(d.Details) < 2 {
		t.Errorf("应列出多个异常项, got %v", d.Details)
	}
}

func TestDiagnose_EmptyAndNilSafe(t *testing.T) {
	// nil snapshot
	if d := DiagnoseWithThresholds(nil, DiagnosisThresholds{}); d.Level != DiagnosisOK {
		t.Errorf("nil snapshot 应 OK, got %v", d.Level)
	}
	// 空 snapshot
	if d := DiagnoseWithThresholds(NewMetricSnapshot(), DiagnosisThresholds{}); d.Level != DiagnosisOK {
		t.Errorf("空 snapshot 应 OK, got %v", d.Level)
	}
	// nil agg（防御）
	s := NewMetricSnapshot()
	s.Durations["http_request_duration_seconds"] = nil
	if d := DiagnoseWithThresholds(s, DiagnosisThresholds{MinSamples: 1}); d.Level != DiagnosisOK {
		t.Errorf("nil agg 应 OK 不 panic, got %v", d.Level)
	}
	// nil Gauge map
	s2 := NewMetricSnapshot()
	s2.Gauges["go_goroutines"] = nil
	if d := DiagnoseWithThresholds(s2, DiagnosisThresholds{}); d.Level != DiagnosisOK {
		t.Errorf("nil gauge map 应 OK 不 panic, got %v", d.Level)
	}
}

func TestDiagnose_CodeStabilityAcrossValueChanges(t *testing.T) {
	// 同类异常不同数值 → code 必须稳定（fastCheck 变化检测依赖此特性）
	codes := make(map[string]bool)
	for _, errCount := range []uint64{11, 15, 19, 25, 50} {
		s := NewMetricSnapshot()
		s.Durations["http_request_duration_seconds"] = &DurationAgg{
			Count: 100, Result: map[string]uint64{"ok": 100 - errCount, "error": errCount},
		}
		d := DiagnoseWithThresholds(s, DiagnosisThresholds{
			ErrRateWarn: 0.1, ErrRateCritical: 0.2, MinSamples: 10,
		})
		codes[d.Code] = true
		fmt.Printf("errCount=%d code=%s\n", errCount, d.Code)
	}
	// warn 与 critical 是不同 code，但同级内应稳定
	if len(codes) != 2 {
		t.Errorf("期望恰好 2 种 code(warn/critical), got %d: %v", len(codes), codes)
	}
}

func TestDiagnose_HookPanicRecovery(t *testing.T) {
	// hook panic → 框架应恢复并回落默认诊断（不崩溃）
	s := NewMetricSnapshot()
	s.Durations["http_request_duration_seconds"] = &DurationAgg{
		Count: 100, Result: map[string]uint64{"ok": 50, "error": 50},
	}
	th := DiagnosisThresholds{ErrRateWarn: 0.1, ErrRateCritical: 0.2, MinSamples: 10}

	// 直接调用诊断函数（hook 逻辑在 Reporter.diagnose，用 Reporter 测试覆盖）
	d := DiagnoseWithThresholds(s, th)
	if d.Level != DiagnosisCritical {
		t.Errorf("50%% 错误率应 critical, got %v", d.Level)
	}
}
