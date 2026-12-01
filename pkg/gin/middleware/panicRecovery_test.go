package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestPanicRecoveryMetrics_Aborts500 验证中间件观测 panic 后自行兜底返回 500。
// 注意：本中间件现在自己 Abort 500（不再 re-panic），所以即使没有外层
// gin.Recovery() 也能工作——原实现 re-panic 依赖外层 Recovery，
// 且注册在 Recovery 之前时 recover() 拿到 nil，指标恒 0。
func TestPanicRecoveryMetrics_Aborts500(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(PanicRecoveryMetrics())
	r.Use(gin.Recovery())
	r.GET("/panic", func(c *gin.Context) { panic("boom") })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/panic", nil)
	r.ServeHTTP(w, req) // 不应 panic 到测试：中间件自行 recover 并兜底 500

	if w.Code != http.StatusInternalServerError {
		t.Errorf("中间件应兜底返回 500, got %d", w.Code)
	}
}

// TestPanicRecoveryMetrics_NoOuterRecovery 无外层 Recovery 时也必须返回 500
// （自兜底，不依赖外层吞 panic）。
func TestPanicRecoveryMetrics_NoOuterRecovery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(PanicRecoveryMetrics())
	r.GET("/panic", func(c *gin.Context) { panic("boom-no-recovery") })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/panic", nil)
	r.ServeHTTP(w, req) // 不应 panic 到测试

	if w.Code != http.StatusInternalServerError {
		t.Errorf("自兜底应返回 500, got %d", w.Code)
	}
}
