package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/18721889353/sunshine/pkg/jwt"
)

// contractSessionStore 内存版 SessionStore，供中间件契约测试使用。
type contractSessionStore struct {
	sessions map[string]string
}

func (s *contractSessionStore) SetSession(key, value string, ttl time.Duration) error {
	s.sessions[key] = value
	return nil
}
func (s *contractSessionStore) GetSession(key string) (string, error) {
	v, ok := s.sessions[key]
	if !ok {
		return "", jwt.ErrSessionNotFound
	}
	return v, nil
}

const (
	contractTestKey      = "k"
	contractTestAudience = "coupon:dealer-api"
	contractTestIssuer   = "jsrx_st"
	contractTestEndpoint = 10
	contractTestNow      = 1797670134
)

// contractTestOpts 测试用契约选项（默认 aud/iss/endpoint + 1h TTL，避免 3 天有效期干扰时间断言）。
func contractTestOpts() []jwt.ContractOption {
	return []jwt.ContractOption{
		jwt.WithContractEndpoint(contractTestEndpoint),
		jwt.WithContractAudience(contractTestAudience),
		jwt.WithContractIssuer(contractTestIssuer),
		jwt.WithContractTokenTTL(time.Hour),
		jwt.WithContractSessionTTL(time.Hour),
	}
}

// newContractTestToken 按 PHP 契约签发一个只含 id 的 token（与 PHP validateData 对齐）。
func newContractTestToken(t *testing.T, store *contractSessionStore) string {
	t.Helper()
	tok, err := jwt.IssueSessionToken(jwt.SessionIssueParams{
		Key:      []byte(contractTestKey),
		Identity: map[string]any{"id": 157},
		Store:    store,
		Now:      time.Unix(contractTestNow, 0),
	}, contractTestOpts()...)
	require.NoError(t, err)
	return tok
}

// TestSessionAuth_PHPContract 验证 SessionAuth 能接管 PHP 契约 token：
// 验签 + 查 session + 比对 token_hash，并把 identity.id 作为 uid 注入 context。
func TestSessionAuth_PHPContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &contractSessionStore{sessions: map[string]string{}}
	tok := newContractTestToken(t, store)

	verifier := jwt.NewSessionVerifier(jwt.SessionVerifyParams{
		Key:   []byte(contractTestKey),
		Store: store,
		Now:   time.Unix(contractTestNow, 0),
	}, contractTestOpts()...)

	r := gin.New()
	r.Use(SessionAuth(verifier, WithSwitchHTTPCode()))
	r.GET("/ping", func(c *gin.Context) {
		uid, _ := c.Get("uid")
		c.String(http.StatusOK, "ok:%v", uid)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set(HeaderAuthorizationKey, "Bearer "+tok)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "ok:157", w.Body.String())
}

// TestSessionAuth_RejectsInvalid 验证 verifier 拒绝时返回 401（错误密钥 / 错误签名 / 篡改）。
func TestSessionAuth_RejectsInvalid(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &contractSessionStore{sessions: map[string]string{}}
	tok := newContractTestToken(t, store)

	verifier := jwt.NewSessionVerifier(jwt.SessionVerifyParams{
		Key:   []byte("wrong-key"),
		Store: store,
		Now:   time.Unix(contractTestNow, 0),
	}, contractTestOpts()...)
	r := gin.New()
	r.Use(SessionAuth(verifier, WithSwitchHTTPCode()))
	r.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set(HeaderAuthorizationKey, "Bearer "+tok)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

// TestSessionAuth_RevokedTokenRejected 验证 PHP 侧删除 session 后，Go 中间件立刻拒绝（可吊销）。
func TestSessionAuth_RevokedTokenRejected(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &contractSessionStore{sessions: map[string]string{}}
	tok := newContractTestToken(t, store)

	verifier := jwt.NewSessionVerifier(jwt.SessionVerifyParams{
		Key:   []byte(contractTestKey),
		Store: store,
		Now:   time.Unix(contractTestNow, 0),
	}, contractTestOpts()...)
	r := gin.New()
	r.Use(SessionAuth(verifier, WithSwitchHTTPCode()))
	r.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	// 模拟 PHP 侧吊销：删掉 session 后同一 token 必须失效
	store.sessions = map[string]string{}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set(HeaderAuthorizationKey, "Bearer "+tok)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

// TestSessionAuth_IgnoreMethodsBypass 验证忽略列表在 SessionAuth 中同样生效（热更新语义兼容）。
func TestSessionAuth_IgnoreMethodsBypass(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(SessionAuth(nil, WithSwitchHTTPCode(), WithJwtIgnoreMethods("/health")))
	r.GET("/health", func(c *gin.Context) { c.String(http.StatusOK, "healthy") })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "healthy", w.Body.String())
}

// TestSessionAuth_MissingHeaderRejected 验证缺少 Bearer 头时返回 401，且不 panic。
func TestSessionAuth_MissingHeaderRejected(t *testing.T) {
	gin.SetMode(gin.TestMode)
	verifier := jwt.NewSessionVerifier(jwt.SessionVerifyParams{
		Key: []byte(contractTestKey),
	}, contractTestOpts()...)
	r := gin.New()
	r.Use(SessionAuth(verifier, WithSwitchHTTPCode()))
	r.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}
