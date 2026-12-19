// Package middleware — 会话型 JWT 认证中间件。
//
// 与通用 Auth 不同，SessionAuth 专用于 PHP 兼容的会话型 token 契约：
//   - token 的 data 只有 {sid}，身份信息不在 JWT 里，而在服务端 session 中；
//   - 验证必须查 session 并比对 token_hash，因此必须拿到完整 token 原文；
//   - 通用 Auth 会先用 jwt.Manager.ParseToken 验签，无法接管不同契约的 token，
//     故这里提供独立中间件，直接调用 jwt.SessionVerifier.Verify。
//
// 设计目标：框架层提供通用能力，应用侧只需构造 Verifier 并提供 SessionStore 适配器。
package middleware

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/spf13/cast"

	"github.com/18721889353/sunshine/pkg/jwt"
	"github.com/18721889353/sunshine/pkg/logger"
)

// SessionAuth 创建会话型 JWT 认证中间件。
//
// verifier 由应用侧用 jwt.NewSessionVerifier 构造（注入密钥、端点、aud、iss、SessionStore）。
// 复用通用 Auth 的热更新开关（jwtAuthEnabled）与全局忽略列表（globalJwtIgnoreMethods），
// 因此应用侧可继续用 SetJwtAuthEnabled / SetJwtIgnoreMethods 做运行时控制，无需额外接线。
//
// 验证流程：
//  1. ignoreAll / 热更新开关 / 忽略 URL → 直接放行
//  2. 从 Authorization 头取 Bearer token（严格前缀校验，不打印 token 原文）
//  3. verifier.Verify(token) → 返回 session identity（已验签+查 session+比对 token_hash）
//  4. 从 identity 按 uidFields 提取 uid 注入 gin.Context；空 uid 视为无效凭证拒绝
//  5. 失败统一 401（或业务码，取决于 WithSwitchHTTPCode）
//
// 注意：verifier 为 nil 时不会 panic，而是记录 warn 并拒绝请求（fail closed）。
func SessionAuth(verifier *jwt.SessionVerifier, opts ...JwtOption) gin.HandlerFunc {
	o := defaultJwtOptions()
	o.apply(opts...)
	// 初始化开关为启用状态（调用方可随后通过 SetJwtAuthEnabled 覆盖）
	jwtAuthEnabled.Store(true)

	return func(c *gin.Context) {
		// 热更新开关检查
		if !jwtAuthEnabled.Load() {
			c.Next()
			return
		}

		// 优先判断是否全局忽略
		if o.ignoreAll {
			c.Next()
			return
		}

		// 从全局配置读取 ignoreMethods（支持热更新）
		ignoreMethods := o.ignoreMethods
		if globalMethods := globalJwtIgnoreMethods.Load(); globalMethods != nil {
			ignoreMethods = *globalMethods
		}
		if _, ok := ignoreMethods[c.Request.URL.Path]; ok {
			c.Next()
			return
		}

		// 未注入 verifier（如 config 初始化失败）：拒绝而非 panic
		if verifier == nil {
			logger.WarnWithCtx(c.Request.Context(), "session jwt verifier not injected",
				logger.String("method", c.Request.Method),
				logger.String("url", c.Request.URL.String()))
			responseUnauthorized(c, o.isSwitchHTTPCode)
			c.Abort()
			return
		}

		authorization := c.GetHeader(HeaderAuthorizationKey)
		if !strings.HasPrefix(authorization, "Bearer ") {
			logger.WarnWithCtx(c.Request.Context(), "session auth: authorization is illegal",
				logger.String("method", c.Request.Method),
				logger.String("url", c.Request.URL.String()))
			responseUnauthorized(c, o.isSwitchHTTPCode)
			c.Abort()
			return
		}
		token := strings.TrimSpace(authorization[len("Bearer "):])
		if token == "" {
			responseUnauthorized(c, o.isSwitchHTTPCode)
			c.Abort()
			return
		}

		identity, err := verifier.Verify(token)
		if err != nil {
			logger.WarnWithCtx(c.Request.Context(), "session jwt verify error",
				logger.String("method", c.Request.Method),
				logger.String("url", c.Request.URL.String()),
				logger.Err(err))
			responseUnauthorized(c, o.isSwitchHTTPCode)
			c.Abort()
			return
		}

		uid := extractUIDFromIdentity(identity, o.uidFields)
		if uid == "" {
			logger.WarnWithCtx(c.Request.Context(), "session jwt identity has no uid",
				logger.String("method", c.Request.Method),
				logger.String("url", c.Request.URL.String()))
			responseUnauthorized(c, o.isSwitchHTTPCode)
			c.Abort()
			return
		}
		c.Set("uid", uid)
		// PHP 契约下 identity 只有 id；可选的 name 仅在应用侧自带时透传。
		if name, ok := identity["name"]; ok {
			c.Set("name", cast.ToString(name))
		}

		c.Next()
	}
}

// extractUIDFromIdentity 从 session identity 中按优先级提取用户 ID。
// identity 来自 JSON 反序列化，数字类型为 float64，统一用 cast 转字符串。
func extractUIDFromIdentity(identity map[string]any, uidFields []string) string {
	if len(identity) == 0 {
		return ""
	}
	for _, key := range uidFields {
		if val, ok := identity[key]; ok && val != nil {
			if str := cast.ToString(val); str != "" {
				return str
			}
		}
	}
	return ""
}
