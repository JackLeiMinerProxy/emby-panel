package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/models"
)

// userCols 用户表全部列（顺序与 scanUser 严格对应）。
const userCols = `id, emby_user_id, username, avatar_url, is_admin_emby, is_whitelist,
	max_stream, monthly_request_quota, monthly_request_used, gift_balance, is_first_gifted,
	expire_at, local_password_hash, encrypted_password, status, ban_note, note,
	first_gifted_at, created_at, updated_at`

func scanUser(row pgx.Row) (*models.User, error) {
	var u models.User
	err := row.Scan(&u.ID, &u.EmbyUserID, &u.Username, &u.AvatarURL, &u.IsAdminEmby,
		&u.IsWhitelist, &u.MaxStream, &u.MonthlyRequestQuota, &u.MonthlyRequestUsed,
		&u.GiftBalance, &u.IsFirstGifted, &u.ExpireAt, &u.LocalPasswordHash,
		&u.EncryptedPassword, &u.Status, &u.BanNote, &u.Note, &u.FirstGiftedAt,
		&u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	fillComputed(&u)
	return &u, nil
}

// fillComputed 计算剩余天数（白名单固定 -1 表示永不过期）。
func fillComputed(u *models.User) {
	if u.IsWhitelist {
		u.RemainingDays = -1
		return
	}
	if u.ExpireAt == nil {
		u.RemainingDays = 0
		return
	}
	d := time.Until(*u.ExpireAt).Hours() / 24
	if d < 0 {
		u.RemainingDays = 0
	} else {
		u.RemainingDays = int(d)
	}
}

// UserByID 按面板 ID 查用户。
func (s *Store) UserByID(ctx context.Context, id int64) (*models.User, error) {
	return scanUser(s.Pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id=$1`, id))
}

// UserByEmbyID 按 Emby UserId 查用户。
func (s *Store) UserByEmbyID(ctx context.Context, embyID string) (*models.User, error) {
	return scanUser(s.Pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE emby_user_id=$1`, embyID))
}

// UserByUsername 按用户名查用户（大小写不敏感，与 Emby 登录习惯一致）。
func (s *Store) UserByUsername(ctx context.Context, username string) (*models.User, error) {
	return scanUser(s.Pool.QueryRow(ctx,
		`SELECT `+userCols+` FROM users WHERE lower(username)=lower($1)`, username))
}

// userByIDTx 事务内加行锁读取用户（防并发修改）。
func userByIDTx(ctx context.Context, q querier, id int64) (*models.User, error) {
	return scanUser(q.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id=$1 FOR UPDATE`, id))
}

// UserFilter 用户列表过滤条件。
type UserFilter struct {
	Query     string // 用户名 / Emby ID 模糊匹配
	Status    string // active/disabled/archived，空=全部
	Whitelist string // "1"=仅白名单 "0"=仅非白名单，空=全部
	Page      int
	PageSize  int
}

// ListUsers 分页查询用户。
func (s *Store) ListUsers(ctx context.Context, f UserFilter) ([]models.User, int, error) {
	where := []string{"1=1"}
	args := []any{}
	if f.Query != "" {
		args = append(args, "%"+f.Query+"%")
		n := len(args)
		// pgx 允许同一参数编号被重复引用
		where = append(where, fmt.Sprintf(
			"(username ILIKE '%%' || $%d || '%%' OR emby_user_id ILIKE '%%' || $%d || '%%')", n, n))
	}
	if f.Status != "" {
		args = append(args, f.Status)
		where = append(where, fmt.Sprintf("status=$%d", len(args)))
	}
	if f.Whitelist == "1" {
		where = append(where, "is_whitelist=TRUE")
	} else if f.Whitelist == "0" {
		where = append(where, "is_whitelist=FALSE")
	}
	cond := strings.Join(where, " AND ")

	var total int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE `+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	page, size := normalizePage(f.Page, f.PageSize)
	args = append(args, size, (page-1)*size)
	rows, err := s.Pool.Query(ctx,
		`SELECT `+userCols+` FROM users WHERE `+cond+
			fmt.Sprintf(` ORDER BY id DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []models.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *u)
	}
	return out, total, rows.Err()
}

func normalizePage(page, size int) (int, int) {
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 200 {
		size = 20
	}
	return page, size
}

// CreateUser 插入用户并返回 ID。
func (s *Store) CreateUser(ctx context.Context, u *models.User) (int64, error) {
	return createUserTx(ctx, s.Pool, u)
}

func createUserTx(ctx context.Context, q querier, u *models.User) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, `
		INSERT INTO users (emby_user_id, username, avatar_url, is_admin_emby, is_whitelist,
			max_stream, monthly_request_quota, monthly_request_used, gift_balance, is_first_gifted,
			expire_at, local_password_hash, encrypted_password, status, ban_note, note, first_gifted_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
		RETURNING id`,
		u.EmbyUserID, u.Username, u.AvatarURL, u.IsAdminEmby, u.IsWhitelist,
		u.MaxStream, u.MonthlyRequestQuota, u.MonthlyRequestUsed, u.GiftBalance, u.IsFirstGifted,
		u.ExpireAt, u.LocalPasswordHash, u.EncryptedPassword, u.Status, u.BanNote, u.Note,
		u.FirstGiftedAt).Scan(&id)
	return id, err
}

// CreateUserTx 事务内插入用户并返回 ID（对外导出供处理器在业务事务中使用）。
func CreateUserTx(ctx context.Context, q querier, u *models.User) (int64, error) {
	return createUserTx(ctx, q, u)
}

// SaveUserTx 事务内更新用户全部可变字段（调用方必须先加行锁读取再修改）。
func SaveUserTx(ctx context.Context, q querier, u *models.User) error {
	_, err := q.Exec(ctx, `
		UPDATE users SET username=$2, avatar_url=$3, is_admin_emby=$4, is_whitelist=$5,
			max_stream=$6, monthly_request_quota=$7, monthly_request_used=$8, gift_balance=$9,
			is_first_gifted=$10, expire_at=$11, local_password_hash=$12, encrypted_password=$13,
			status=$14, ban_note=$15, note=$16, first_gifted_at=$17, updated_at=now()
		WHERE id=$1`,
		u.ID, u.Username, u.AvatarURL, u.IsAdminEmby, u.IsWhitelist,
		u.MaxStream, u.MonthlyRequestQuota, u.MonthlyRequestUsed, u.GiftBalance,
		u.IsFirstGifted, u.ExpireAt, u.LocalPasswordHash, u.EncryptedPassword,
		u.Status, u.BanNote, u.Note, u.FirstGiftedAt)
	return err
}

// UserByEmbyIDTx 事务内按 Emby UserId 查用户（未找到返回 ErrNotFound）。
func UserByEmbyIDTx(ctx context.Context, q querier, embyID string) (*models.User, error) {
	return scanUser(q.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE emby_user_id=$1`, embyID))
}

// UserByIDTx 事务内加行锁读取用户（对外导出供处理器使用）。
func UserByIDTx(ctx context.Context, q querier, id int64) (*models.User, error) {
	return userByIDTx(ctx, q, id)
}

// SetLocalHashTx 仅更新本地 bcrypt 哈希（Emby 密码重置后同步登录凭证；
// 不触碰 encrypted_password——它只保存面板侧设置的明文密文）。
func SetLocalHashTx(ctx context.Context, q querier, userID int64, hash string) error {
	_, err := q.Exec(ctx,
		`UPDATE users SET local_password_hash=$2, updated_at=now() WHERE id=$1`, userID, hash)
	return err
}

// UpdateBasicInfoTx 同步专用：只更新 Emby 基础信息，绝不触碰本地业务字段。
func UpdateBasicInfoTx(ctx context.Context, q querier, id int64, username, avatar string, isAdminEmby bool) error {
	_, err := q.Exec(ctx,
		`UPDATE users SET username=$2, avatar_url=$3, is_admin_emby=$4, updated_at=now() WHERE id=$1`,
		id, username, avatar, isAdminEmby)
	return err
}

// GrantFirstGiftTx 一次性首次赠送：仅当 is_first_gifted=false 时发放，保证只发一次。
// 返回是否实际发放。
func GrantFirstGiftTx(ctx context.Context, q querier, userID int64, gift int) (bool, error) {
	if gift <= 0 {
		// 赠送额度配置为 0 也要打标，避免以后配置调大时补发
		tag, err := q.Exec(ctx,
			`UPDATE users SET is_first_gifted=TRUE, first_gifted_at=now() WHERE id=$1 AND is_first_gifted=FALSE`, userID)
		return tag.RowsAffected() > 0, err
	}
	now := time.Now()
	tag, err := q.Exec(ctx,
		`UPDATE users SET gift_balance=gift_balance+$2, is_first_gifted=TRUE, first_gifted_at=$3
		 WHERE id=$1 AND is_first_gifted=FALSE`, userID, gift, now)
	return tag.RowsAffected() > 0, err
}

// RenewUserTx 续费：在原到期时间上叠加时长（已过期则从当前时间起算），不覆盖。
// 事务内调用；返回旧/新到期时间。
func RenewUserTx(ctx context.Context, q querier, userID int64, days int, operator, kind, code, note string) (*time.Time, *time.Time, error) {
	u, err := userByIDTx(ctx, q, userID)
	if err != nil {
		return nil, nil, err
	}
	old := u.ExpireAt
	base := time.Now()
	if old != nil && old.After(base) {
		base = *old
	}
	newExp := base.AddDate(0, 0, days)
	u.ExpireAt = &newExp
	if err := SaveUserTx(ctx, q, u); err != nil {
		return nil, nil, err
	}
	if err := addRenewalTx(ctx, q, models.Renewal{
		UserID: userID, Operator: operator, Kind: kind, PackageDays: days,
		OldExpireAt: old, NewExpireAt: &newExp, Code: code, Note: note,
	}); err != nil {
		return nil, nil, err
	}
	return old, &newExp, nil
}

// SetPasswordDualTx 强制双存：bcrypt 哈希 + AES-GCM 密文同时写入（事务内）。
func SetPasswordDualTx(ctx context.Context, q querier, userID int64, hash, encrypted string) error {
	_, err := q.Exec(ctx,
		`UPDATE users SET local_password_hash=$2, encrypted_password=$3, updated_at=now() WHERE id=$1`,
		userID, hash, encrypted)
	return err
}

// ExpireSweep 到期检测：仅非白名单、active、已到期的用户置为 disabled。
// 返回受影响用户（供调用方同步禁用 Emby）。白名单完全跳过。
func (s *Store) ExpireSweep(ctx context.Context) ([]models.User, error) {
	rows, err := s.Pool.Query(ctx, `
		UPDATE users SET status='disabled', updated_at=now()
		WHERE is_whitelist=FALSE AND status='active'
		  AND expire_at IS NOT NULL AND expire_at <= now()
		RETURNING `+userCols)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// ResetMonthlyUsage 每月 1 号：逐个将全部用户当月已用求片计数清零。
// 在单个事务内逐行执行，保证原子性；赠送余额与 is_first_gifted 不受影响
// （首次赠送是一次性的，月度重置不会重复发放）。
func (s *Store) ResetMonthlyUsage(ctx context.Context) (int, error) {
	count := 0
	err := s.InTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id FROM users WHERE monthly_request_used > 0 ORDER BY id`)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.Exec(ctx,
				`UPDATE users SET monthly_request_used=0, updated_at=now() WHERE id=$1`, id); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	return count, err
}

// AllUsers 导出/同步用：读取全部用户（不分页）。
func (s *Store) AllUsers(ctx context.Context) ([]models.User, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+userCols+` FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}
