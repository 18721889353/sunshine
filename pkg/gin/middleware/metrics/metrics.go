// Package metrics is gin metrics library, collect five metrics, "uptime_total", "http_request_count_total"（含统一 result label）,
// "http_request_duration_seconds", "http_request_size_bytes", "http_response_size_bytes".
package metrics

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	pkgmetrics "github.com/18721889353/sunshine/pkg/metrics"
)

// 指标名常量：外部（守护测试/告警规则/文档）引用指标时必须用常量，
// 避免与定义处字符串双写漂移。
const (
	MetricNameUptime          = "uptime_total"
	MetricNameRequestCount    = "http_request_count_total"
	MetricNameRequestDuration = "http_request_duration_seconds"
	MetricNameRequestSize     = "http_request_size_bytes"
	MetricNameResponseSize    = "http_response_size_bytes"
)

var (
	// 统一口径：result 与全仓一致（ok/error），按 HTTP 状态码判断
	labels = []string{"status", "path", "method", "result"}

	uptime = pkgmetrics.Counter(MetricNameUptime, "HTTP service uptime, updated every minute")

	reqCount = pkgmetrics.Counter(MetricNameRequestCount, "Total number of HTTP requests made.", labels...)

	reqDuration = pkgmetrics.HistogramDefault(MetricNameRequestDuration, "HTTP request latencies in seconds.", labels...)

	reqSizeBytes = pkgmetrics.Summary(MetricNameRequestSize, "HTTP request sizes in bytes.", labels...)

	respSizeBytes = pkgmetrics.Summary(MetricNameResponseSize, "HTTP response sizes in bytes.", labels...)
)

// startUptimeCollector 启动 uptime 分钟更新协程（幂等）。
//
// 指标已在 var 定义时通过 pkgmetrics.Counter/HistogramDefault/Summary
// 自动完成双注册（Default + Fast）；这里只启动 uptime 协程。
//
// 必须用 sync.Once：Metrics() 是中间件工厂，多引擎/测试重复调用会启动
// 多个协程——uptime 是"累计分钟数"，多协程会把计数翻倍（如 2 个协程跑
// 60 分钟后 uptime=120），且协程泄漏。
var uptimeOnce sync.Once

func startUptimeCollector() {
	uptimeOnce.Do(func() {
		go recordUptime()
	})
}

// recordUptime increases service uptime per 1 minute.
func recordUptime() {
	for range time.Tick(time.Minute) {
		uptime.WithLabelValues().Inc()
	}
}

// calcRequestSize returns the size of request object.
func calcRequestSize(r *http.Request) float64 {
	size := 0
	if r.URL != nil {
		size = len(r.URL.String())
	}

	size += len(r.Method)
	size += len(r.Proto)

	for name, values := range r.Header {
		size += len(name)
		for _, value := range values {
			size += len(value)
		}
	}
	size += len(r.Host)

	// r.Form and r.MultipartForm are assumed to be included in r.URL.
	if r.ContentLength != -1 {
		size += int(r.ContentLength)
	}
	return float64(size)
}

// ------------------------------------------------------------------------------------------

// metricsHandler wrappers the standard http.Handler to gin.HandlerFunc
func metricsHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		handler := pkgmetrics.Handler()
		handler.ServeHTTP(c.Writer, c.Request)
	}
}

// Metrics returns a gin.HandlerFunc for exporting some Web metrics
func Metrics(r *gin.Engine, opts ...Option) gin.HandlerFunc {
	o := defaultOptions()
	o.apply(opts...)

	// init prometheus
	startUptimeCollector()

	r.GET(o.metricsPath, metricsHandler())

	// 纯埋点：是否装配由调用方（routers）按 metrics.enabled 决定，运行时无热更新开关
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		ok := o.isIgnoreCodeStatus(c.Writer.Status()) ||
			o.isIgnorePath(c.Request.URL.Path) ||
			o.checkIgnoreMethod(c.Request.Method)
		if ok {
			return
		}

		// no response content will return -1
		respSize := c.Writer.Size()
		if respSize < 0 {
			respSize = 0
		}

		// 可用性 SLI 口径：仅 5xx=error（系统故障）。
		// 【大厂标准】4xx（未登录401/订单不存在404/参数错400）是业务正常拒绝，
		// 系统工作正常——算进错误率会拉低可用性、制造告警疲劳，
		// 真正故障（5xx）来时反而被淹没。429限流是主动保护，也不算故障。
		// 4xx 分布仍可通过 status label 下钻观察，不丢失可观测性。
		result := resultForStatus(c.Writer.Status())

		// 高基数防护：path 必须用路由模板（如 /users/:id）而非原始路径
		// （/users/12345 会为每个 ID 创建一条 series，撑爆 Prometheus）。
		// c.Next() 之后 FullPath 已可用；无匹配路由（404）时回退固定标签。
		path := c.FullPath()
		if path == "" {
			path = "unmatched"
		}
		lvs := []string{strconv.Itoa(c.Writer.Status()), path, c.Request.Method, result}
		reqCount.WithLabelValues(lvs...).Inc()
		reqDuration.WithLabelValues(lvs...).Observe(time.Since(start).Seconds())
		reqSizeBytes.WithLabelValues(lvs...).Observe(calcRequestSize(c.Request))
		respSizeBytes.WithLabelValues(lvs...).Observe(float64(respSize))
	}
}

// resultForStatus 按可用性 SLI 口径判定请求结果：
// 仅 5xx（系统故障）= error；4xx（业务正常拒绝：未登录/订单不存在/参数错）
// 和 429（限流保护）都不算系统错误。
// status label 保留原始状态码，业务异常仍可下钻观察，不丢失可观测性。
func resultForStatus(status int) string {
	if status >= 500 {
		return "error"
	}
	return "ok"
}
