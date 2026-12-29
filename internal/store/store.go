// Package store 数据访问层。全部 SQL 使用参数化查询（$1/$2...）防注入；
// 续费、兑换、激活、导入、配额变更等业务全部走事务。
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"embypanel/deploy"
	"embypanel/internal/config"
	"embypanel/internal/models"
)

// querier 抽象 *pgxpool.Pool 与 pgx.Tx 的公共方法，
// 使同一套数据访问函数既能独立执行也能在事务内执行。
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Store 持有连接池。
type Store struct {
	Pool *pgxpool.Pool
}

// New 建立连接池（内置连接池参数：最大/最小连接、连接寿命、空闲回收、健康检查）。
func New(ctx context.Context, cfg *config.Config) (*Store, error) {
	poolCfg, err := pgxpool.ParseConfig(cfg.DSN())
	if err != nil {
		return nil, fmt.Errorf("解析数据库连接配置失败: %w", err)
	}
	poolCfg.MaxConns = int32(cfg.PGMaxConns)
	poolCfg.MinConns = int32(cfg.PGMinConns)
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.HealthCheckPeriod = time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("创建连接池失败: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("数据库连接失败: %w", err)
	}
	return &Store{Pool: pool}, nil
}

// Close 关闭连接池。
func (s *Store) Close() { s.Pool.Close() }

// InitSchema 执行建表脚本（幂等）。
// path 为空 = 使用二进制内嵌的 deploy.SchemaSQL（零配置空目录启动）；
// 非空 = 读取外部文件（SCHEMA_FILE 可选覆盖，调试用）。
func (s *Store) InitSchema(ctx context.Context, path string) error {
	script := deploy.SchemaSQL
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("读取建表脚本失败: %w", err)
		}
		script = string(b)
	}
	if _, err := s.Pool.Exec(ctx, script); err != nil {
		return fmt.Errorf("执行建表脚本失败: %w", err)
	}
	return nil
}

// InTx 在事务中执行 fn；任何错误自动回滚。
func (s *Store) InTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ErrNotFound 通用未找到错误。
var ErrNotFound = errors.New("记录不存在")

func wrapNotFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// ----------------------------------------------------------------------------
// 系统配置
// ----------------------------------------------------------------------------

// GetConfig 读取单个配置项。
func (s *Store) GetConfig(ctx context.Context, key string) (string, error) {
	var v string
	err := s.Pool.QueryRow(ctx, `SELECT value FROM system_config WHERE key=$1`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetConfig 写入配置项（upsert）。
func (s *Store) SetConfig(ctx context.Context, key, value string) error {
	_, err := s.Pool.Exec(ctx,
		`INSERT INTO system_config(key,value,updated_at) VALUES($1,$2,now())
		 ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value, updated_at=now()`, key, value)
	return err
}

// SetConfigTx 事务内写入配置项（upsert）。月度重置标记与重置操作同事务提交（L2）。
func SetConfigTx(ctx context.Context, q querier, key, value string) error {
	_, err := q.Exec(ctx,
		`INSERT INTO system_config(key,value,updated_at) VALUES($1,$2,now())
		 ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value, updated_at=now()`, key, value)
	return err
}

// ErrUsernameTaken 用户名已被占用（大小写不敏感唯一索引冲突，M17）。
var ErrUsernameTaken = errors.New("用户名已被占用，请更换")

// BizConfig 业务配置快照（数据库值优先，环境变量兜底在应用层合并）。
type BizConfig struct {
	EmbyURL                    string
	EmbyAPIKey                 string
	EmbyTemplateUserID         string
	TMDBAPIKey                 string
	WebhookURL                 string
	MonthlyDefaultQuota        int
	FirstGiftQuota             int
	ExpiryThresholdDays        int
	ExpireCheckIntervalMinutes int
	RateLimitPerMinute         int
	SessionTTLHours            int
	CSVFieldMap                map[string]string // 规范字段名 → 实际 CSV 表头别名
}

// LoadBizConfig 读取全部业务配置并解析数值（非法值回退默认）。
func (s *Store) LoadBizConfig(ctx context.Context) (*BizConfig, error) {
	rows, err := s.Pool.Query(ctx, `SELECT key, value FROM system_config`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		m[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	bc := &BizConfig{
		EmbyURL:                    m["emby_url"],
		EmbyAPIKey:                 m["emby_api_key"],
		EmbyTemplateUserID:         m["emby_template_user_id"],
		TMDBAPIKey:                 m["tmdb_api_key"],
		WebhookURL:                 m["webhook_url"],
		MonthlyDefaultQuota:        atoiDef(m["monthly_default_quota"], 3),
		FirstGiftQuota:             atoiDef(m["first_gift_quota"], 2),
		ExpiryThresholdDays:        atoiDef(m["expiry_threshold_days"], 7),
		ExpireCheckIntervalMinutes: atoiDef(m["expire_check_interval_minutes"], 60),
		RateLimitPerMinute:         atoiDef(m["rate_limit_per_minute"], 30),
		SessionTTLHours:            atoiDef(m["session_ttl_hours"], 168),
		CSVFieldMap:                map[string]string{},
	}
	if bc.ExpireCheckIntervalMinutes < 1 {
		bc.ExpireCheckIntervalMinutes = 60
	}
	if bc.RateLimitPerMinute < 1 {
		bc.RateLimitPerMinute = 30
	}
	if raw := m["csv_field_map"]; raw != "" {
		_ = json.Unmarshal([]byte(raw), &bc.CSVFieldMap)
	}
	return bc, nil
}

func atoiDef(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil && n >= 0 {
		return n
	}
	return def
}

// ----------------------------------------------------------------------------
// 本地管理员
// ----------------------------------------------------------------------------

const adminCols = `id, username, password_hash, display_name, created_at`

func scanAdmin(row pgx.Row) (*models.Admin, error) {
	var a models.Admin
	err := row.Scan(&a.ID, &a.Username, &a.PasswordHash, &a.DisplayName, &a.CreatedAt)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return &a, nil
}

// AdminByUsername 按用户名查管理员（用户名大小写不敏感）。
func (s *Store) AdminByUsername(ctx context.Context, username string) (*models.Admin, error) {
	return scanAdmin(s.Pool.QueryRow(ctx,
		`SELECT `+adminCols+` FROM admins WHERE lower(username)=lower($1)`, username))
}

// AdminByID 按 ID 查管理员。
func (s *Store) AdminByID(ctx context.Context, id int64) (*models.Admin, error) {
	return scanAdmin(s.Pool.QueryRow(ctx, `SELECT `+adminCols+` FROM admins WHERE id=$1`, id))
}

// AdminCount 管理员数量（启动时判定是否需要 /setup 引导）。
func (s *Store) AdminCount(ctx context.Context) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM admins`).Scan(&n)
	return n, err
}

// SetupFirstAdmin /setup 引导页创建首位管理员（仅管理员表为空时允许）。
// 咨询事务锁 + 空表检查防并发重复创建；同事务置 setup_done=1 并写审计。
// 返回 created=false 表示已被其他请求初始化（调用方应提示直接登录）。
func (s *Store) SetupFirstAdmin(ctx context.Context, username, passwordHash, ip string) (bool, error) {
	created := false
	err := s.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('embypanel_setup'))`); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM admins`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO admins(username,password_hash,display_name) VALUES($1,$2,'首位管理员')`,
			username, passwordHash); err != nil {
			return err
		}
		if err := SetConfigTx(ctx, tx, "setup_done", "1"); err != nil {
			return err
		}
		if err := AuditTx(ctx, tx, models.AuditLog{
			ActorType: "system", ActorName: username,
			Action: "admin_setup", TargetType: "admin", TargetID: username,
			Detail: "通过 /setup 创建首位管理员", IP: ip,
		}); err != nil {
			return err
		}
		created = true
		return nil
	})
	return created, err
}

// UpdateAdminPassword 修改管理员密码哈希。
func (s *Store) UpdateAdminPassword(ctx context.Context, id int64, hash string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE admins SET password_hash=$2 WHERE id=$1`, id, hash)
	return err
}
