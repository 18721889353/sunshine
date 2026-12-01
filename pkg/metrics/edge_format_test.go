package metrics

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

// ============ 格式化边界测试 ============

func TestFormatBytes_AllBoundaries(t *testing.T) {
	tests := []struct {
		name string
		in   float64
		want string
	}{
		{"零", 0, "0B"},
		{"负数归零", -5, "0B"},
		{"1字节", 1, "1B"},
		{"1023字节", 1023, "1023B"},
		{"1KB", 1024, "1.0KB"},
		{"1MB", 1024 * 1024, "1.0MB"},
		{"1GB", 1024 * 1024 * 1024, "1.0GB"},
		{"1TB", 1e12, "931.3GB"},        // 1e12/1024^3
		{"极大值不越界", 1e300, "8.7e+281EB"}, // 科学计数法防撑爆报告
		{"NaN", math.NaN(), "-B"},
		{"+Inf", math.Inf(1), "+InfB"},
		{"-Inf", math.Inf(-1), "-InfB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FormatBytes(tt.in)
			if got != tt.want {
				t.Errorf("FormatBytes(%v)=%q want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestFormatUnixMillis_Boundaries(t *testing.T) {
	// 固定时区为 +08:00：FormatUnixMillis 按本地时区渲染，
	// 下面的时分秒断言依赖 +08:00——CI 在 UTC 机器会失败（可移植性）。
	old := time.Local
	time.Local = time.FixedZone("CST", 8*3600)
	defer func() { time.Local = old }()

	tests := []struct {
		name string
		sec  float64
		want string
	}{
		{"零=从未推送", 0, "-"},
		{"负数", -1, "-"},
		{"极小正数", 0.0004, "1970年01月01日 08时00分00秒000毫秒"},
		{"标准秒", 1796009350, "含2026年"},
		{"带毫秒", 1796009350.123, "2026年11月30日 11时29分10秒123毫秒"},
		{"极大值", 1e15, "不panic"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FormatUnixMillis(tt.sec)
			if got == "" {
				t.Error("不应返回空")
			}
			if tt.want != "" && tt.want != "含2026年" && tt.want != "不panic" {
				if got != tt.want {
					t.Errorf("got=%q want=%q", got, tt.want)
				}
			}
			if tt.want == "含2026年" && !strings.Contains(got, "2026年") {
				t.Errorf("got=%q 应含2026年", got)
			}
		})
	}
}

func TestFormatIntervalText_Boundaries(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{0, "近0秒"},
		{time.Second, "近1秒"},
		{59 * time.Second, "近59秒"},
		{60 * time.Second, "近1分钟"},
		{90 * time.Second, "近90秒"}, // 现有实现：不足60整数倍按秒
		{time.Hour, "近60分钟"},       // 现有实现：只到分钟级
		{-time.Second, "近-1秒"},
	}
	for _, tt := range tests {
		got := FormatIntervalText(tt.d)
		if got != tt.want {
			t.Errorf("FormatIntervalText(%v)=%q want %q", tt.d, got, tt.want)
		}
	}
}

func TestFormatMs_Boundaries(t *testing.T) {
	for _, v := range []float64{0, 1e-9, 0.001, 1, 60, 3600, 1e6} {
		got := FormatMs(v)
		if got == "" || strings.Contains(got, "NaN") {
			t.Errorf("FormatMs(%v)=%q 异常", v, got)
		}
	}
}

// ============ 渲染边界测试 ============

func TestRenderReport_ExtremeValues(t *testing.T) {
	tests := []struct {
		name  string
		build func() *MetricSnapshot
	}{
		{"空快照", func() *MetricSnapshot { return NewMetricSnapshot() }},
		{"nil值保护", func() *MetricSnapshot {
			s := NewMetricSnapshot()
			s.Durations["http_request_duration_seconds"] = nil
			s.Gauges["go_goroutines"] = nil
			s.Counters["panic_recovered"] = nil
			return s
		}},
		{"超大label数量", func() *MetricSnapshot {
			s := NewMetricSnapshot()
			gm := map[string]float64{}
			for i := 0; i < 1000; i++ {
				gm[fmt.Sprintf("queue=Q%d", i)] = float64(i)
			}
			s.Gauges["rabbitmq_queue_messages"] = gm
			return s
		}},
		{"超长label值", func() *MetricSnapshot {
			s := NewMetricSnapshot()
			s.Gauges["rabbitmq_connected"] = map[string]float64{strings.Repeat("x", 10000): 1}
			return s
		}},
		{"特殊字符label", func() *MetricSnapshot {
			s := NewMetricSnapshot()
			s.Gauges["redis_pool_total_conns"] = map[string]float64{"pool=默认,中文=✓,emoji=🔥": 1}
			return s
		}},
		{"NaN/Inf值", func() *MetricSnapshot {
			s := NewMetricSnapshot()
			s.Gauges["go_goroutines"] = map[string]float64{"": math.NaN()}
			s.Gauges["go_memstats_alloc_bytes"] = map[string]float64{"": math.Inf(1)}
			return s
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.build()
			// 不应 panic；报告不为空
			out := RenderReport(s, 30*time.Second, "test", DiagnosisThresholds{})
			if out == "" {
				t.Error("报告不应为空")
			}
		})
	}
}

func TestRenderReport_NoTruncationAtWeComLimit(t *testing.T) {
	// 企微 markdown 消息上限约 4096 字节，text 约 2048；极端多指标不应崩溃
	s := NewMetricSnapshot()
	for i := 0; i < 200; i++ {
		nm := fmt.Sprintf("custom_metric_%d", i)
		s.Gauges[nm] = map[string]float64{"": float64(i)}
	}
	out := RenderReport(s, 60*time.Second, "test", DiagnosisThresholds{})
	if len(out) == 0 {
		t.Error("不应为空")
	}
	fmt.Printf("极端报告字节数=%d\n", len(out))
}

func TestRenderQueuesLine_Boundaries(t *testing.T) {
	tests := []struct {
		name string
		gm   map[string]float64
		want string
	}{
		{"空", map[string]float64{}, "0 个全部为 0"},
		{"单队列0", map[string]float64{"queue=A": 0}, "1 个全部为 0"},
		{"单队列有值", map[string]float64{"queue=A": 5}, "A=5"},
		{"全0多队列", map[string]float64{"queue=A": 0, "queue=B": 0}, "2 个全部为 0"},
		{"混合只列非0", map[string]float64{"queue=A": 0, "queue=B": 10}, "B=10"},
		{"top3降序", map[string]float64{"A": 1, "B": 3, "C": 2, "D": 4}, "D=4, B=3, C=2"},
		{"超3个有积压", map[string]float64{"A": 1, "B": 2, "C": 3, "D": 4, "E": 5}, "E=5, D=4, C=3, …共5个有积压"},
		{"负值", map[string]float64{"A": -1, "B": 2}, "B=2, A=-1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := renderQueuesLine("积压", tt.gm)
			if !strings.Contains(got, tt.want) {
				t.Errorf("got=%q want contain %q", got, tt.want)
			}
		})
	}
}

// Gauge 阈值展示的边界（0/负/NaN）
func TestGaugeThresholdText_Boundaries(t *testing.T) {
	spec := componentSpecs["go_goroutines"]
	tests := []struct {
		name string
		th   DiagnosisThresholds
		want string
	}{
		{"无阈值", DiagnosisThresholds{}, ""},
		{"yml阈值", DiagnosisThresholds{GaugeAbove: map[string]float64{"go_goroutines": 5000}}, "阈值 5000"},
		{"yml阈值0-回落空", DiagnosisThresholds{GaugeAbove: map[string]float64{"go_goroutines": 0}}, ""},
		{"内置rule兜底", DiagnosisThresholds{GaugeAbove: map[string]float64{}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := gaugeThresholdText("go_goroutines", spec, tt.th)
			if got != tt.want {
				t.Errorf("got=%q want %q", got, tt.want)
			}
		})
	}
	// eqZero 规则
	eqSpec := componentSpecs["rabbitmq_connected"]
	if got := gaugeThresholdText("rabbitmq_connected", eqSpec, DiagnosisThresholds{}); got != "掉0告警" {
		t.Errorf("eqZero 应显示掉0告警, got %q", got)
	}
}
