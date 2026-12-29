// Package session 服务端会话管理（内存存储，单实例部署）。
// 会话令牌与 CSRF 令牌均使用加密安全随机数生成。
package session

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// Session 一次登录会话。
type Session struct {
	Token     string
	Role      string // admin / user
	ID        int64  // 管理员 ID 或用户 ID
	Username  string
	CSRF      string
	ExpiresAt time.Time
}

// Store 并发安全的会话存储。
type Store struct {
	mu  sync.RWMutex
	m   map[string]*Session
	ttl time.Duration
}

// NewStore 创建会话存储。
func NewStore(ttl time.Duration) *Store {
	if ttl <= 0 {
		ttl = 168 * time.Hour
	}
	return &Store{m: map[string]*Session{}, ttl: ttl}
}

// RandomToken 生成加密安全随机令牌（ hex 编码，n 字节熵）。
func RandomToken() string { return randomHex(32) }

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 失败属于极端异常，直接 panic 避免产生可预测令牌
		panic("crypto/rand 不可用: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// Create 新建会话。
func (s *Store) Create(role string, id int64, username string) *Session {
	sess := &Session{
		Token:     randomHex(32),
		Role:      role,
		ID:        id,
		Username:  username,
		CSRF:      randomHex(32),
		ExpiresAt: time.Now().Add(s.ttl),
	}
	s.mu.Lock()
	s.m[sess.Token] = sess
	s.mu.Unlock()
	return sess
}

// Get 读取会话；过期自动销毁。
func (s *Store) Get(token string) *Session {
	s.mu.RLock()
	sess, ok := s.m[token]
	s.mu.RUnlock()
	if !ok {
		return nil
	}
	if time.Now().After(sess.ExpiresAt) {
		s.Destroy(token)
		return nil
	}
	return sess
}

// Destroy 销毁会话（登出）。
func (s *Store) Destroy(token string) {
	s.mu.Lock()
	delete(s.m, token)
	s.mu.Unlock()
}

// DestroyByUser 吊销指定用户的全部会话（M12：改密/禁用/归档后调用）。
// exceptToken 为保留的会话（当前操作者自身），传空串则全部吊销。
func (s *Store) DestroyByUser(role string, id int64, exceptToken string) {
	s.mu.Lock()
	for k, v := range s.m {
		if v.Role == role && v.ID == id && k != exceptToken {
			delete(s.m, k)
		}
	}
	s.mu.Unlock()
}

// SetTTL 更新会话有效期（系统配置变更时调用，仅影响新会话）。
func (s *Store) SetTTL(ttl time.Duration) {
	s.mu.Lock()
	s.ttl = ttl
	s.mu.Unlock()
}

// Cleanup 清理过期会话（后台定时调用）。
func (s *Store) Cleanup() {
	now := time.Now()
	s.mu.Lock()
	for k, v := range s.m {
		if now.After(v.ExpiresAt) {
			delete(s.m, k)
		}
	}
	s.mu.Unlock()
}
