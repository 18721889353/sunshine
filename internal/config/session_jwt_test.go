package config

import (
	"testing"
	"time"

	"github.com/18721889353/sunshine/pkg/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// applyContract 把配置转换出的选项作用到一份默认契约上，便于断言配置是否真的生效。
func applyContract(opts ...jwt.ContractOption) jwt.ContractConfig {
	cfg := jwt.DefaultContractConfig()
	for _, o := range opts {
		o(&cfg)
	}
	return cfg
}

// TestSessionContractOptions_FromConfig 验证 yml 的 sessionContract 段经 With 选项注入后，
// 签发端与验证端拿到的是同一份契约。PHP 侧改配置即可改契约，无需改代码。
func TestSessionContractOptions_FromConfig(t *testing.T) {
	c := SessionContract{
		Endpoint:   30,
		Audience:   "coupon:partner-api",
		Issuer:     "new_iss",
		TokenTTL:   600,
		SessionTTL: 120,
		KeyPrefix:  "new_prefix",
	}
	cfg := applyContract(contractOptionsFrom(c)...)
	assert.Equal(t, 30, cfg.Endpoint)
	assert.Equal(t, "coupon:partner-api", cfg.Audience)
	assert.Equal(t, "new_iss", cfg.Issuer)
	assert.Equal(t, 600*time.Second, cfg.TokenTTL)
	assert.Equal(t, 120*time.Second, cfg.SessionTTL)
	assert.Equal(t, "new_prefix", cfg.KeyPrefix)
}

// TestSessionContractOptions_ZeroFallsBackToDefault 验证零值配置不注入选项，
// 由框架 DefaultContractConfig 兜底（与 PHP 当前契约一致）。
func TestSessionContractOptions_ZeroFallsBackToDefault(t *testing.T) {
	opts := contractOptionsFrom(SessionContract{})
	require.Empty(t, opts, "零值配置应跳过所有 With，交由框架默认兜底")
	cfg := applyContract(opts...)
	assert.Equal(t, jwt.DefaultContractConfig(), cfg)
}

// TestSessionContractOptions_PartialKeepsDefaults 验证部分配置只覆盖显式字段，
// 未配字段仍用框架默认（避免 yml 漏配导致契约被清零）。
func TestSessionContractOptions_PartialKeepsDefaults(t *testing.T) {
	cfg := applyContract(contractOptionsFrom(SessionContract{Audience: "coupon:custom"})...)
	assert.Equal(t, "coupon:custom", cfg.Audience)
	def := jwt.DefaultContractConfig()
	assert.Equal(t, def.Endpoint, cfg.Endpoint)
	assert.Equal(t, def.Issuer, cfg.Issuer)
	assert.Equal(t, def.TokenTTL, cfg.TokenTTL)
	assert.Equal(t, def.KeyPrefix, cfg.KeyPrefix)
}

// TestSessionContractOptions_IssueVerifySameConfig 验证签发端与验证端共用同一份契约配置，
// 用配置签发能被同配置验证（防止签发/验证契约错配导致 PHP 互通失败）。
func TestSessionContractOptions_IssueVerifySameConfig(t *testing.T) {
	c := SessionContract{
		Endpoint:   30,
		Audience:   "coupon:partner-api",
		Issuer:     "new_iss",
		TokenTTL:   600,
		SessionTTL: 120,
		KeyPrefix:  "new_prefix",
	}
	opts := contractOptionsFrom(c)

	store := &configMemStore{sessions: map[string]string{}}
	tok, err := jwt.IssueSessionToken(jwt.SessionIssueParams{
		Key: []byte("k"), Identity: map[string]any{"id": 42}, Store: store,
		Now: time.Unix(1797670134, 0),
	}, opts...)
	require.NoError(t, err)

	v := jwt.NewSessionVerifier(jwt.SessionVerifyParams{
		Key: []byte("k"), Store: store, Now: time.Unix(1797670134, 0),
	}, opts...)
	identity, err := v.Verify(tok)
	require.NoError(t, err, "同配置签发/验证必须成对")
	assert.Equal(t, float64(42), identity["id"])
}

// configMemStore 测试用内存 SessionStore。
type configMemStore struct {
	sessions map[string]string
}

func (s *configMemStore) SetSession(key, value string, ttl time.Duration) error {
	s.sessions[key] = value
	return nil
}
func (s *configMemStore) GetSession(key string) (string, error) {
	v, ok := s.sessions[key]
	if !ok {
		return "", jwt.ErrSessionNotFound
	}
	return v, nil
}
