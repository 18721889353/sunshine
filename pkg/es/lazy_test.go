package es

import (
	"testing"

	pkgmetrics "github.com/18721889353/sunshine/pkg/metrics"
)

// TestESLazyRegistration 验证惰性注册机制：
// getESConnected 返回非nil（首次调用会创建+注册），且注册后指标可被 Gather。
// 关键保证：es_connected 不再在包初始化时注册零值样本——未配置 ES 时
// 诊断引擎不会误报"ES掉0"（真实群消息踩坑）。
func TestESLazyRegistration(t *testing.T) {
	g := getESConnected()
	if g == nil {
		t.Fatal("getESConnected 应返回非nil GaugeVec")
	}
	if !pkgmetrics.Default().HasMetric("es_connected") {
		t.Error("首次观测后 es_connected 应已注册")
	}
	// 惰性机制：esConnectedOnce 保证只创建一次（重复调用返回同一实例）
	if g != getESConnected() {
		t.Error("重复调用应返回同一实例")
	}
}
