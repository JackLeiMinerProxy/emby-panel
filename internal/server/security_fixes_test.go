package server

import (
	"testing"
	"time"

	"embypanel/internal/models"
)

// TestValidRequestTransition 求片状态流转矩阵（H5/M 系列修复回归）：
// 已求片→下载中/已拒绝；下载中→已入库/已拒绝；终态不可再变更；同状态幂等。
func TestValidRequestTransition(t *testing.T) {
	cases := []struct {
		old, next string
		want      bool
	}{
		{models.ReqRequested, models.ReqRequested, true},
		{models.ReqRequested, models.ReqDownloading, true},
		{models.ReqRequested, models.ReqRejected, true},
		{models.ReqRequested, models.ReqCompleted, false}, // 不允许跳级入库
		{models.ReqDownloading, models.ReqDownloading, true},
		{models.ReqDownloading, models.ReqCompleted, true},
		{models.ReqDownloading, models.ReqRejected, true},
		{models.ReqDownloading, models.ReqRequested, false}, // 不允许回退
		{models.ReqCompleted, models.ReqCompleted, true},
		{models.ReqCompleted, models.ReqRequested, false},
		{models.ReqCompleted, models.ReqDownloading, false},
		{models.ReqCompleted, models.ReqRejected, false},
		{models.ReqRejected, models.ReqRejected, true},
		{models.ReqRejected, models.ReqRequested, false},
		{models.ReqRejected, models.ReqCompleted, false},
		{"bogus", models.ReqRequested, false},
		{models.ReqRequested, "bogus", false},
	}
	for _, c := range cases {
		if got := validRequestTransition(c.old, c.next); got != c.want {
			t.Errorf("validRequestTransition(%q,%q)=%v, want %v", c.old, c.next, got, c.want)
		}
	}
}

// TestExpiryBlocked 时效拦截规则：白名单豁免、阈值 0 关闭、严格小于才拦截。
func TestExpiryBlocked(t *testing.T) {
	cases := []struct {
		name      string
		whitelist bool
		threshold int
		remaining int
		want      bool
	}{
		{"白名单剩余1天不拦截", true, 7, 1, false},
		{"阈值0关闭拦截", false, 0, 0, false},
		{"剩余6天小于阈值7拦截", false, 7, 6, true},
		{"剩余7天等于阈值不拦截", false, 7, 7, false},
		{"剩余8天大于阈值不拦截", false, 7, 8, false},
		{"已到期剩余0拦截", false, 7, 0, true},
		{"负阈值视为关闭", false, -1, 0, false},
	}
	for _, c := range cases {
		u := &models.User{IsWhitelist: c.whitelist, RemainingDays: c.remaining}
		if got := expiryBlocked(u, c.threshold); got != c.want {
			t.Errorf("%s: expiryBlocked=%v, want %v", c.name, got, c.want)
		}
	}
}

// TestDefaultImportUsername 缺省用户名不越界（M5）：短 ID 取实际长度。
func TestDefaultImportUsername(t *testing.T) {
	cases := []struct{ in, want string }{
		{"abcdefghij", "user-abcdefgh"},
		{"abcdefgh", "user-abcdefgh"},
		{"abc", "user-abc"},
		{"", "user-"},
	}
	for _, c := range cases {
		if got := defaultImportUsername(c.in); got != c.want {
			t.Errorf("defaultImportUsername(%q)=%q, want %q", c.in, got, c.want)
		}
	}
}

// TestMergeImportedPassword 导入合并：纯哈希分支不得写入/清空加密密文。
func TestMergeImportedPassword(t *testing.T) {
	u := &models.User{LocalPasswordHash: "old-hash", EncryptedPassword: "old-enc"}
	mergeImportedPassword(u, "new-hash", "")
	if u.LocalPasswordHash != "new-hash" || u.EncryptedPassword != "old-enc" {
		t.Fatalf("仅导入哈希时密文必须保留: %+v", u)
	}
	mergeImportedPassword(u, "", "new-enc")
	if u.LocalPasswordHash != "new-hash" || u.EncryptedPassword != "new-enc" {
		t.Fatalf("仅导入密文时哈希必须保留: %+v", u)
	}
	mergeImportedPassword(u, "", "")
	if u.LocalPasswordHash != "new-hash" || u.EncryptedPassword != "new-enc" {
		t.Fatal("空值不得覆盖既有凭证")
	}
}

// TestShouldResetMonthly 月度重置幂等标记：同月不重复、跨月（含停机补做）必须触发。
func TestShouldResetMonthly(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	if !shouldResetMonthly("", now) {
		t.Fatal("从未重置过必须触发")
	}
	if shouldResetMonthly("2026-12", now) {
		t.Fatal("同月已重置不得重复触发")
	}
	if !shouldResetMonthly("2026-11", now) {
		t.Fatal("上月标记必须触发（停机跨月补做）")
	}
	if !shouldResetMonthly("2025-01", now) {
		t.Fatal("久远标记必须触发")
	}
}

// TestLoginGuardLockAndUnlock 登录失败锁定（L4）：5 次锁定、大小写不敏感、成功清零。
func TestLoginGuardLockAndUnlock(t *testing.T) {
	g := newLoginGuard()
	for i := 0; i < loginGuardMaxFails-1; i++ {
		g.fail("Alice")
	}
	if g.locked("alice") {
		t.Fatal("未达阈值不应锁定")
	}
	g.fail("ALICE") // 第 5 次，大小写不敏感同一计数
	if !g.locked("alice") || !g.locked("Alice") {
		t.Fatal("达到阈值必须锁定（大小写不敏感）")
	}
	// 锁定期内继续失败不延长也不解除。
	for i := 0; i < 10; i++ {
		g.fail("alice")
	}
	if !g.locked("alice") {
		t.Fatal("锁定期内应保持锁定")
	}
	// 其他用户名不受影响。
	if g.locked("bob") {
		t.Fatal("锁定必须按用户名隔离")
	}
	g.success("alice")
	if g.locked("alice") {
		t.Fatal("登录成功必须清零计数与锁定")
	}
}

// TestLoginGuardCleanup 过期条目清理：已解锁且长期无失败的条目被移除，锁定期内保留。
func TestLoginGuardCleanup(t *testing.T) {
	g := newLoginGuard()
	now := time.Now()
	g.mu.Lock()
	g.m["stale"] = &guardEntry{fails: 2, last: now.Add(-2 * loginGuardLockFor)}
	g.m["locked"] = &guardEntry{lockedUntil: now.Add(loginGuardLockFor), last: now.Add(-2 * loginGuardLockFor)}
	g.m["fresh"] = &guardEntry{fails: 1, last: now}
	g.mu.Unlock()
	g.Cleanup()
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.m["stale"]; ok {
		t.Fatal("长期无失败的已解锁条目应被清理")
	}
	if _, ok := g.m["locked"]; !ok {
		t.Fatal("锁定期内条目不得清理")
	}
	if _, ok := g.m["fresh"]; !ok {
		t.Fatal("近期失败条目不得清理")
	}
}

// TestSanitizedViewClearsSecrets L9：脱敏视图必须清空哈希与密文，且不改动原对象。
func TestSanitizedViewClearsSecrets(t *testing.T) {
	u := models.User{
		ID: 1, Username: "u1",
		LocalPasswordHash: "$2a$12$secretsecretsecretsecretsecretsecretsecretsecretse",
		EncryptedPassword: "base64ciphertext",
	}
	v := u.SanitizedView()
	if v.LocalPasswordHash != "" || v.EncryptedPassword != "" {
		t.Fatal("脱敏视图不得携带哈希或密文")
	}
	if v.Username != "u1" || v.ID != 1 {
		t.Fatal("脱敏视图应保留业务字段")
	}
	if u.LocalPasswordHash == "" || u.EncryptedPassword == "" {
		t.Fatal("SanitizedView 不得修改原对象")
	}
}
