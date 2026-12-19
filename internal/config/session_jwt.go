package config

import (
	"sync/atomic"

	"github.com/18721889353/sunshine/pkg/jwt"
)

// sessionVerifier 应用侧唯一的会话型 JWT 验证器实例。
// 由 InitSessionJwt 创建并持有，HTTP 中间件通过 SessionVerifier() 取出后注入；
// 热更新对同一实例调 Reload，注入的指针永不变，天然热更。
// 与通用 jwtManager 并存：SessionVerifier 专用于 PHP 契约的会话型 token。
var sessionVerifier atomic.Pointer[jwt.SessionVerifier]

// sessionStore 保存注入的会话存储（config 不直接 import database，避免循环引用）。
// 仅用于热更新时重建验证器参数。
var sessionStore atomic.Pointer[storeBox]

type storeBox struct{ s jwt.SessionStore }

// InitSessionJwt 按当前配置创建默认会话型 JWT 验证器并持有。
// store 由启动层注入（database.RedisSessionStore{}）；签名密钥复用 Jwt.SigningKey
// （与 PHP TOKEN_KEY_API 一致），端点/aud/iss/TTL/前缀均从 jwt.sessionContract 配置读取，
// PHP 侧调整契约时只改 yml（与签发端共用同一份配置）。
func InitSessionJwt(store jwt.SessionStore) error {
	sessionStore.Store(&storeBox{s: store})
	j := Get().Jwt
	sessionVerifier.Store(jwt.NewSessionVerifier(verifyParams(j), contractOptionsFrom(j.SessionContract)...))
	return nil
}

// SessionVerifier 返回当前持有的会话型 JWT 验证器。
// InitSessionJwt 未调用（如 OpenJwt 关闭）时返回 nil；
// 中间件已做 nil 守卫（401 拒绝），不会 panic。
func SessionVerifier() *jwt.SessionVerifier {
	return sessionVerifier.Load()
}

// reloadSessionJwt 热更新会话型验证器：同一实例 Reload，复用已注入的 Store。
func reloadSessionJwt(j Jwt) {
	v := sessionVerifier.Load()
	if v == nil {
		return
	}
	v.Reload(verifyParams(j), contractOptionsFrom(j.SessionContract)...)
}

// verifyParams 由 Jwt 配置构造会话验证参数（仅动态值；契约值走 contractOptionsFrom）。
func verifyParams(j Jwt) jwt.SessionVerifyParams {
	var store jwt.SessionStore
	if box := sessionStore.Load(); box != nil {
		store = box.s
	}
	return jwt.SessionVerifyParams{
		Key:   []byte(j.SigningKey),
		Store: store,
	}
}
