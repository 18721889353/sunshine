package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/18721889353/sunshine/pkg/goredis"
	"github.com/18721889353/sunshine/pkg/jwt"
)

// RedisSessionStore 实现 jwt.SessionStore，与 PHP ApiTokenSession 共用同一个 Redis。
// key 由框架 sessionKey 生成（jsrx_cp:coupon:dealer-api:session:<sid>），
// value 为 {"identity":..., "token_hash":...}，协议与 PHP 完全一致。
type RedisSessionStore struct{}

var _ jwt.SessionStore = RedisSessionStore{}

// SetSession 写入会话并设置 TTL。
// 用 SetNX 对齐 PHP CREATE_SESSION Lua 的 NX 语义：sid 为 128bit 随机值，
// 理论上碰撞概率可忽略，但 NX 可防止极端情况下覆盖他人会话。
// goredis 客户端已配置 dial/read/write 超时，Background 仍受连接层超时保护。
func (RedisSessionStore) SetSession(key, value string, ttl time.Duration) error {
	ok, err := GetRedisCli().SetNX(context.Background(), key, value, ttl).Result()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("session key collision: %s", key)
	}
	return nil
}

// GetSession 读取会话；不存在时返回 jwt.ErrSessionNotFound（对齐框架契约）。
func (RedisSessionStore) GetSession(key string) (string, error) {
	v, err := GetRedisCli().Get(context.Background(), key).Result()
	if errors.Is(err, goredis.ErrRedisNotFound) {
		return "", jwt.ErrSessionNotFound
	}
	return v, err
}
