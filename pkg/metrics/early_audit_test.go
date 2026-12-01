package metrics

import (
	"math"
	"strings"
	"testing"
	"time"
)

// TestBreakdownKey_SkipsResultDimensions 分链下钻必须跳过结果/协议维度，
// 取业务主键维度（否则 gRPC 按 grpc_code 分桶、HTTP 按 method 分桶，慢链被稀释）。
func TestBreakdownKey_SkipsResultDimensions(t *testing.T) {
	cases := []struct{ key, want string }{
		{"grpc_code=OK,grpc_method=Query,grpc_service=order.Service", "Query"},
		{"method=POST,path=/api/order,result=ok,status=200", "/api/order"},
		{"replica=a:80,route=order", "a:80"},
		{"result=ok,status=200", "result=ok,status=200"}, // 全是结果维度→原样返回
	}
	for _, c := range cases {
		if got := breakdownKey(c.key); got != c.want {
			t.Errorf("breakdownKey(%q) = %q, want %q", c.key, got, c.want)
		}
	}
}

// TestQuantile_ShortCountsBounded Counts 短于 Bounds 时 rank 超界不能返回天文数字。
func TestQuantile_ShortCountsBounded(t *testing.T) {
	d := &DurationAgg{
		Count:  100,
		Bounds: []float64{0.1, 1.0, math.Inf(1)},
		Counts: []uint64{10}, // 只有 1 个 Count，rank=90 会超界
	}
	got, ok := d.quantile(0.9)
	if !ok {
		t.Fatal("应返回值")
	}
	if got >= 1e300 || math.IsInf(got, 1) {
		t.Errorf("越界兜底不能是 +Inf/1e300 天文数字, got %v", got)
	}
	if got < 0 || got > 1.0 {
		t.Errorf("兜底值应是有界桶上界(<=1.0), got %v", got)
	}
}

// TestMergeDurationAgg_DistinctChains 两条链 ok/error 合并后应同桶（分链不按结果拆）。
func TestMergeDurationAgg_DistinctChains(t *testing.T) {
	bounds := []float64{0.1, 1.0, math.Inf(1)}
	counts := []uint64{9, 10, 1}
	byLabel := map[string]*DurationAgg{
		"method=POST,path=/slow,result=ok":    {Count: 10, Bounds: bounds, Counts: counts, Result: map[string]uint64{"ok": 10}},
		"method=POST,path=/slow,result=error": {Count: 2, Bounds: bounds, Counts: counts, Result: map[string]uint64{"error": 2}},
		"method=GET,path=/fast,result=ok":     {Count: 10, Bounds: bounds, Counts: counts, Result: map[string]uint64{"ok": 10}},
	}
	// renderBreakdown 需要 2~6 个分组，这里应合并成 2 组（path=/slow 与 /fast）
	out := renderBreakdown(byLabel)
	if !strings.Contains(out, "分链") {
		t.Errorf("应输出分链信息, got %q", out)
	}
}

// TestFormatUnixMillis Unix 秒时间戳渲染成年月日时分秒毫秒。
func TestFormatUnixMillis(t *testing.T) {
	// 固定时区为 +08:00：FormatUnixMillis 按本地时区渲染，
	// 硬编码时间戳的时分秒依赖时区——CI 若跑在 UTC 机器会断言失败（可移植性）。
	old := time.Local
	time.Local = time.FixedZone("CST", 8*3600)
	defer func() { time.Local = old }()

	if got := FormatUnixMillis(0); got != "-" {
		t.Errorf("0 应显示 -, got %q", got)
	}
	// 2026-11-30 11:29:10.123 +08:00 = 1796009350.123
	got := FormatUnixMillis(1796009350.123)
	if !strings.Contains(got, "2026年11月30日") || !strings.Contains(got, "11时29分10秒123毫秒") {
		t.Errorf("应为中文年月日时分秒毫秒格式, got %q", got)
	}
}
