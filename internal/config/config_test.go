package config

import (
	"strings"
	"testing"
)

func TestValidMasterKey(t *testing.T) {
	cases := []struct {
		key  string
		want bool
	}{
		{strings.Repeat("a", 26), true},
		{"ABCDEFGHIJKLMNOPQRSTUVWXYZ", true},
		{"abcDEFghiJKLmnoPQRstuVWXyz", true},
		{"", false},
		{strings.Repeat("a", 25), false},
		{strings.Repeat("a", 27), false},
		{strings.Repeat("a", 25) + "1", false}, // 含数字
		{strings.Repeat("a", 25) + "-", false}, // 含符号
		{strings.Repeat("a", 25) + " ", false}, // 含空格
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
			t.Fatalf("生成的主密钥必须符合 26 位字母格式: %q", k)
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
		"LISTEN_ADDR", "PGHOST", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE",
		"PGSSLMODE", "PG_MAX_CONNS", "PG_MIN_CONNS", "PANEL_MASTER_KEY",
		"EMBY_URL", "EMBY_API_KEY", "EMBY_TEMPLATE_USER_ID", "TMDB_API_KEY",
		"WEBHOOK_URL", "SECURE_COOKIE", "SCHEMA_FILE",
	} {
		t.Setenv(k, "")
	}
}

func TestLoadDefaultsAndGeneratedKey(t *testing.T) {
	clearEnv(t)
	c, err := Load()
	if err != nil {
		t.Fatalf("默认配置加载失败: %v", err)
	}
	if c.ListenAddr != "0.0.0.0:4444" {
		t.Fatalf("LISTEN_ADDR 默认值错误: %s", c.ListenAddr)
	}
	if c.PGHost != "127.0.0.1" || c.PGPort != "5432" || c.PGUser != "embypanel" || c.PGDatabase != "embypanel" {
		t.Fatalf("PG 默认值错误: %+v", c)
	}
	if c.PGMaxConns != 10 || c.PGMinConns != 2 {
		t.Fatalf("连接池默认值错误: %d/%d", c.PGMaxConns, c.PGMinConns)
	}
	if c.SchemaFile != "deploy/schema.sql" {
		t.Fatalf("SCHEMA_FILE 默认值错误: %s", c.SchemaFile)
	}
	if c.SecureCookie {
		t.Fatal("SECURE_COOKIE 默认应为 false")
	}
	if !c.MasterKeyGenerated || !ValidMasterKey(c.MasterKey) {
		t.Fatal("主密钥缺失时应随机生成合法密钥并标记 Generated")
	}
}

func TestLoadFixedKey(t *testing.T) {
	clearEnv(t)
	key := strings.Repeat("K", 26)
	t.Setenv("PANEL_MASTER_KEY", key)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.MasterKey != key || c.MasterKeyGenerated {
		t.Fatal("环境变量提供合法密钥时应原样使用且不标记 Generated")
	}
}

func TestLoadInvalidKey(t *testing.T) {
	for _, bad := range []string{"tooshort", strings.Repeat("a", 25) + "1", strings.Repeat("a", 27)} {
		clearEnv(t)
		t.Setenv("PANEL_MASTER_KEY", bad)
		if _, err := Load(); err == nil {
			t.Fatalf("非法主密钥 %q 应拒绝启动", bad)
		}
	}
}

func TestLoadPoolValidation(t *testing.T) {
	clearEnv(t)
	t.Setenv("PG_MAX_CONNS", "abc")
	if _, err := Load(); err == nil {
		t.Fatal("非整数连接池配置应报错")
	}
	clearEnv(t)
	t.Setenv("PG_MAX_CONNS", "2")
	t.Setenv("PG_MIN_CONNS", "5")
	if _, err := Load(); err == nil {
		t.Fatal("MinConns > MaxConns 应报错")
	}
}

func TestLoadSecureCookieAndListen(t *testing.T) {
	clearEnv(t)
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

func TestDSN(t *testing.T) {
	clearEnv(t)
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
	dsn := c.DSN()
	for _, want := range []string{"postgres://", "panel:pw123@", "10.0.0.5:5433", "paneldb", "sslmode=require"} {
		if !strings.Contains(dsn, want) {
			t.Fatalf("DSN 缺少 %q: %s", want, dsn)
		}
	}
}
