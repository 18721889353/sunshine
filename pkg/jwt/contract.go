// Package jwt — PHP 兼容契约（双向互通）。
//
// 本文件实现与 coupon_platform_api（PHP/EasySwoole Jwt）新契约完全对齐的
// 会话型 token 签发与验证，使得：
//   - Go 签发的 token 能被 PHP 的 ApiTokenClaims::decode + ApiTokenSession::read 接受；
//   - PHP 签发的 token 能被 Go 的 SessionVerifier 接受。
//
// 【契约来源】PHP App/Utils/Common/Token.php::encodeJWT 与 ApiTokenSession.php::issue：
//   - payload 严格 9 字段且有序：exp, sub, nbf, aud, iat, jti, iss, status, data
//   - aud 为字符串（非数组）；status 恒为 1（EasySwoole STATUS_OK）
//   - sub = endpoint 数字（API=10）；jti = 32 位小写 hex
//   - data = {sid}（有状态会话），sid = 32 位小写 hex
//   - session key = <prefix>:<aud>:session:<sid>，value = {identity, token_hash:sha256(token)}
//   - token_hash 让服务端可主动吊销（删 session 即登出）
//
// 【为什么用 MapClaims】golang-jwt 的 RegisteredClaims.Audience 序列化为 JSON 数组，
// 而 PHP 期望 aud 是字符串；MapClaims 直接序列化 map，可保证 aud 为原生字符串。
// 同时 MapClaims 让我们精确控制字段数量与顺序，匹配 PHP 的 count(payload)===9 校验。
//
// 【依赖倒置】SessionStore 是接口，框架不依赖具体 Redis 实现；
// 应用侧（fuliApiGo）只需提供一个适配器把 goredis 客户端接入即可。
package jwt

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	v5 "github.com/golang-jwt/jwt/v5"
)

var (
	// ErrSessionNotFound session 不存在（已吊销/未写入/过期）。
	ErrSessionNotFound = errors.New("jwt session not found")
	// ErrSessionHashMismatch session 中 token_hash 与当前 token 不符（凭证被替换）。
	ErrSessionHashMismatch = errors.New("jwt session token hash mismatch")
	// ErrInvalidContractClaims payload 不符合 PHP 契约（字段数/类型/取值）。
	ErrInvalidContractClaims = errors.New("jwt payload violates PHP session contract")
	// ErrSessionStoreRequired 会话型 token 必须有 SessionStore：可吊销是契约核心安全属性，
	// 无 Store 意味着无法校验 session token_hash，等于关闭了服务端吊销能力。
	ErrSessionStoreRequired = errors.New("jwt session store is required")
)

// SessionStore 会话存储抽象，与 PHP ApiTokenSession 的 Redis 协议对应。
// 应用侧用 Redis 实现；测试可用内存实现。
type SessionStore interface {
	// SetSession 写入会话，key 由 sessionKey 生成，value 为 {identity,token_hash} JSON，ttl 为过期时间。
	SetSession(key, value string, ttl time.Duration) error
	// GetSession 读取会话原始 JSON；不存在时返回 ErrSessionNotFound。
	GetSession(key string) (string, error)
}

// PHP 契约默认值（与 coupon_platform_api 对齐）。
//
// 这些常量只是 DefaultContractConfig 的取值来源，不再是唯一契约来源：
// 应用侧通过 WithContract* 覆盖，PHP 调整契约时改配置即可，无需改本框架代码。
const (
	// ContractEndpointAPI 是 Common::ENDPOINT_API 的取值，对应 PHP 的 ENDPOINT_API。
	ContractEndpointAPI = 10
	// ContractAudienceAPI 是 ApiTokenSession::audience(ENDPOINT_API) 的返回值。
	ContractAudienceAPI = "coupon:dealer-api"
	// ContractIssuer 是 EasySwoole JWT 固定签发者。
	ContractIssuer = "jsrx_st"
	// ContractTokenTTL 是 PHP ApiTokenSession::issue 的 token 有效期（3 天）。
	ContractTokenTTL = 72 * time.Hour
	// ContractSessionTTL 是 PHP REDIS_TIME_API_TOKEN_DEALER 的 session 有效期（7200 秒）。
	ContractSessionTTL = 7200 * time.Second
	// ContractKeyPrefix 是 Common::REDIS_KEY_PREFIX。
	ContractKeyPrefix = "jsrx_cp"
)

// ContractConfig 是与 PHP 对齐的会话契约配置。
// 签发与验证两侧共用同一份配置，避免"签发端改了、验证端没改"的不一致。
type ContractConfig struct {
	Endpoint   int           // sub 取值（防止跨端点 token 混用）
	Audience   string        // aud（字符串，非数组）
	Issuer     string        // iss
	TokenTTL   time.Duration // token 有效期
	SessionTTL time.Duration // session 在 Redis 的 TTL
	KeyPrefix  string        // session key 前缀
}

// DefaultContractConfig 返回与当前 PHP 契约一致的默认配置。
func DefaultContractConfig() ContractConfig {
	return ContractConfig{
		Endpoint:   ContractEndpointAPI,
		Audience:   ContractAudienceAPI,
		Issuer:     ContractIssuer,
		TokenTTL:   ContractTokenTTL,
		SessionTTL: ContractSessionTTL,
		KeyPrefix:  ContractKeyPrefix,
	}
}

// ContractOption 契约配置函数式选项。
// 用法：IssueSessionToken(p, WithContractEndpoint(10), WithContractAudience("..."))。
type ContractOption func(*ContractConfig)

// WithContractEndpoint 覆盖端点编号（sub）。
func WithContractEndpoint(v int) ContractOption {
	return func(c *ContractConfig) { c.Endpoint = v }
}

// WithContractAudience 覆盖 audience（aud）。
func WithContractAudience(v string) ContractOption {
	return func(c *ContractConfig) { c.Audience = v }
}

// WithContractIssuer 覆盖签发者（iss）。
func WithContractIssuer(v string) ContractOption {
	return func(c *ContractConfig) { c.Issuer = v }
}

// WithContractTokenTTL 覆盖 token 有效期。
func WithContractTokenTTL(v time.Duration) ContractOption {
	return func(c *ContractConfig) { c.TokenTTL = v }
}

// WithContractSessionTTL 覆盖 session Redis TTL。
func WithContractSessionTTL(v time.Duration) ContractOption {
	return func(c *ContractConfig) { c.SessionTTL = v }
}

// WithContractKeyPrefix 覆盖 session key 前缀。
func WithContractKeyPrefix(v string) ContractOption {
	return func(c *ContractConfig) { c.KeyPrefix = v }
}

// applyContractOptions 以默认契约为基础依次应用选项，nil 选项安全跳过。
func applyContractOptions(opts ...ContractOption) ContractConfig {
	c := DefaultContractConfig()
	for _, o := range opts {
		if o != nil {
			o(&c)
		}
	}
	return c
}

// SessionIssueParams 签发会话型 token 的动态参数（每次调用可能不同）。
// 契约值（端点/aud/iss/TTL/前缀）通过 WithContract* 选项注入，不放在此结构体中。
type SessionIssueParams struct {
	Key      []byte         // HMAC 签名密钥（与 PHP TOKEN_KEY_* 一致）
	Identity map[string]any // 身份数据，写入 session（不进 JWT）
	Store    SessionStore   // 会话存储；nil 时只签 token 不写 session
	Now      time.Time      // 签发时刻；零值用 time.Now()
}

// SessionVerifyParams 验证会话型 token 的动态参数。
// 期望的契约值通过 WithContract* 选项注入。
type SessionVerifyParams struct {
	Key   []byte       // HMAC 签名密钥
	Store SessionStore // 会话存储；nil 时只验 JWT 不查 session
	Now   time.Time    // 当前时刻；零值用 time.Now()
}

// sessionKey 生成与 PHP ApiTokenSession::key 一致的 Redis key。
// 前缀与 audience 均来自配置，不再有 endpoint→aud 的硬编码映射。
func sessionKey(cfg ContractConfig, sid string) string {
	return fmt.Sprintf("%s:%s:session:%s", cfg.KeyPrefix, cfg.Audience, sid)
}

// IssueSessionToken 按 PHP 契约签发 token，并可选写入 session。
// 不传选项时使用 DefaultContractConfig（当前 PHP 契约）；PHP 调整契约时应用侧传 WithContract*。
func IssueSessionToken(p SessionIssueParams, opts ...ContractOption) (string, error) {
	if len(p.Key) == 0 {
		return "", ErrSigningKeyNotConfigured
	}
	cfg := applyContractOptions(opts...)
	now := p.Now
	if now.IsZero() {
		now = time.Now()
	}
	sid, err := randomHex(16) // 32 位小写 hex
	if err != nil {
		return "", err
	}
	jti, err := randomHex(16)
	if err != nil {
		return "", err
	}
	payload := v5.MapClaims{
		"exp":    now.Add(cfg.TokenTTL).Unix(),
		"sub":    cfg.Endpoint,
		"nbf":    now.Unix(),
		"aud":    cfg.Audience, // 字符串，非数组
		"iat":    now.Unix(),
		"jti":    jti,
		"iss":    cfg.Issuer,
		"status": 1,
		"data":   map[string]any{"sid": sid},
	}
	token := v5.NewWithClaims(v5.SigningMethodHS256, payload)
	tokenString, err := token.SignedString(p.Key)
	if err != nil {
		return "", err
	}
	if p.Store != nil {
		val, err := json.Marshal(map[string]any{
			"identity":   p.Identity,
			"token_hash": sha256HexString(tokenString),
		})
		if err != nil {
			return "", err
		}
		key := sessionKey(cfg, sid)
		if err := p.Store.SetSession(key, string(val), cfg.SessionTTL); err != nil {
			return "", fmt.Errorf("write session: %w", err)
		}
	}
	return tokenString, nil
}

// verifierState 是不可变快照：动态参数 + 契约配置一起原子替换，避免两处配置错配。
type verifierState struct {
	p   SessionVerifyParams
	cfg ContractConfig
}

// SessionVerifier 会话型 token 验证器。
// 配置经 atomic.Pointer 持有：应用侧可 Reload 热更签名密钥/端点而不换实例指针，
// 注入到中间件的引用始终有效（与 jwt.Manager 的 Reload 语义一致）。
type SessionVerifier struct {
	state atomic.Pointer[verifierState]
}

// NewSessionVerifier 创建验证器。不传选项时使用 DefaultContractConfig。
func NewSessionVerifier(p SessionVerifyParams, opts ...ContractOption) *SessionVerifier {
	v := &SessionVerifier{}
	v.state.Store(&verifierState{p: p, cfg: applyContractOptions(opts...)})
	return v
}

// Reload 热更新验证配置（密钥、Store）与契约配置（端点/aud/iss/前缀）。
// 注入到中间件的实例指针无需改变，下一次 Verify 即使用新配置。
func (v *SessionVerifier) Reload(p SessionVerifyParams, opts ...ContractOption) {
	v.state.Store(&verifierState{p: p, cfg: applyContractOptions(opts...)})
}

// Verify 严格验证 PHP 契约 token，返回 session 中的 identity。
func (v *SessionVerifier) Verify(tokenString string) (map[string]any, error) {
	s := *v.state.Load()
	p, cfg := s.p, s.cfg
	if len(p.Key) == 0 {
		return nil, ErrSigningKeyNotConfigured
	}
	now := p.Now
	if now.IsZero() {
		now = time.Now()
	}

	// 1) 签名 + 基本格式（HS256 白名单，防 alg 混淆）。
	// 关闭库内默认时间校验：时间完全由下方基于 p.Now 的契约逻辑判定，
	// 避免库用真实 time.Now() 与调用方注入的 Now 双重校验产生不一致。
	token, err := v5.Parse(tokenString, func(t *v5.Token) (any, error) {
		if t.Method.Alg() != v5.SigningMethodHS256.Alg() {
			return nil, fmt.Errorf("unexpected alg %s", t.Method.Alg())
		}
		return p.Key, nil
	}, v5.WithoutClaimsValidation())
	if err != nil {
		return nil, err
	}
	claims, ok := token.Claims.(v5.MapClaims)
	if !ok || !token.Valid {
		return nil, ErrInvalidContractClaims
	}

	// 2) 严格契约校验：恰好 9 字段 + 各字段取值
	if len(claims) != 9 {
		return nil, fmt.Errorf("%w: field count %d != 9", ErrInvalidContractClaims, len(claims))
	}
	if getInt(claims["status"]) != 1 {
		return nil, fmt.Errorf("%w: status != 1", ErrInvalidContractClaims)
	}
	if getInt(claims["sub"]) != cfg.Endpoint {
		return nil, fmt.Errorf("%w: sub mismatch", ErrInvalidContractClaims)
	}
	if asString(claims["aud"]) != cfg.Audience {
		return nil, fmt.Errorf("%w: aud mismatch", ErrInvalidContractClaims)
	}
	if asString(claims["iss"]) != cfg.Issuer {
		return nil, fmt.Errorf("%w: iss mismatch", ErrInvalidContractClaims)
	}
	jti := asString(claims["jti"])
	if !is32LowerHex(jti) {
		return nil, fmt.Errorf("%w: jti not 32 hex", ErrInvalidContractClaims)
	}
	iat, nbf, exp := getInt64(claims["iat"]), getInt64(claims["nbf"]), getInt64(claims["exp"])
	nowUnix := now.Unix()
	if iat <= 0 || nbf <= 0 || exp <= 0 || iat > nowUnix || nbf > nowUnix || exp <= max(iat, nbf) {
		return nil, fmt.Errorf("%w: time claims invalid", ErrInvalidContractClaims)
	}
	if nowUnix > exp {
		return nil, v5.ErrTokenExpired
	}
	data, ok := claims["data"].(map[string]any)
	if !ok || len(data) != 1 {
		return nil, fmt.Errorf("%w: data must be {sid}", ErrInvalidContractClaims)
	}
	sid := asString(data["sid"])
	if !is32LowerHex(sid) {
		return nil, fmt.Errorf("%w: sid not 32 hex", ErrInvalidContractClaims)
	}

	// 3) 会话校验：查 session + token_hash 比对（可吊销）
	// 会话型 token 强依赖 session：无 Store 时拒绝，避免静默退化为"只验 JWT、不可吊销"，
	// 那会重蹈 PHP→Go 单向越权的覆辙（见历史评审）。
	if p.Store == nil {
		return nil, ErrSessionStoreRequired
	}
	key := sessionKey(cfg, sid)
	raw, err := p.Store.GetSession(key)
	if err != nil {
		return nil, err
	}
	var sess struct {
		Identity  map[string]any `json:"identity"`
		TokenHash string         `json:"token_hash"`
	}
	if err := json.Unmarshal([]byte(raw), &sess); err != nil {
		return nil, ErrInvalidContractClaims
	}
	if !hmac.Equal([]byte(sess.TokenHash), []byte(sha256HexString(tokenString))) {
		return nil, ErrSessionHashMismatch
	}
	return sess.Identity, nil
}

// ---- helpers ----

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func sha256HexString(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func is32LowerHex(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func getInt(v any) int {
	return int(getInt64(v))
}

func getInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0
		}
		return i
	case int:
		return int64(n)
	case int64:
		return n
	}
	return 0
}
