// Package routers is a package dedicated to registering routes, and supports both
// manual route registration and automatic route registration.
package routers

import (
	"net/http"
	"time"

	"github.com/18721889353/sunshine/pkg/utils"

	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"

	"github.com/18721889353/sunshine/internal/database"
	"github.com/18721889353/sunshine/pkg/errcode"
	"github.com/18721889353/sunshine/pkg/gin/handlerfunc"
	"github.com/18721889353/sunshine/pkg/gin/middleware"
	"github.com/18721889353/sunshine/pkg/gin/middleware/metrics"
	"github.com/18721889353/sunshine/pkg/gin/prof"
	"github.com/18721889353/sunshine/pkg/gin/validator"

	"github.com/alibaba/sentinel-golang/core/circuitbreaker"
	"github.com/alibaba/sentinel-golang/core/flow"

	"github.com/18721889353/sunshine/docs"
	"github.com/18721889353/sunshine/internal/config"
)

var (
	apiV1RouterFns []func(group *gin.RouterGroup) // group router functions
	// if you have other group routes you can define them here
	// example:
	//     apiV2RouterFns []func(r *gin.RouterGroup)
)

//func customLogFunc(c *gin.Context, reqBody []byte, respBody []byte, startTime time.Time, endTime time.Time, spendTime int64) {
//	go func() {
//		// 保存到数据库
//		result := database.GetDB().WithContext(context.WithoutCancel(c.Request.Context())).Create(&model.CpDealerApiLog{
//			Type:       "接口",
//			Category:   "API",
//			IP:         c.ClientIP(),
//			Url:        c.Request.URL.String(),
//			Params:     string(reqBody),
//			Response:   string(respBody),
//			StartTime:  cast.ToString(startTime.UnixMilli()),
//			EndTime:    cast.ToString(endTime.UnixMilli()),
//			SpendTime:  cast.ToInt(spendTime),
//			DealerID:   cast.ToInt(c.GetString("uid")),
//			Active:     lo.ToPtr("golang api"),
//			CreateTime: cast.ToString(time.Now().Unix()),
//			UpdateTime: int(time.Now().Unix()),
//		})
//		if result.Error != nil {
//			// 打印错误，至少知道为什么丢了
//			logger.ErrorWithCtx(c.Request.Context(), "cp_dealer_api_log insert failed",
//				logger.String("error", result.Error.Error()))
//		}
//	}()
//}

// VerifySSO 单点登录验证函数（基于数据库 md5_token）
//
//	func VerifySSO(claims *jwt.Claims, _ string, c *gin.Context) error {
//		ctx := c.Request.Context()
//		uid := claims.UID
//		if uid == "" {
//			return errors.New("missing user id in token")
//		}
//
//		userDao := dao.NewSysAdminUserDao(
//			database.GetDB(),
//			cache.NewSysAdminUserCache(database.GetCacheType()),
//		)
//		user, err := userDao.GetByID(ctx, cast.ToUint64(uid))
//		if err != nil {
//			return err
//		}
//
//		authHeader := c.GetHeader(middleware.HeaderAuthorizationKey)
//		if len(authHeader) < 7 {
//			return errors.New("invalid authorization header")
//		}
//		currentToken := authHeader[7:]
//		// token 比对
//		if user.Md5Token != currentToken {
//			return errors.New("token已过期")
//		}
//
//		return nil
//	}

// NewRouter 创建并返回一个 gin.Engine 实例，配置完整的中间件链和路由注册。
//
// 包含以下中间件（按注册顺序）：Recovery、CORS、超时、请求ID、链路追踪、日志、
// 签名校验、XSS 防护、Metrics、限流、熔断、JWT 鉴权。
// 同时注册健康检查、性能分析、Swagger 文档等基础路由。
//
// 返回值:
//   - *gin.Engine: 配置完成的路由引擎实例。
func NewRouter() *gin.Engine {
	r := gin.New()

	r.Use(gin.Recovery())
	// panic 埋点必须在 gin.Recovery() 之后（内层）：自身 recover 并 Abort 500，
	// 否则外层 Recovery 先吞掉 panic，本中间件观察不到（指标恒 0）
	r.Use(middleware.PanicRecoveryMetrics())
	r.Use(middleware.Cors())
	cfg := config.Get()

	// 超时中间件常驻挂载（支持热更新）：每次请求读取全局超时值，0=不限制
	// if you need more fine-grained control over your routes, set the timeout in your routes, unsetting the timeout globally here.
	r.Use(middleware.Timeout(time.Second * time.Duration(cfg.HTTP.Timeout)))
	// validator
	binding.Validator = validator.Init()

	r.GET("/health", handlerfunc.CheckHealth)
	r.GET("/ping", handlerfunc.Ping)
	r.GET("/codes", handlerfunc.ListCodes)

	// pprof 性能分析路由
	// 始终注册路由（支持热更新），通过开关控制是否允许访问
	// 自动启用 IP 白名单鉴权，防止敏感信息泄露
	pprofOpts := []prof.Option{prof.WithIOWaitTime(), prof.WithAuth(config.PprofIPWhitelistGin(cfg.App.PprofIPWhiteList))}
	prof.Register(r, pprofOpts...)
	// 根据配置设置初始开关状态
	prof.SetPprofEnabled(cfg.App.EnableHTTPProfile)

	if cfg.App.Env != "prod" {
		r.GET("/config", gin.WrapF(errcode.ShowConfig([]byte(config.Show()))))
		// register swagger routes, generate code via swag init
		docs.SwaggerInfo.BasePath = ""
		// access path /swagger/index.html
		r.GET("/swagger/*any", ginSwagger.WrapHandler(swaggerFiles.Handler))
	}

	// request id middleware
	r.Use(middleware.RequestID(middleware.WithSnow(database.GetSnowNode())))

	// trace middleware（必须在 Logging 之前注册，这样 Logging 才能获取到 trace_id）
	if cfg.App.EnableTrace {
		r.Use(middleware.Tracing(cfg.App.Name))
		//r.Use(otelgin.Middleware(cfg.App.Name))
	}

	// logger middleware, to print simple messages, replace middleware.Logging with middleware.SimpleLog
	r.Use(middleware.Logging(
		middleware.WithMaxLen(cfg.Logger.MaxLen),
		middleware.WithLogFrom(cfg.App.Name+"_"+utils.GetLocalIP()),
		middleware.WithIgnoreRoutes("/metrics"), // ignore path
	))

	// APILogMiddleware 必须在 RequestID/Tracing/Logging 之后注册
	// 这样 customLogFunc 捕获的 context 才包含 request_id、trace_id、caller_func
	//r.Use(middleware.APILogMiddleware(middleware.WithAPILogFunc(customLogFunc)))

	// 签名中间件常驻挂载（支持热更新）：开关由 SetSignEnabled 运行时控制
	// /metrics 是监控基础设施端点（Prometheus 抓取），不携带业务签名——
	// 必须免检，否则指标抓取被签名中间件拦截（GET 请求无 body 直接 400）。
	// /health 在下方 Use 之前注册天然免检，/metrics 由 metrics.Metrics() 在 Use 之后
	// 注册，故需显式加入白名单。
	// /metrics 无条件免检：enabled=false 时 /metrics 路由不存在（metrics.Metrics 未注册），
	// 无条件免检让请求返回 404（资源不存在），而非被签名中间件误拦成 400（签名错误）。
	ignoreURLs := make([]string, 0, len(cfg.Sign.IgnoreUrls.HTTP)+1)
	ignoreURLs = append(ignoreURLs, cfg.Sign.IgnoreUrls.HTTP...)
	ignoreURLs = append(ignoreURLs, "/metrics")
	r.Use(
		middleware.VerifySignatureMiddleware(
			middleware.WithSignKey(cfg.Sign.SignKey),
			middleware.WithIgnoreURL(ignoreURLs...),
			middleware.WithSignExpiredTime(time.Duration(cfg.Sign.SignExpiredTime)*time.Second),
		),
	)
	// 根据配置设置初始开关状态
	middleware.SetSignEnabled(cfg.App.OpenSign)
	// 将XSSMiddleware添加为全局中间件（支持热更新）
	r.Use(middleware.XSSCrossMiddleware())
	// 根据配置设置初始开关状态
	middleware.SetXSSEnabled(cfg.App.OpenXSS)
	// metrics middleware
	if cfg.Metrics.Enabled {
		r.Use(metrics.Metrics(r,
			//metrics.WithMetricsPath("/metrics"),                // default is /metrics
			metrics.WithIgnoreStatusCodes(http.StatusNotFound), // ignore 404 status codes
		))
	}

	// Sentinel combined middleware: rate limiting + circuit breaker
	// IMPORTANT: Both SentinelGin.SentinelMiddleware and CircuitBreaker call sentinel.Entry()
	// internally. Using them as separate middlewares would create 2 entries per request,
	// doubling all traffic statistics and making rate limiting effectively 2x stricter.
	// Therefore, we always pass both flow and breaker rules to a single SentinelMiddleware.
	// 常驻装配（支持热更新）：开关由 SetSentinelLimitEnabled/SetSentinelBreakerEnabled 运行时控制，
	// 对应开关为 false 时不传该类规则，请求时开关关闭则跳过 Entry
	{
		var sentinelRules []*flow.Rule
		if cfg.App.EnableLimit {
			for _, r := range cfg.Sentinel.LimitRules {
				sentinelRules = append(sentinelRules, &flow.Rule{
					Resource:               r.Resource,
					TokenCalculateStrategy: middleware.ParseTokenCalculateStrategy(r.TokenCalculateStrategy),
					ControlBehavior:        middleware.ParseControlBehavior(r.ControlBehavior),
					Threshold:              r.Threshold,
					StatIntervalInMs:       uint32(r.StatIntervalInMs),
				})
			}
		}

		var breakerRules []*circuitbreaker.Rule
		if cfg.App.EnableCircuitBreaker {
			for _, r := range cfg.Sentinel.BreakerRules {
				breakerRules = append(breakerRules, &circuitbreaker.Rule{
					Resource:         r.Resource,
					Strategy:         middleware.ParseBreakerStrategy(r.Strategy),
					RetryTimeoutMs:   uint32(r.RetryTimeoutMs),
					MinRequestAmount: uint64(r.MinRequestAmount),
					StatIntervalMs:   uint32(r.StatIntervalMs),
					Threshold:        r.Threshold,
				})
			}
		}

		// 需要构建一个 opts 切片，避免 WithSentinelFlowRules 覆盖默认值
		// 当 EnableLimit=false 时，sentinelRules 为空，WithSentinelFlowRules 不会覆盖
		// 同理 EnableCircuitBreaker=false 时，WithSentinelCircuitBreakerRules 也不会覆盖
		r.Use(
			middleware.SentinelMiddleware(
				middleware.WithSentinelResourceExtractor(func(c *gin.Context) string {
					return c.FullPath()
				}),
				middleware.WithSentinelFlowRules(sentinelRules),
				middleware.WithSentinelCircuitBreakerRules(breakerRules),
			),
		)
	}
	// 根据配置设置初始开关状态
	middleware.SetSentinelLimitEnabled(cfg.App.EnableLimit)
	middleware.SetSentinelBreakerEnabled(cfg.App.EnableCircuitBreaker)

	// JWT 中间件常驻挂载（支持热更新）：开关由 SetJwtAuthEnabled 运行时控制
	//全局权限验证
	r.Use(
		middleware.Auth(
			middleware.WithSwitchHTTPCode(),
			middleware.WithJwtIgnoreMethods(cfg.Jwt.IgnoreMethods.HTTP...),
			middleware.WithJwtManager(config.JwtManager()),
			//middleware.WithVerify(VerifySSO),
		),
	)
	// 根据配置设置初始开关状态
	middleware.SetJwtAuthEnabled(cfg.App.OpenJwt)

	// register routers, middleware support
	registerRouters(r, "/api/v1", apiV1RouterFns)
	// if you have other group routes you can add them here
	// example:
	//    registerRouters(r, "/api/v2", apiV2RouteFns, middleware.Auth())

	return r
}

// registerRouters 在指定分组路径下注册路由函数集合。
//
// 参数:
//   - r: gin 路由引擎实例。
//   - groupPath: 路由分组路径，如 "/api/v1"。
//   - routerFns: 路由注册函数列表，每个函数接收一个 *gin.RouterGroup。
//   - middlewares: 可选，应用于该分组的中间件函数列表。
func registerRouters(r *gin.Engine, groupPath string, routerFns []func(*gin.RouterGroup), middlewares ...gin.HandlerFunc) {
	group := r.Group(groupPath, middlewares...)
	for _, fn := range routerFns {
		fn(group)
	}
}
