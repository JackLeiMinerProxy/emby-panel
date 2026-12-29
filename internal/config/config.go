// Package config 负责加载运行时配置（零配置一键启动）。
//
// 只有三个环境变量具有默认值语义，其余全部是「可选覆盖」：
//   - LISTEN_ADDR：监听地址，默认 0.0.0.0:4444，代码不硬编码端口；
//   - DATA_DIR：数据目录，默认 ./data（内嵌 PG 数据、主密钥文件、二进制缓存）；
//   - PANEL_MASTER_KEY：可选；缺失时读取 $DATA_DIR/master.key，再缺失则随机生成
//     48 位 A-Za-z0-9 主密钥，写入该文件（权限 0600）并由 main 单独一行打印一次。
//
// 旧环境变量（PGHOST/PGPORT/PGUSER/PGPASSWORD/PGDATABASE/PGSSLMODE/EMBY_URL/
// EMBY_API_KEY/EMBY_TEMPLATE_USER_ID/TMDB_API_KEY/WEBHOOK_URL/SECURE_COOKIE/
// SCHEMA_FILE/PG_MAX_CONNS/PG_MIN_CONNS）全部降级为可选覆盖，不再作为启动前置条件：
//   - 业务参数优先级：环境变量 > 数据库 system_config（应用层 Biz() 合并）；
//   - 显式设置 PGHOST 时进入外部 PostgreSQL 调试模式（PGExternal=true），
//     否则使用内嵌 PostgreSQL，连接参数由程序内部生成管理，用户无需配置；
//   - 主密钥只认环境变量或 master.key 文件，永不入库。
//
// 安全约定：Emby/TMDB ApiKey 等敏感配置存数据库或环境变量，严禁硬编码；
// 主密钥用于 SHA-256(master_key) 派生 AES-256-GCM 密钥（UTF-8 编码后哈希）。
package config

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// MasterKeyLen 主密钥固定长度：48 位。
	MasterKeyLen = 48
	// masterKeyAlphabet 主密钥字符集：A-Za-z0-9 共 62 字符，禁止任何符号、空格、换行。
	masterKeyAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	// MasterKeyFile 主密钥文件名（位于 DATA_DIR 下，权限 0600）。
	MasterKeyFile = "master.key"
	// legacyKeyLen 旧版 26 位纯字母密钥长度：仅兼容存量部署（env/文件提供时接受），
	// 新生成永远 48 位。旧密钥继续可用以保证存量密文可解密，建议择机轮换。
	legacyKeyLen = 26
)

// Config 汇总全部运行时配置。
type Config struct {
	// 服务监听地址，默认 0.0.0.0:4444。
	ListenAddr string
	// 数据目录，默认 ./data：内嵌 PG 数据(pg/)、二进制缓存(pg-bin/)、
	// 主密钥(master.key)、内嵌库密码(pgpass)、组件日志(pg-embedded.log)。
	DataDir string

	// PostgreSQL 连接参数。默认内嵌模式：main 启动内嵌 PG 后回填这些字段，
	// store 层 pgxpool/DSN 语义完全不变。显式设置 PGHOST 时为外部库调试模式。
	PGHost     string
	PGPort     string
	PGUser     string
	PGPassword string
	PGDatabase string
	PGSSLMode  string
	PGMaxConns int
	PGMinConns int
	PGExternal bool // true=显式提供 PGHOST，使用外部 PostgreSQL（调试覆盖）

	// 面板主密钥：48 位 A-Za-z0-9（兼容旧版 26 位纯字母）。永不入库。
	MasterKey          string
	MasterKeyGenerated bool // true=本次启动新生成（需单独一行打印一次，重启不再打印）
	MasterKeyLegacy    bool // true=正在使用旧版 26 位字母密钥（兼容模式，建议轮换）

	// Emby / TMDB 可选覆盖值（环境变量优先；未提供时使用数据库系统配置）。
	EmbyURL            string
	EmbyAPIKey         string
	EmbyTemplateUserID string
	TMDBAPIKey         string

	// Webhook 可选覆盖值（求片状态变更通知）。
	WebhookURL string

	// Cookie 是否强制 Secure。默认 false（HTTP 部署）；HTTPS 反向代理部署建议 true。
	SecureCookie bool

	// SchemaFile 可选覆盖：非空时读取该外部文件建表（调试用）；
	// 空=使用二进制内嵌的 deploy/schema.sql（空目录一键启动必须有内嵌 SQL）。
	SchemaFile string
}

// Load 读取配置。无任何必填环境变量：缺失项全部走默认值/内嵌库/数据库配置。
func Load() (*Config, error) {
	c := &Config{
		ListenAddr:         envOr("LISTEN_ADDR", "0.0.0.0:4444"),
		DataDir:            envOr("DATA_DIR", "./data"),
		PGExternal:         strings.TrimSpace(os.Getenv("PGHOST")) != "",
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
		SchemaFile:         strings.TrimSpace(os.Getenv("SCHEMA_FILE")),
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

	if err := c.loadMasterKey(); err != nil {
		return nil, err
	}
	return c, nil
}

// loadMasterKey 主密钥加载优先级：PANEL_MASTER_KEY 环境变量 > $DATA_DIR/master.key >
// 随机生成 48 位并写盘（0600）。文件中的密钥原样使用，不做转义/截断/脱敏。
func (c *Config) loadMasterKey() error {
	if key := strings.TrimSpace(os.Getenv("PANEL_MASTER_KEY")); key != "" {
		return c.acceptMasterKey(key, "PANEL_MASTER_KEY 环境变量")
	}
	path := filepath.Join(c.DataDir, MasterKeyFile)
	b, err := os.ReadFile(path)
	if err == nil {
		key := strings.TrimSpace(string(b))
		if key == "" {
			return fmt.Errorf("主密钥文件 %s 内容为空，请恢复备份或删除该文件后重新生成", path)
		}
		return c.acceptMasterKey(key, "主密钥文件 "+path)
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("读取主密钥文件失败: %w", err)
	}
	// 首次初始化：生成 48 位主密钥并持久化到 master.key（重启后不再打印）。
	if err := os.MkdirAll(c.DataDir, 0700); err != nil {
		return fmt.Errorf("创建数据目录失败: %w", err)
	}
	key, err := GenerateMasterKey()
	if err != nil {
		return fmt.Errorf("生成主密钥失败: %w", err)
	}
	// 文件内容就是 48 位密钥本身：不附加换行、不转义、不截断。
	if err := os.WriteFile(path, []byte(key), 0600); err != nil {
		return fmt.Errorf("写入主密钥文件失败: %w", err)
	}
	c.MasterKey = key
	c.MasterKeyGenerated = true
	return nil
}

// acceptMasterKey 校验并接受外部提供的主密钥（env 或文件）。
// 严格接受 48 位 A-Za-z0-9；兼容旧版 26 位纯字母（存量部署密文仍可解密）。
func (c *Config) acceptMasterKey(key, source string) error {
	switch {
	case ValidMasterKey(key):
		c.MasterKey = key
	case validLegacyKey(key):
		c.MasterKey = key
		c.MasterKeyLegacy = true
	default:
		return fmt.Errorf("%s 提供的主密钥格式非法：必须为恰好 48 位 A-Za-z0-9（兼容旧版 26 位纯字母），不得含符号/空格/换行", source)
	}
	return nil
}

// GenerateMasterKey 使用 crypto/rand 均匀采样生成 48 位 A-Za-z0-9 主密钥。
// 逐字符 rand.Int(62) 无模偏差，绝不使用 math/rand。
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

// ValidMasterKey 校验主密钥格式：恰好 48 位，字符集 A-Za-z0-9。
func ValidMasterKey(k string) bool {
	if len(k) != MasterKeyLen {
		return false
	}
	for i := 0; i < len(k); i++ {
		if !strings.ContainsRune(masterKeyAlphabet, rune(k[i])) {
			return false
		}
	}
	return true
}

// validLegacyKey 旧版 26 位纯字母密钥（仅兼容存量，新生成不使用）。
func validLegacyKey(k string) bool {
	if len(k) != legacyKeyLen {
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

// DSN 组装 PostgreSQL 连接串。内嵌模式下参数由 main 回填（程序内部生成管理）；
// 外部调试模式下来自环境变量。不做任何硬编码凭证。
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
