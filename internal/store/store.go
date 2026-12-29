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

// InitSchema 执行建表脚本（幂等）。脚本来自 deploy/schema.sql。
func (s *Store) InitSchema(ctx context.Context, path string) error {
	sqlBytes, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取建表脚本失败: %w", err)
	}
	if _, err := s.Pool.Exec(ctx, string(sqlBytes)); err != nil {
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

// EnsureBootstrapAdmin 首次启动且无任何管理员时创建初始管理员。
// 返回 created=true 表示本次创建（调用方应提示尽快修改密码）。
func (s *Store) EnsureBootstrapAdmin(ctx context.Context, username, passwordHash string) (bool, error) {
	var n int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM admins`).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return false, nil
	}
	_, err := s.Pool.Exec(ctx,
		`INSERT INTO admins(username,password_hash,display_name) VALUES($1,$2,'初始管理员')
		 ON CONFLICT(username) DO NOTHING`, username, passwordHash)
	return err == nil, err
}

// UpdateAdminPassword 修改管理员密码哈希。
func (s *Store) UpdateAdminPassword(ctx context.Context, id int64, hash string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE admins SET password_hash=$2 WHERE id=$1`, id, hash)
	return err
}
