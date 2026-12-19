package jwt

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// decodeSegment 解码 JWT 的 base64url 段（测试辅助）。
func decodeSegment(seg string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(seg)
}

// memSessionStore 内存版 SessionStore，供测试使用。
type memSessionStore struct {
	sessions map[string]string
	ttl      map[string]time.Duration
}

func newMemSessionStore() *memSessionStore {
	return &memSessionStore{sessions: map[string]string{}, ttl: map[string]time.Duration{}}
}

func (m *memSessionStore) SetSession(key, value string, ttl time.Duration) error {
	m.sessions[key] = value
	m.ttl[key] = ttl
	return nil
}

func (m *memSessionStore) GetSession(key string) (string, error) {
	v, ok := m.sessions[key]
	if !ok {
		return "", ErrSessionNotFound
	}
	return v, nil
}

// TestContract_IssueTokenMatchesPHPContract 验证 Go 签发的 token 与 PHP 新契约逐字段对齐。
// 显式传 WithContract* 选项，覆盖选项注入路径。
func TestContract_IssueTokenMatchesPHPContract(t *testing.T) {
	store := newMemSessionStore()
	// PHP ApiTokenClaims::validateData 对 ENDPOINT_API 要求 identity 恰好只有 id（count===1），
	// 因此 Go 签发端也必须只写 id，否则 PHP 侧验签会抛 invalid_identity。
	identity := map[string]any{"id": 157}
	tok, err := IssueSessionToken(SessionIssueParams{
		Key:      []byte("test-signing-key"),
		Identity: identity,
		Store:    store,
		Now:      time.Unix(1797670134, 0),
	},
		WithContractEndpoint(10),
		WithContractAudience("coupon:dealer-api"),
		WithContractIssuer("jsrx_st"),
		WithContractTokenTTL(72*time.Hour),
		WithContractSessionTTL(7200*time.Second),
		WithContractKeyPrefix("jsrx_cp"),
	)
	if err != nil {
		t.Fatalf("IssueSessionToken: %v", err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token 应为 3 段，实际 %d", len(parts))
	}
	var payload map[string]any
	b, err := decodeSegment(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &payload); err != nil {
		t.Fatal(err)
	}
	// PHP 契约恰好 9 字段
	if len(payload) != 9 {
		t.Errorf("payload 字段数 = %d, 期望 9; keys=%v", len(payload), keysOf(payload))
	}
	checks := map[string]any{
		"sub": float64(10), "aud": "coupon:dealer-api", "iss": "jsrx_st", "status": float64(1),
		"exp": float64(1797670134 + 72*3600), "iat": float64(1797670134), "nbf": float64(1797670134),
	}
	for k, want := range checks {
		if payload[k] != want {
			t.Errorf("payload[%s] = %v(%T), 期望 %v", k, payload[k], payload[k], want)
		}
	}
	jti, _ := payload["jti"].(string)
	if !is32LowerHex(jti) {
		t.Errorf("jti = %q, 期望 32 位小写 hex", jti)
	}
	data, _ := payload["data"].(map[string]any)
	sid, _ := data["sid"].(string)
	if len(data) != 1 || !is32LowerHex(sid) {
		t.Errorf("data = %v, 期望恰好 {sid:32位hex}", data)
	}
	// 验签：用共享密钥应能验过
	verifier := NewSessionVerifier(SessionVerifyParams{
		Key:   []byte("test-signing-key"),
		Store: store,
		Now:   time.Unix(1797670134, 0),
	})
	identityOut, err := verifier.Verify(tok)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if identityOut["id"] != float64(157) {
		t.Errorf("identity.id = %v, 期望 157", identityOut["id"])
	}
	if len(identityOut) != 1 {
		t.Errorf("identity 字段数 = %d, 期望 1（与 PHP validateData count===1 对齐）; keys=%v", len(identityOut), keysOf(identityOut))
	}
}

// TestContract_DefaultConfigMatchesPHPContract 不传选项时，默认值必须等于当前 PHP 契约。
func TestContract_DefaultConfigMatchesPHPContract(t *testing.T) {
	cfg := DefaultContractConfig()
	if cfg.Endpoint != 10 || cfg.Audience != "coupon:dealer-api" || cfg.Issuer != "jsrx_st" {
		t.Errorf("默认契约字段与 PHP 不一致: %+v", cfg)
	}
	if cfg.TokenTTL != 72*time.Hour || cfg.SessionTTL != 7200*time.Second || cfg.KeyPrefix != "jsrx_cp" {
		t.Errorf("默认契约 TTL/前缀与 PHP 不一致: %+v", cfg)
	}

	// 不传选项签发，payload 用默认值；验签也不传选项，必须能验过。
	store := newMemSessionStore()
	tok, err := IssueSessionToken(SessionIssueParams{
		Key: []byte("k"), Identity: map[string]any{"id": 1}, Store: store, Now: time.Unix(1797670134, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewSessionVerifier(SessionVerifyParams{Key: []byte("k"), Store: store, Now: time.Unix(1797670134, 0)}).Verify(tok); err != nil {
		t.Fatalf("默认配置签发/验签不成对: %v", err)
	}
}

// TestContract_WithOptionsOverrideDefaults 验证 With 选项真正改变契约：
// PHP 若调整 endpoint/aud/iss/前缀，应用侧改配置即可，无需改本框架代码。
func TestContract_WithOptionsOverrideDefaults(t *testing.T) {
	store := newMemSessionStore()
	const (
		endpoint  = 30
		audience  = "coupon:partner-api"
		issuer    = "new_iss"
		keyPrefix = "new_prefix"
	)
	tok, err := IssueSessionToken(SessionIssueParams{
		Key: []byte("k"), Identity: map[string]any{"id": 9}, Store: store, Now: time.Unix(1797670134, 0),
	}, WithContractEndpoint(endpoint), WithContractAudience(audience),
		WithContractIssuer(issuer), WithContractKeyPrefix(keyPrefix))
	if err != nil {
		t.Fatal(err)
	}
	// 1) payload 必须是新值
	parts := strings.Split(tok, ".")
	b, _ := decodeSegment(parts[1])
	var payload map[string]any
	_ = json.Unmarshal(b, &payload)
	if getInt(payload["sub"]) != endpoint || asString(payload["aud"]) != audience || asString(payload["iss"]) != issuer {
		t.Errorf("payload 未应用 With 选项: sub=%v aud=%v iss=%v", payload["sub"], payload["aud"], payload["iss"])
	}
	// 2) session key 必须用新前缀+新 audience（不再有 endpoint→aud 硬编码映射）
	b, _ = decodeSegment(parts[1])
	_ = json.Unmarshal(b, &payload)
	sid := payload["data"].(map[string]any)["sid"].(string)
	wantKey := keyPrefix + ":" + audience + ":session:" + sid
	if _, ok := store.sessions[wantKey]; !ok {
		t.Errorf("session key 未使用配置的前缀/aud，期望 %q，实际 keys=%v", wantKey, keysOf(store.sessions))
	}
	// 3) 用新选项验签通过
	if _, err := NewSessionVerifier(SessionVerifyParams{Key: []byte("k"), Store: store, Now: time.Unix(1797670134, 0)},
		WithContractEndpoint(endpoint), WithContractAudience(audience), WithContractIssuer(issuer), WithContractKeyPrefix(keyPrefix)).Verify(tok); err != nil {
		t.Fatalf("新契约验签失败: %v", err)
	}
	// 4) 用默认选项验签必须失败（证明契约隔离生效）
	if _, err := NewSessionVerifier(SessionVerifyParams{Key: []byte("k"), Store: store, Now: time.Unix(1797670134, 0)}).Verify(tok); err == nil {
		t.Fatal("默认契约不应验过新契约 token，配置隔离失效")
	}
}

// TestContract_VerifyRealPHPToken 验证 Go 能验通用户提供的真实 PHP token。
func TestContract_VerifyRealPHPToken(t *testing.T) {
	const phpToken = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJleHAiOjE3OTc5MjkzMzQsInN1YiI6MTAsIm5iZiI6MTc5NzY3MDEzNCwiYXVkIjoiY291cG9uOmRlYWxlci1hcGkiLCJpYXQiOjE3OTc2NzAxMzQsImp0aSI6IjdlZjQzN2RhNWRhY2U1YzBjZTQ4YmY2N2Y2NTYxZTlkIiwiaXNzIjoianNyeF9zdCIsInN0YXR1cyI6MSwiZGF0YSI6eyJzaWQiOiI0MzQ2YWVlZGJhMDNjNzk3YWZkYjk1YjQ4ZGJkNmE4MiJ9fQ.j6KxYqdlB6LdzeoDbubup8smhrnCRioGtcdYCR1Vsps"
	const sid = "4346aeedba03c797afdb95b48dbd6a82"
	store := newMemSessionStore()
	// 模拟 PHP 写入的 session（identity + token_hash）
	sessionVal, _ := json.Marshal(map[string]any{
		"identity":   map[string]any{"id": 157, "name": "test"},
		"token_hash": sha256Hex(phpToken),
	})
	store.sessions[sessionKey(DefaultContractConfig(), sid)] = string(sessionVal)

	// 真实 PHP token 必须用签发它的真实密钥验签（测试固定向量，非生产密钥外泄）。
	verifier := NewSessionVerifier(SessionVerifyParams{
		Key:   []byte("qcGnoQoYKn9bWLFWjk7MRuGIKqLbnWFh"),
		Store: store,
		Now:   time.Unix(1797670200, 0),
	})
	id, err := verifier.Verify(phpToken)
	if err != nil {
		t.Fatalf("验证真实 PHP token 失败: %v", err)
	}
	if id["id"] != float64(157) {
		t.Errorf("identity.id = %v, 期望 157", id["id"])
	}
}

// TestContract_RevokedTokenRejected PHP 侧吊销 session 后，Go 必须拒绝。
func TestContract_RevokedTokenRejected(t *testing.T) {
	store := newMemSessionStore()
	identity := map[string]any{"id": 157}
	tok, err := IssueSessionToken(SessionIssueParams{
		Key: []byte("k"), Identity: identity, Store: store, Now: time.Unix(1797670134, 0),
	}, WithContractTokenTTL(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// 模拟 PHP 吊销：删除 session
	parts := strings.Split(tok, ".")
	b, _ := decodeSegment(parts[1])
	var pl map[string]any
	_ = json.Unmarshal(b, &pl)
	sid := pl["data"].(map[string]any)["sid"].(string)
	delete(store.sessions, sessionKey(DefaultContractConfig(), sid))

	verifier := NewSessionVerifier(SessionVerifyParams{
		Key: []byte("k"), Store: store, Now: time.Unix(1797670134, 0),
	})
	if _, err := verifier.Verify(tok); err == nil {
		t.Fatal("session 已吊销，Verify 应失败")
	}
}

// TestContract_VerifyRequiresStore 会话型 token 必须配 SessionStore：
// 无 Store 时 Verify 必须拒绝（ErrSessionStoreRequired），不能静默退化为"只验 JWT 不可吊销"。
func TestContract_VerifyRequiresStore(t *testing.T) {
	store := newMemSessionStore()
	tok, err := IssueSessionToken(SessionIssueParams{
		Key: []byte("k"), Identity: map[string]any{"id": 1}, Store: store, Now: time.Unix(1797670134, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	verifier := NewSessionVerifier(SessionVerifyParams{Key: []byte("k"), Now: time.Unix(1797670134, 0)})
	if _, err := verifier.Verify(tok); err != ErrSessionStoreRequired {
		t.Fatalf("无 Store 时应返回 ErrSessionStoreRequired，实际 %v", err)
	}
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
