// Package db 内嵌 PostgreSQL 生命周期管理（零配置一键启动）。
//
// 使用 github.com/fergusstrange/embedded-postgres 在进程内拉起 PostgreSQL：
//   - 数据目录固定 $DATA_DIR/pg（持久化，重启自动复用，数据不丢）；
//   - 二进制缓存/解压目录 $DATA_DIR/pg-bin（不写系统临时目录；离线部署可预置
//     pg-bin/bin/ 目录跳过联网下载）；
//   - 运行目录 $DATA_DIR/pg-runtime（组件每次 Start 会清空重建，绝不存放数据）；
//   - 端口固定 5432：被占用时组件直接报错退出，不静默换端口；
//   - 首次启动自动 initdb → 建用户 embypanel → 建库 embypanel；
//   - 内嵌库密码随机生成保存 $DATA_DIR/pgpass（0600），日志绝不打印密码；
//   - 组件日志写 $DATA_DIR/pg-embedded.log，避免混入 stdout（主密钥打印行必须纯净）；
//   - 监听 127.0.0.1，仅本机面板进程可连接。
//
// 版本固定 PostgreSQL 16：组件按数据目录 PG_VERSION 前缀判断可复用性，
// 擅自升级版本常量会导致数据目录被判定不可复用而重建，切勿随意改动。
// store 层 pgxpool/SQL/事务/FOR UPDATE/$1 占位符完全不变。
package db

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"

	"embypanel/internal/config"
)

const (
	pgPort     = 5432 // 固定端口：被占用则报错退出（组件内置预检），不静默换端口
	pgUser     = "embypanel"
	pgDatabase = "embypanel"
)

// Embedded 持有内嵌 PG 实例与组件日志文件句柄。
type Embedded struct {
	pg  *embeddedpostgres.EmbeddedPostgres
	log *os.File
}

// StartEmbedded 启动内嵌 PostgreSQL 并等待 ready（健康检查通过才返回），
// 成功后把连接参数回填到 cfg —— store.New 仍用 cfg.DSN()，语义不变。
// 首次启动需要联网下载 PG 二进制（Maven Central，可用 PG_BINARY_REPOSITORY_URL
// 换镜像/代理）；离线环境请预置 $DATA_DIR/pg-bin/bin/ 目录。
func StartEmbedded(cfg *config.Config) (*Embedded, error) {
	dataDir := cfg.DataDir
	pgData := filepath.Join(dataDir, "pg")
	pgBin := filepath.Join(dataDir, "pg-bin")
	pgRuntime := filepath.Join(dataDir, "pg-runtime")
	for _, d := range []string{dataDir, pgBin, pgRuntime} {
		if err := os.MkdirAll(d, 0700); err != nil {
			return nil, fmt.Errorf("创建目录失败: %w", err)
		}
	}

	password, err := loadOrCreatePGPassword(filepath.Join(dataDir, "pgpass"))
	if err != nil {
		return nil, err
	}

	// 组件日志独立成文件：stdout 只保留面板自身日志与一次性主密钥打印行。
	logPath := filepath.Join(dataDir, "pg-embedded.log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, fmt.Errorf("打开内嵌数据库日志失败: %w", err)
	}

	ec := embeddedpostgres.DefaultConfig().
		Version(embeddedpostgres.V16).
		Port(pgPort).
		Username(pgUser).
		Password(password).
		Database(pgDatabase).
		Encoding("UTF8").
		Locale("C").
		RuntimePath(pgRuntime).
		DataPath(pgData).
		BinariesPath(pgBin).
		CachePath(pgBin).
		StartTimeout(120 * time.Second).
		Logger(lf).
		StartParameters(map[string]string{
			"listen_addresses": "127.0.0.1", // 仅本机可连，杜绝外部直连内嵌库
			"max_connections":  "100",
		})
	if repo := strings.TrimSpace(os.Getenv("PG_BINARY_REPOSITORY_URL")); repo != "" {
		ec = ec.BinaryRepositoryURL(repo)
	}

	pg := embeddedpostgres.NewDatabase(ec)
	if err := pg.Start(); err != nil {
		_ = lf.Close()
		return nil, fmt.Errorf("内嵌 PostgreSQL 启动失败（详见 %s；端口 5432 被占用会直接报错；首次启动需联网下载二进制，离线环境请预置 %s/bin）: %w",
			logPath, pgBin, err)
	}

	// 回填连接参数：内嵌库连接信息由程序内部生成管理，用户无需配置。
	cfg.PGHost = "127.0.0.1"
	cfg.PGPort = fmt.Sprintf("%d", pgPort)
	cfg.PGUser = pgUser
	cfg.PGPassword = password
	cfg.PGDatabase = pgDatabase
	cfg.PGSSLMode = "disable"
	return &Embedded{pg: pg, log: lf}, nil
}

// Stop 优雅停止内嵌 PG（pg_ctl stop -w，等待会话结束）。
// 调用顺序约定：先停 HTTP 服务、关闭连接池，再停 PG。
func (e *Embedded) Stop() error {
	if e == nil {
		return nil
	}
	err := e.pg.Stop()
	if e.log != nil {
		_ = e.log.Close()
	}
	return err
}

// loadOrCreatePGPassword 读取/生成内嵌库密码（0600，绝不打印日志）。
// 密码与 initdb 时设置的必须一致：删除 pgpass 但保留 pg 数据目录会导致认证失败，
// 两者要么都保留、要么都删除（删除数据目录=清空面板数据，慎用）。
func loadOrCreatePGPassword(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err == nil {
		pw := strings.TrimSpace(string(b))
		if pw == "" {
			return "", fmt.Errorf("内嵌数据库密码文件 %s 内容为空", path)
		}
		return pw, nil
	}
	if !os.IsNotExist(err) {
		return "", fmt.Errorf("读取内嵌数据库密码文件失败: %w", err)
	}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	var sb strings.Builder
	for i := 0; i < 32; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		sb.WriteByte(alphabet[n.Int64()])
	}
	pw := sb.String()
	if err := os.WriteFile(path, []byte(pw), 0600); err != nil {
		return "", fmt.Errorf("写入内嵌数据库密码文件失败: %w", err)
	}
	return pw, nil
}
