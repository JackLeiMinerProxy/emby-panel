package server

import (
	"strings"
	"sync"
	"time"
)

// loginGuard 登录失败锁定（L4）：同一用户名连续失败 5 次锁定 15 分钟。
// 管理员与普通用户统一按用户名计数（大小写不敏感），防止在线暴力破解。
// 内存实现：重启清零可接受（限流与审计仍然生效）。
type loginGuard struct {
	mu sync.Mutex
	m  map[string]*guardEntry
}

type guardEntry struct {
	fails       int
	lockedUntil time.Time
	last        time.Time // 最近一次失败时间（Cleanup 用）
}

const (
	loginGuardMaxFails = 5
	loginGuardLockFor  = 15 * time.Minute
)

func newLoginGuard() *loginGuard {
	return &loginGuard{m: map[string]*guardEntry{}}
}

func guardKey(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

// locked 该用户名当前是否处于锁定期。
func (g *loginGuard) locked(username string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.m[guardKey(username)]
	return e != nil && time.Now().Before(e.lockedUntil)
}

// fail 记录一次登录失败；达到阈值即锁定 15 分钟并重新计数。
func (g *loginGuard) fail(username string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	k := guardKey(username)
	e := g.m[k]
	if e == nil {
		e = &guardEntry{}
		g.m[k] = e
	}
	now := time.Now()
	e.last = now
	if now.Before(e.lockedUntil) {
		return // 锁定期内不重复累计
	}
	e.fails++
	if e.fails >= loginGuardMaxFails {
		e.lockedUntil = now.Add(loginGuardLockFor)
		e.fails = 0
	}
}

// success 登录成功后清零该用户名计数。
func (g *loginGuard) success(username string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.m, guardKey(username))
}

// Cleanup 清理已解锁且长期无失败的条目（定时任务调用，防内存增长）。
func (g *loginGuard) Cleanup() {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	for k, e := range g.m {
		if now.After(e.lockedUntil) && now.Sub(e.last) > loginGuardLockFor {
			delete(g.m, k)
		}
	}
}
