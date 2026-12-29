package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestValidMasterKey(t *testing.T) {
	cases := []struct {
		key  string
		want bool
	}{
		{strings.Repeat("a", 48), true},
		{"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrst01", true}, // 48 位混合（26 大写 + 20 小写 + 2 数字）
		{"", false},
		{strings.Repeat("a", 47), false},
		{strings.Repeat("a", 49), false},
		{strings.Repeat("a", 47) + "-", false},  // 含符号
		{strings.Repeat("a", 47) + " ", false},  // 含空格
		{strings.Repeat("a", 47) + "\n", false}, // 含换行
		{strings.Repeat("a", 26), false},        // 旧版 26 位不符合严格校验
	}
	for _, c := range cases {
		if got := ValidMasterKey(c.key); got != c.want {
			t.Fatalf("ValidMasterKey(%q) = %v, want %v", c.key, got, c.want)
		}
	}
}

func TestGenerateMasterKey(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 10; i++ {
		k, err := GenerateMasterKey()
		if err != nil {
			t.Fatal(err)
		}
		if !ValidMasterKey(k) {
			t.Fatalf("生成的主密钥必须符合 48 位 A-Za-z0-9 格式: %q", k)
		}
		seen[k] = true
	}
	if len(seen) < 2 {
		t.Fatal("随机生成的主密钥不应全部相同")
	}
}

// clearEnv 把相关环境变量置空，保证默认值测试确定性（t.Setenv 自动恢复）。
func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"LISTEN_ADDR", "DATA_DIR", "PGHOST", "PGPORT", "PGUSER", "PGPASSWORD",
		"PGDATABASE", "PGSSLMODE", "PG_MAX_CONNS", "PG_MIN_CONNS", "PANEL_MASTER_KEY",
		"EMBY_URL", "EMBY_API_KEY", "EMBY_TEMPLATE_USER_ID", "TMDB_API_KEY",
		"WEBHOOK_URL", "SECURE_COOKIE", "SCHEMA_FILE",
	} {
		t.Setenv(k, "")
	}
}

func TestLoadDefaultsAndGeneratedKey(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	t.Setenv("DATA_DIR", dir)
	c, err := Load()
	if err != nil {
		t.Fatalf("零配置加载失败: %v", err)
	}
	if c.ListenAddr != "0.0.0.0:4444" {
		t.Fatalf("LISTEN_ADDR 默认值错误: %s", c.ListenAddr)
	}
	if c.DataDir != dir {
		t.Fatalf("DATA_DIR 未生效: %s", c.DataDir)
	}
	if c.PGExternal {
		t.Fatal("未设置 PGHOST 时应为内嵌模式")
	}
	if c.PGMaxConns != 10 || c.PGMinConns != 2 {
		t.Fatalf("连接池默认值错误: %d/%d", c.PGMaxConns, c.PGMinConns)
	}
	if c.SchemaFile != "" {
		t.Fatalf("SCHEMA_FILE 默认应为空（使用内嵌脚本）: %s", c.SchemaFile)
	}
	if c.SecureCookie {
		t.Fatal("SECURE_COOKIE 默认应为 false")
	}
	if !c.MasterKeyGenerated || !ValidMasterKey(c.MasterKey) {
		t.Fatal("主密钥缺失时应随机生成 48 位合法密钥并标记 Generated")
	}
	// master.key 文件：内容就是密钥本身（无换行/转义），权限 0600（非 Windows）。
	b, err := os.ReadFile(filepath.Join(dir, MasterKeyFile))
	if err != nil {
		t.Fatalf("master.key 应已生成: %v", err)
	}
	if string(b) != c.MasterKey {
		t.Fatal("master.key 内容必须与主密钥完全一致，不得附加换行或转义")
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(dir, MasterKeyFile))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0600 {
			t.Fatalf("master.key 权限应为 0600，实际 %v", fi.Mode().Perm())
		}
	}
}

func TestLoadKeyFileReloadNoPrint(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	t.Setenv("DATA_DIR", dir)
	c1, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c1.MasterKeyGenerated {
		t.Fatal("首次加载应生成密钥")
	}
	// 重启：读取 master.key，不再生成/打印。
	c2, err := Load()
	if err != nil {
		t.Fatalf("重启加载失败: %v", err)
	}
	if c2.MasterKey != c1.MasterKey {
		t.Fatal("重启后必须复用 master.key 中的同一密钥")
	}
	if c2.MasterKeyGenerated {
		t.Fatal("重启读取文件时不得标记 Generated（不再打印）")
	}
}

func TestLoadFixedKey(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	t.Setenv("DATA_DIR", dir)
	key := strings.Repeat("K9", 24) // 48 位
	t.Setenv("PANEL_MASTER_KEY", key)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.MasterKey != key || c.MasterKeyGenerated {
		t.Fatal("环境变量提供合法密钥时应原样使用且不标记 Generated")
	}
	if _, err := os.Stat(filepath.Join(dir, MasterKeyFile)); !os.IsNotExist(err) {
		t.Fatal("环境变量提供密钥时不应写 master.key 文件")
	}
}

func TestLoadLegacyKeyCompat(t *testing.T) {
	clearEnv(t)
	t.Setenv("DATA_DIR", t.TempDir())
	legacy := strings.Repeat("a", 26)
	t.Setenv("PANEL_MASTER_KEY", legacy)
	c, err := Load()
	if err != nil {
		t.Fatalf("旧版 26 位纯字母密钥应兼容接受: %v", err)
	}
	if c.MasterKey != legacy || !c.MasterKeyLegacy {
		t.Fatal("旧版密钥应原样使用并标记 Legacy")
	}
	// 26 位含数字不符合旧版格式，应拒绝。
	clearEnv(t)
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("PANEL_MASTER_KEY", strings.Repeat("a", 25)+"1")
	if _, err := Load(); err == nil {
		t.Fatal("26 位含数字的非法密钥应拒绝")
	}
}

func TestLoadInvalidKey(t *testing.T) {
	for _, bad := range []string{
		"tooshort",
		strings.Repeat("a", 47),
		strings.Repeat("a", 49),
		strings.Repeat("a", 47) + "-",
		strings.Repeat("a", 25) + "1",
	} {
		clearEnv(t)
		t.Setenv("DATA_DIR", t.TempDir())
		t.Setenv("PANEL_MASTER_KEY", bad)
		if _, err := Load(); err == nil {
			t.Fatalf("非法主密钥 %q 应拒绝启动", bad)
		}
	}
}

func TestLoadEmptyKeyFile(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	t.Setenv("DATA_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, MasterKeyFile), []byte("  \n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err == nil {
		t.Fatal("空主密钥文件应报错而不是静默生成新密钥")
	}
}

func TestLoadPoolValidation(t *testing.T) {
	clearEnv(t)
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("PG_MAX_CONNS", "abc")
	if _, err := Load(); err == nil {
		t.Fatal("非整数连接池配置应报错")
	}
	clearEnv(t)
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("PG_MAX_CONNS", "2")
	t.Setenv("PG_MIN_CONNS", "5")
	if _, err := Load(); err == nil {
		t.Fatal("MinConns > MaxConns 应报错")
	}
}

func TestLoadSecureCookieAndListen(t *testing.T) {
	clearEnv(t)
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("SECURE_COOKIE", "true")
	t.Setenv("LISTEN_ADDR", "127.0.0.1:9000")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.SecureCookie || c.ListenAddr != "127.0.0.1:9000" {
		t.Fatalf("环境变量覆盖失败: %+v", c)
	}
}

func TestDSNExternalMode(t *testing.T) {
	clearEnv(t)
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("PGHOST", "10.0.0.5")
	t.Setenv("PGPORT", "5433")
	t.Setenv("PGUSER", "panel")
	t.Setenv("PGPASSWORD", "pw123")
	t.Setenv("PGDATABASE", "paneldb")
	t.Setenv("PGSSLMODE", "require")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.PGExternal {
		t.Fatal("显式设置 PGHOST 应进入外部库调试模式")
	}
	dsn := c.DSN()
	for _, want := range []string{"postgres://", "panel:pw123@", "10.0.0.5:5433", "paneldb", "sslmode=require"} {
		if !strings.Contains(dsn, want) {
			t.Fatalf("DSN 缺少 %q: %s", want, dsn)
		}
	}
}
