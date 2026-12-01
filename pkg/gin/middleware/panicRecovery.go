package middleware

import (
	"runtime/debug"

	"github.com/gin-gonic/gin"

	"github.com/18721889353/sunshine/pkg/logger"
	pkgmetrics "github.com/18721889353/sunshine/pkg/metrics"
)

// PanicRecoveryMetrics 记录 gin 请求链路中的 panic（指标 + 日志），自身兜底 500。
//
// 注册在 gin.Recovery() 【之后】（内层）——自身 recover 并 Abort 返回 500，
// 不再 re-panic 给外层。若注册在 Recovery 之前，内层 Recovery 会先吞掉 panic，
// 本中间件 recover() 得到 nil，ObservePanic 永不执行（指标恒 0 静默失效）。
//
// panic 是最严重的系统故障：进程没挂但请求失败——必须【同时】有日志（定位根因）
// 和指标（可见性）。吞掉 panic 却不打日志会导致事故无法排查（曾踩此坑）。
func PanicRecoveryMetrics() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if r := recover(); r != nil {
				pkgmetrics.ObservePanic("gin-http")
				// 【必须打日志】panic 根因只能靠堆栈定位——吞掉 panic 却不记录
				// 等于事故现场被抹掉。不 re-panic（避免外层 Recovery 重复记录），
				// 但日志必须留全：panic 值 + 完整堆栈。
				logger.ErrorWithCtx(c.Request.Context(), "gin handler panic recovered",
					logger.Any("panic", r),
					logger.String("stack", string(debug.Stack())),
					logger.String("path", c.FullPath()),
				)
				// 不 re-panic：外层可能没有 Recovery（如独立测试）。自己兜底 500。
				if !c.Writer.Written() {
					c.AbortWithStatus(500)
				}
			}
		}()
		c.Next()
	}
}
