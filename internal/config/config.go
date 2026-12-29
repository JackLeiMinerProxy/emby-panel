// Package config 负责从环境变量加载全部运行时配置。
// 安全约定：
//   - Emby ApiKey / TMDB ApiKey / PG 凭证 / 面板主密钥全部来自环境变量，严禁硬编码；
//   - 主密钥（PANEL_MASTER_KEY）缺失时随机生成 26 位英文字母串，仅一次性打印到
//     标准输出日志，程序不入库、不落盘；
//   - 环境变量优先于数据库中的同名系统配置：环境变量已提供时数据库值不生效，
//     缺失时才使用后台页面保存的值；主密钥永远不进入数据库。
package config

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
)

const (
	// MasterKeyLen 主密钥固定长度：26 位英文字母。
	MasterKeyLen = 26
	// masterKeyAlphabet 主密钥字符集：仅大小写英文字母。
	masterKeyAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
)

// Config 汇总全部环境变量配置。
type Config struct {
	// 服务监听地址，默认 0.0.0.0:4444，绝不硬编码端口。
	ListenAddr string

	// PostgreSQL 连接参数（PGHOST/PGPORT/PGUSER/PGPASSWORD/PGDATABASE）。
	PGHost     string
	PGPort     string
	PGUser     string
	PGPassword string
	PGDatabase string
	PGSSLMode  string
	PGMaxConns int
	PGMinConns int

	// 面板主密钥：26 位英文字母。程序不持久保存。
	MasterKey          string
	MasterKeyGenerated bool // true 表示本次启动随机生成（需一次性打印日志）

	// Emby / TMDB 初始值（环境变量优先；未提供时使用数据库系统配置）。
	EmbyURL            string
	EmbyAPIKey         string
	EmbyTemplateUserID string
	TMDBAPIKey         string

	// Webhook 初始值（求片状态变更通知；环境变量优先，未提供时使用数据库配置）。
	WebhookURL string

	// Cookie 是否强制 Secure（HTTPS 部署时设为 true）。
	SecureCookie bool

	// 建表 SQL 文件路径：首次启动自动初始化数据库结构。
	SchemaFile string
}

// Load 读取环境变量并校验。主密钥缺失时自动生成。
func Load() (*Config, error) {
	c := &Config{
		ListenAddr:         envOr("LISTEN_ADDR", "0.0.0.0:4444"),
		PGHost:             envOr("PGHOST", "127.0.0.1"),
		PGPort:             envOr("PGPORT", "5432"),
		PGUser:             envOr("PGUSER", "embypanel"),
		PGPassword:         os.Getenv("PGPASSWORD"),
		PGDatabase:         envOr("PGDATABASE", "embypanel"),
		PGSSLMode:          envOr("PGSSLMODE", "disable"),
		EmbyURL:            strings.TrimRight(os.Getenv("EMBY_URL"), "/"),
		EmbyAPIKey:         os.Getenv("EMBY_API_KEY"),
		EmbyTemplateUserID: os.Getenv("EMBY_TEMPLATE_USER_ID"),
		TMDBAPIKey:         os.Getenv("TMDB_API_KEY"),
		WebhookURL:         os.Getenv("WEBHOOK_URL"),
		SecureCookie:       envBool("SECURE_COOKIE", false),
		SchemaFile:         envOr("SCHEMA_FILE", "deploy/schema.sql"),
	}

	var err error
	if c.PGMaxConns, err = envInt("PG_MAX_CONNS", 10); err != nil {
		return nil, err
	}
	if c.PGMinConns, err = envInt("PG_MIN_CONNS", 2); err != nil {
		return nil, err
	}
	if c.PGMaxConns < 1 || c.PGMinConns < 0 || c.PGMinConns > c.PGMaxConns {
		return nil, fmt.Errorf("PG_MAX_CONNS/PG_MIN_CONNS 配置不合法")
	}

	key := strings.TrimSpace(os.Getenv("PANEL_MASTER_KEY"))
	if key == "" {
		// 首次初始化：随机生成 26 位英文字母主密钥。
		// 注意：这里只放入内存，由 main 一次性打印到标准输出，绝不写入任何存储。
		k, gerr := GenerateMasterKey()
		if gerr != nil {
			return nil, fmt.Errorf("生成主密钥失败: %w", gerr)
		}
		c.MasterKey = k
		c.MasterKeyGenerated = true
	} else {
		if !ValidMasterKey(key) {
			return nil, fmt.Errorf("PANEL_MASTER_KEY 必须是恰好 26 位英文字母（大小写均可）")
		}
		c.MasterKey = key
	}
	return c, nil
}

// GenerateMasterKey 使用加密安全随机源生成 26 位英文字母主密钥。
func GenerateMasterKey() (string, error) {
	var b strings.Builder
	b.Grow(MasterKeyLen)
	for i := 0; i < MasterKeyLen; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(masterKeyAlphabet))))
		if err != nil {
			return "", err
		}
		b.WriteByte(masterKeyAlphabet[n.Int64()])
	}
	return b.String(), nil
}

// ValidMasterKey 校验主密钥格式：恰好 26 位英文字母。
func ValidMasterKey(k string) bool {
	if len(k) != MasterKeyLen {
		return false
	}
	for i := 0; i < len(k); i++ {
		ch := k[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')) {
			return false
		}
	}
	return true
}

// DSN 组装 PostgreSQL 连接串（凭证来自环境变量，不做任何硬编码）。
func (c *Config) DSN() string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(c.PGUser, c.PGPassword),
		Host:   net.JoinHostPort(c.PGHost, c.PGPort),
		Path:   c.PGDatabase,
	}
	q := u.Query()
	q.Set("sslmode", c.PGSSLMode)
	u.RawQuery = q.Encode()
	return u.String()
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("环境变量 %s 必须是整数: %w", key, err)
	}
	return n, nil
}

func envBool(key string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}
