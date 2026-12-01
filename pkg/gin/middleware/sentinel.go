// Package middleware provides gin middleware for request processing, including logging,
// authentication, rate limiting, circuit breaking, and metrics collection.
//
// 本文件实现了基于阿里 Sentinel 的限流和熔断中间件，支持通过配置驱动和独立断路器两种模式。
package middleware

import (
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	sentinel "github.com/alibaba/sentinel-golang/api"
	"github.com/alibaba/sentinel-golang/core/base"
	"github.com/alibaba/sentinel-golang/core/circuitbreaker"
	"github.com/alibaba/sentinel-golang/core/flow"
	"github.com/gin-gonic/gin"

	"github.com/18721889353/sunshine/pkg/errcode"
	"github.com/18721889353/sunshine/pkg/gin/response"
	"github.com/18721889353/sunshine/pkg/logger"
	pkgmetrics "github.com/18721889353/sunshine/pkg/metrics"
)

var (
	resourceName = "default"
	sentinelOnce sync.Once
)

// sentinelLimitEnabled 控制限流检查是否生效，支持热更新
var sentinelLimitEnabled atomic.Bool

// sentinelBreakerEnabled 控制熔断检查是否生效，支持热更新
var sentinelBreakerEnabled atomic.Bool

// SetSentinelLimitEnabled 动态设置限流检查是否生效，支持 Nacos 热更新。
// enabled=false 时跳过 Sentinel Entry，请求直接放行。
func SetSentinelLimitEnabled(enabled bool) {
	sentinelLimitEnabled.Store(enabled)
}

// SetSentinelBreakerEnabled 动态设置熔断检查是否生效，支持 Nacos 热更新。
// enabled=false 时跳过 Sentinel Entry，请求直接放行。
func SetSentinelBreakerEnabled(enabled bool) {
	sentinelBreakerEnabled.Store(enabled)
}

// SentinelOptions 设置 Sentinel 选项的函数类型。
type SentinelOptions func(*sentinelOptions)

type sentinelOptions struct {
	resourceExtractor func(*gin.Context) string
	flowRules         []*flow.Rule
	breakerRules      []*circuitbreaker.Rule
	// requestFields 拦截时的入参取证扩展点（由业务方注入）。
	// 框架不假定任何请求格式，仅在【拦截发生时】调用，正常放行请求零开销。
	requestFields func(*gin.Context) []logger.Field
}

// defaultSentinelOptions 创建默认的 Sentinel 选项配置。
//
// 包含一个默认的限流规则：资源名为 "default"，直接阈值策略，
// 拒绝行为，100 QPS，统计窗口 1 秒。
func defaultSentinelOptions() *sentinelOptions {
	return &sentinelOptions{
		resourceExtractor: defaultResourceExtractor,
		flowRules: []*flow.Rule{
			{
				Resource:               resourceName,
				TokenCalculateStrategy: flow.Direct,
				ControlBehavior:        flow.Reject,
				Threshold:              100,
				StatIntervalInMs:       1000,
			},
		},
	}
}

// defaultResourceExtractor 默认资源提取函数，始终返回默认资源名。
func defaultResourceExtractor(_ *gin.Context) string {
	return resourceName
}

// WithSentinelResourceExtractor 设置资源提取器。
//
// 参数:
//   - fn: 自定义资源提取函数，根据 Gin 上下文返回 Sentinel 资源名称。
//
// 返回值:
//   - SentinelOptions: Sentinel 配置选项。
func WithSentinelResourceExtractor(fn func(*gin.Context) string) SentinelOptions {
	return func(o *sentinelOptions) {
		if fn != nil {
			o.resourceExtractor = fn
		}
	}
}

// WithSentinelRequestFields 设置「拦截入参取证」扩展点。
//
// 被限流/熔断的请求不会进入下游业务，若不记录入参，事后无法复现与排查。
// 由业务方注入提取函数（例如从密文信封取 data/sign/ts/nonce），框架只负责
// 在拦截日志中追加这些字段，不解析、不假定任何请求格式。
//
// 注意：该函数只在【拦截发生时】调用，正常放行的请求不会有额外开销。
// 提取函数应自行保证不记录明文口令、密钥、敏感 header，并限制超长内容。
func WithSentinelRequestFields(fn func(*gin.Context) []logger.Field) SentinelOptions {
	return func(o *sentinelOptions) {
		if fn != nil {
			o.requestFields = fn
		}
	}
}

// ParseTokenCalculateStrategy 解析限流策略字符串。
// 支持: direct（直接阈值）, warmUp（预热）
//
// 参数:
//   - s: 策略字符串。
//
// 返回值:
//   - flow.TokenCalculateStrategy: Sentinel 限流策略枚举。
func ParseTokenCalculateStrategy(s string) flow.TokenCalculateStrategy {
	switch s {
	case "warmUp":
		return flow.WarmUp
	default:
		return flow.Direct
	}
}

// ParseControlBehavior 解析流量效果字符串。
// 支持: reject（直接拒绝）, throttling（匀速排队）
//
// 参数:
//   - s: 效果字符串。
//
// 返回值:
//   - flow.ControlBehavior: Sentinel 流量效果枚举。
func ParseControlBehavior(s string) flow.ControlBehavior {
	switch s {
	case "throttling":
		return flow.Throttling
	default:
		return flow.Reject
	}
}

// ParseBreakerStrategy 解析熔断策略字符串。
// 支持: errorRatio（错误比例）, errorCount（错误计数）, slowRequestRatio（慢调用比例）
//
// 参数:
//   - s: 熔断策略字符串。
//
// 返回值:
//   - circuitbreaker.Strategy: Sentinel 熔断策略枚举。
func ParseBreakerStrategy(s string) circuitbreaker.Strategy {
	switch s {
	case "errorCount":
		return circuitbreaker.ErrorCount
	case "slowRequestRatio":
		return circuitbreaker.SlowRequestRatio
	default:
		return circuitbreaker.ErrorRatio
	}
}

// WithSentinelFlowRules 直接设置限流规则。
//
// 参数:
//   - rules: Sentinel 限流规则列表，每个规则包含资源名、限流策略、阈值等。
//
// 返回值:
//   - SentinelOptions: Sentinel 配置选项。
func WithSentinelFlowRules(rules []*flow.Rule) SentinelOptions {
	return func(o *sentinelOptions) {
		if len(rules) > 0 {
			o.flowRules = rules
		}
	}
}

// WithSentinelCircuitBreakerRules 直接设置熔断规则。
//
// 参数:
//   - rules: Sentinel 熔断规则列表，每个规则包含资源名、熔断策略、阈值等。
//
// 返回值:
//   - SentinelOptions: Sentinel 配置选项。
func WithSentinelCircuitBreakerRules(rules []*circuitbreaker.Rule) SentinelOptions {
	return func(o *sentinelOptions) {
		if len(rules) > 0 {
			o.breakerRules = rules
		}
	}
}

func (o *sentinelOptions) apply(opts ...SentinelOptions) {
	for _, opt := range opts {
		opt(o)
	}
}

// initSentinel 初始化 Sentinel 并加载限流和熔断规则。
//
// 使用 sync.Once 保证全局只初始化一次。每次调用都会尝试加载规则，
// 已存在的规则会被追加而非替换。
//
// 参数:
//   - flowRules: 限流规则列表，为空则跳过。
//   - breakerRules: 熔断规则列表，为空则跳过。
func initSentinel(flowRules []*flow.Rule, breakerRules []*circuitbreaker.Rule) {
	sentinelOnce.Do(func() {
		if err := sentinel.InitDefault(); err != nil {
			panic("初始化sentinel失败: " + err.Error())
		}
	})
	if len(flowRules) > 0 {
		if _, err := flow.LoadRules(flowRules); err != nil {
			panic("加载sentinel限流规则失败: " + err.Error())
		}
	}
	if len(breakerRules) > 0 {
		if _, err := circuitbreaker.LoadRules(breakerRules); err != nil {
			panic("加载sentinel熔断规则失败: " + err.Error())
		}
	}
}

// SentinelMiddleware 返回一个 Gin 中间件，提供限流和熔断保护。
//
// 初始化和加载限流及熔断规则，请求到达时通过 Sentinel Entry 检查，
// 被限流或熔断时返回 429 Too Many Requests 并终止请求链。
//
// 参数:
//   - opts: 可选，Sentinel 配置选项，如 WithSentinelFlowRules、WithSentinelCircuitBreakerRules。
//
// 返回值:
//   - gin.HandlerFunc: Gin 中间件处理函数。
func SentinelMiddleware(opts ...SentinelOptions) gin.HandlerFunc {
	o := defaultSentinelOptions()
	o.apply(opts...)

	initSentinel(o.flowRules, o.breakerRules)

	// 初始化开关为启用状态（调用方可随后通过 SetSentinelLimitEnabled/SetSentinelBreakerEnabled 覆盖）
	sentinelLimitEnabled.Store(true)
	sentinelBreakerEnabled.Store(true)

	return func(c *gin.Context) {
		// 热更新开关检查：限流与熔断均关闭时直接放行，避免无效的 Entry 开销
		if !sentinelLimitEnabled.Load() && !sentinelBreakerEnabled.Load() {
			c.Next()
			return
		}

		start := time.Now()
		resource := o.resourceExtractor(c)
		entry, blockErr := sentinel.Entry(resource,
			sentinel.WithResourceType(base.ResTypeWeb),
			sentinel.WithTrafficType(base.Inbound),
		)
		if blockErr != nil {
			// 被限流或熔断：直接拒绝（reject，不排队），避免协程堆积
			blockType := "flow"
			if blockErr.BlockType() == base.BlockTypeCircuitBreaking {
				blockType = "circuit_breaking"
				response.Output(c, http.StatusServiceUnavailable, "服务熔断中，请稍后重试")
			} else {
				response.Out(c, errcode.TooManyRequests.WithDetails("请求被限流"))
			}
			// 指标埋点：保护机制拦截计数（type=flow/circuit_breaking，result=error 进诊断）
			pkgmetrics.ObserveSentinelBlock(blockType)
			// 结构化日志：让 oncall 能从日志分辨「被限流 / 被熔断」及来源 IP，满足可观测底线
			// reason 用中文人话解释「为什么被拦」（阈值/窗口/当前值/熔断恢复），而非笼统的 block 提示
			fields := []logger.Field{
				logger.String("resource", resource),
				logger.String("block_type", blockType),
				logger.String("reason", sentinelBlockReason(blockErr)),
				logger.String("client_ip", c.ClientIP()),
				logger.String("method", c.Request.Method),
				logger.String("path", c.Request.URL.Path),
				logger.Int64("cost_ms", time.Since(start).Milliseconds()),
			}
			// 入参取证：仅拦截时调用，供事后复现被拦请求；字段由业务方注入。
			if o.requestFields != nil {
				fields = append(fields, o.requestFields(c)...)
			}
			logger.WarnWithCtx(c.Request.Context(), "sentinel block", fields...)
			c.Abort()
			return
		}

		// 【必须 defer】handler panic 时也能释放 entry（对齐 CircuitBreaker）；
		// 5xx（网关/内网故障）视为失败上报熔断，4xx 属客户端问题不计入。
		// 原实现委托 sentinel-golang 的 gin 适配器，其 entry.Exit() 从不带错误，
		// 导致 errorRatio 熔断永远统计不到失败（上游 5xx 不会触发熔断）。
		defer func() {
			if c.Writer.Status() >= http.StatusInternalServerError {
				entry.Exit(base.WithError(fmt.Errorf("upstream/server 5xx status=%d", c.Writer.Status())))
			} else {
				entry.Exit()
			}
		}()

		c.Next()
	}
}

// ========================== 断路器中间件 (Circuit Breaker) ==========================

// ErrNotAllowed 断路器拒绝请求时返回的错误。
var ErrNotAllowed = errors.New("circuitbreaker: not allowed for circuit open")

// CircuitBreakerOption 设置断路器选项的函数类型。
type CircuitBreakerOption func(*circuitBreakerOptions)

type circuitBreakerOptions struct {
	degradeHandler func(c *gin.Context)
	rules          []*circuitbreaker.Rule
	// resourceExtractor 资源名提取器（默认 resourceName="default"）。
	// 必须与规则 Resource 一致，否则规则永不匹配、熔断形同虚设。
	resourceExtractor func(*gin.Context) string
	// requestFields 拦截时的入参取证扩展点（由业务方注入），仅在拦截发生时调用。
	requestFields func(*gin.Context) []logger.Field
}

// defaultCircuitBreakerOptions 创建默认的断路器选项配置。
//
// 默认规则：错误比例策略（ErrorRatio），3 秒恢复探测，
// 最小请求数 10，10 秒统计窗口，50% 错误比例阈值。
func defaultCircuitBreakerOptions() *circuitBreakerOptions {
	return &circuitBreakerOptions{
		resourceExtractor: func(*gin.Context) string { return resourceName },
		rules: []*circuitbreaker.Rule{
			{
				Resource:         resourceName,
				Strategy:         circuitbreaker.ErrorRatio,
				RetryTimeoutMs:   3000,
				MinRequestAmount: 10,
				StatIntervalMs:   10000,
				Threshold:        0.5,
			},
		},
	}
}

func (o *circuitBreakerOptions) apply(opts ...CircuitBreakerOption) {
	for _, opt := range opts {
		opt(o)
	}
}

// WithCircuitBreakerRules 设置熔断规则。
//
// 参数:
//   - rules: Sentinel 熔断规则列表。
//
// 返回值:
//   - CircuitBreakerOption: 断路器配置选项。
func WithCircuitBreakerRules(rules []*circuitbreaker.Rule) CircuitBreakerOption {
	return func(o *circuitBreakerOptions) {
		if len(rules) > 0 {
			o.rules = rules
		}
	}
}

// WithDegradeHandler 设置熔断降级处理函数。
//
// 当断路器触发拒绝请求时，会调用此函数返回自定义响应。
//
// 参数:
//   - handler: 降级处理函数，接收 Gin 上下文。
//
// 返回值:
//   - CircuitBreakerOption: 断路器配置选项。
func WithDegradeHandler(handler func(c *gin.Context)) CircuitBreakerOption {
	return func(o *circuitBreakerOptions) {
		o.degradeHandler = handler
	}
}

// WithCircuitBreakerResourceExtractor 设置熔断资源名提取器。
// 自定义按路由/业务维度熔断时，规则 Resource 需与提取器返回值一致。
func WithCircuitBreakerResourceExtractor(fn func(*gin.Context) string) CircuitBreakerOption {
	return func(o *circuitBreakerOptions) {
		if fn != nil {
			o.resourceExtractor = fn
		}
	}
}

// WithCircuitBreakerRequestFields 设置熔断中间件的「拦截入参取证」扩展点，
// 语义与 WithSentinelRequestFields 一致，仅在拦截发生时调用。
func WithCircuitBreakerRequestFields(fn func(*gin.Context) []logger.Field) CircuitBreakerOption {
	return func(o *circuitBreakerOptions) {
		if fn != nil {
			o.requestFields = fn
		}
	}
}

// CircuitBreaker 返回一个断路器中间件，用于保护后端服务不被过载。
//
// 当错误比例超过阈值时，断路器打开并拒绝请求，支持自定义降级处理。
// 请求通过时继续执行后续 handler，完成后退出 Sentinel Entry。
//
// 参数:
//   - opts: 可选，断路器配置选项，如 WithCircuitBreakerRules、WithDegradeHandler。
//
// 返回值:
//   - gin.HandlerFunc: Gin 中间件处理函数。
func CircuitBreaker(opts ...CircuitBreakerOption) gin.HandlerFunc {
	o := defaultCircuitBreakerOptions()
	o.apply(opts...)

	initSentinel(nil, o.rules)

	return func(c *gin.Context) {
		start := time.Now()
		// 必须用 resourceExtractor（默认 "default"）与规则 Resource 对齐：
		// 若用 c.FullPath()，资源名是路由模板（404 时为 ""），
		// 与规则 Resource="default" 永不匹配 → 默认熔断规则形同虚设。
		resource := resourceName
		if o.resourceExtractor != nil {
			resource = o.resourceExtractor(c)
		}
		entry, blockErr := sentinel.Entry(resource)
		if blockErr != nil {
			pkgmetrics.ObserveSentinelBlock("circuit_breaking")
			if o.degradeHandler != nil {
				o.degradeHandler(c)
			} else {
				response.Output(c, http.StatusServiceUnavailable, "circuit breaker triggered")
			}
			// 结构化日志：记录熔断拦截，便于区分「被熔断器拒绝」与下游真实故障
			fields := []logger.Field{
				logger.String("resource", resource),
				logger.String("block_type", "circuit_breaking"),
				logger.String("reason", sentinelBlockReason(blockErr)),
				logger.String("client_ip", c.ClientIP()),
				logger.String("method", c.Request.Method),
				logger.String("path", c.Request.URL.Path),
				logger.Int64("cost_ms", time.Since(start).Milliseconds()),
			}
			if o.requestFields != nil {
				fields = append(fields, o.requestFields(c)...)
			}
			logger.WarnWithCtx(c.Request.Context(), "sentinel circuit breaker block", fields...)
			c.Abort()
			return
		}

		// 【必须 defer】c.Next() 内 handler panic 时（Recovery 在外层恢复），
		// 非 defer 的 entry.Exit 会被跳过 → entry 泄漏、熔断统计失真。
		// 用 defer 闭包在退出时读 status，保证 panic/正常路径都释放。
		defer func() {
			// 5xx（下游故障）视为失败上报熔断；4xx 不计入，避免误伤健康下游。
			if c.Writer.Status() >= http.StatusInternalServerError {
				entry.Exit(base.WithError(fmt.Errorf("circuit breaker: 5xx status=%d", c.Writer.Status())))
			} else {
				entry.Exit()
			}
		}()

		c.Next()
	}
}

// ReloadFlowRules 动态重载限流规则（无需重启）。
// Sentinel 的 flow.LoadRules 支持全量替换，新规则立即生效。
//
// 参数:
//   - rules: 新的限流规则列表，为空则跳过。
//
// 返回值:
//   - error: 重载过程中的错误。
func ReloadFlowRules(rules []*flow.Rule) error {
	if len(rules) == 0 {
		return nil
	}
	_, err := flow.LoadRules(rules)
	return err
}

// ReloadBreakerRules 动态重载熔断规则（无需重启）。
// Sentinel 的 circuitbreaker.LoadRules 支持全量替换，新规则立即生效。
//
// 参数:
//   - rules: 新的熔断规则列表，为空则跳过。
//
// 返回值:
//   - error: 重载过程中的错误。
func ReloadBreakerRules(rules []*circuitbreaker.Rule) error {
	if len(rules) == 0 {
		return nil
	}
	_, err := circuitbreaker.LoadRules(rules)
	return err
}

// sentinelBlockReason 把 Sentinel 的 BlockError 转成中文人话异常描述，说明「为什么被拦」
// （阈值 / 统计窗口 / 当前触发值 / 熔断恢复时长），而非笼统的 block 提示。
// 这样 oncall 不用翻配置就能定位：是哪个接口、超了多少被限流，或熔断器为何开启、多久恢复。
func sentinelBlockReason(blockErr *base.BlockError) string {
	if blockErr == nil {
		return "未知拦截"
	}
	switch blockErr.BlockType() {
	case base.BlockTypeFlow:
		if rule, ok := blockErr.TriggeredRule().(*flow.Rule); ok && rule != nil {
			return fmt.Sprintf(
				"触发限流：接口 %s 在 %dms 统计窗口内已通过 %v 次，达到阈值 %.0f，直接拒绝（reject，不排队）",
				rule.Resource, rule.StatIntervalInMs, blockErr.TriggeredValue(), rule.Threshold)
		}
		return fmt.Sprintf("触发限流：当前值 %v 已达阈值，直接拒绝", blockErr.TriggeredValue())
	case base.BlockTypeCircuitBreaking:
		if rule, ok := blockErr.TriggeredRule().(*circuitbreaker.Rule); ok && rule != nil {
			return fmt.Sprintf(
				"触发熔断：接口 %s 熔断器已开启（%s 策略，%dms 窗口内错误率超阈值 %.2f，最小请求量 %d），熔断 %dms 后半开探测恢复",
				rule.Resource, rule.Strategy.String(), rule.StatIntervalMs, rule.Threshold, rule.MinRequestAmount, rule.RetryTimeoutMs)
		}
		return "触发熔断：熔断器已开启，稍后重试"
	default:
		return fmt.Sprintf("被 Sentinel 拦截（%s）：%s", blockErr.BlockType().String(), blockErr.BlockMsg())
	}
}
