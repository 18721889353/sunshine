package metrics

import "testing"

// TestResultForStatus 可用性 SLI 只统计系统故障（5xx），
// 业务异常（401未登录/404订单不存在/400参数错）不算系统错误。
func TestResultForStatus(t *testing.T) {
	cases := []struct {
		status int
		want   string
	}{
		{200, "ok"}, {201, "ok"}, {301, "ok"}, {304, "ok"},
		{400, "ok"}, // 参数错=业务拒绝
		{401, "ok"}, // 未登录=业务拒绝
		{403, "ok"}, // 无权限=业务拒绝
		{404, "ok"}, // 订单不存在=业务拒绝
		{429, "ok"}, // 限流=主动保护
		{500, "error"}, {502, "error"}, {503, "error"},
	}
	for _, c := range cases {
		if got := resultForStatus(c.status); got != c.want {
			t.Errorf("status=%d: got %q want %q", c.status, got, c.want)
		}
	}
}
