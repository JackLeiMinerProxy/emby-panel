package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/models"
)

// ErrCardInvalid 卡密无效/已使用/已作废的统一对外错误（不泄露内部状态细节）。
var ErrCardInvalid = errors.New("卡密无效、已使用或已作废")

const cardCols = `id, code, valid_days, status, created_by, used_by_user_id, used_at,
	voided_at, void_reason, created_at`

func scanCard(row pgx.Row) (*models.Card, error) {
	var c models.Card
	err := row.Scan(&c.ID, &c.Code, &c.ValidDays, &c.Status, &c.CreatedBy,
		&c.UsedByUserID, &c.UsedAt, &c.VoidedAt, &c.VoidReason, &c.CreatedAt)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return &c, nil
}

// CreateCardsTx 事务内批量写入卡密。code 唯一约束兜底防重。
func CreateCardsTx(ctx context.Context, q querier, codes []string, days int, createdBy string) error {
	for _, code := range codes {
		if _, err := q.Exec(ctx,
			`INSERT INTO redeem_codes (code, valid_days, status, created_by) VALUES ($1,$2,'unused',$3)`,
			code, days, createdBy); err != nil {
			return err
		}
	}
	return nil
}

// ListCards 分页查询卡密；status 空=全部。联表显示兑换用户名。
func (s *Store) ListCards(ctx context.Context, status string, page, size int) ([]models.Card, int, error) {
	cond, args := "1=1", []any{}
	if status != "" {
		cond, args = "c.status=$1", []any{status}
	}
	var total int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM redeem_codes c WHERE `+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	page, size = normalizePage(page, size)
	args = append(args, size, (page-1)*size)
	rows, err := s.Pool.Query(ctx, `
		SELECT c.id, c.code, c.valid_days, c.status, c.created_by, c.used_by_user_id, c.used_at,
		       c.voided_at, c.void_reason, c.created_at, COALESCE(u.username,'')
		FROM redeem_codes c LEFT JOIN users u ON u.id=c.used_by_user_id
		WHERE `+cond+` ORDER BY c.id DESC LIMIT $`+itoa(len(args)-1)+` OFFSET $`+itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []models.Card
	for rows.Next() {
		var c models.Card
		if err := rows.Scan(&c.ID, &c.Code, &c.ValidDays, &c.Status, &c.CreatedBy,
			&c.UsedByUserID, &c.UsedAt, &c.VoidedAt, &c.VoidReason, &c.CreatedAt, &c.UsedByUsername); err != nil {
			return nil, 0, err
		}
		out = append(out, c)
	}
	return out, total, rows.Err()
}

// CardByCode 按卡密码查询（激活预检用）。
func (s *Store) CardByCode(ctx context.Context, code string) (*models.Card, error) {
	return scanCard(s.Pool.QueryRow(ctx, `SELECT `+cardCols+` FROM redeem_codes WHERE code=$1`, code))
}

// RedeemCardTx 事务内兑换卡密：FOR UPDATE 行锁 + 状态校验，防止并发重复兑换。
// 成功返回卡密（含实际绑定天数 valid_days，兑换时长以它为准）。
func RedeemCardTx(ctx context.Context, q querier, code string, userID int64) (*models.Card, error) {
	c, err := scanCard(q.QueryRow(ctx,
		`SELECT `+cardCols+` FROM redeem_codes WHERE code=$1 FOR UPDATE`, code))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrCardInvalid
		}
		return nil, err
	}
	if c.Status != models.CardUnused {
		return nil, ErrCardInvalid
	}
	now := time.Now()
	if _, err := q.Exec(ctx,
		`UPDATE redeem_codes SET status='used', used_by_user_id=$2, used_at=$3 WHERE id=$1`,
		c.ID, userID, now); err != nil {
		return nil, err
	}
	c.Status = models.CardUsed
	c.UsedByUserID = &userID
	c.UsedAt = &now
	return c, nil
}

// VoidCardsTx 事务内批量作废：仅未使用的卡密可作废。返回实际作废数量。
// L1：与审计写入同事务提交，避免作废成功但审计丢失。
func VoidCardsTx(ctx context.Context, q querier, ids []int64, reason string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	tag, err := q.Exec(ctx,
		`UPDATE redeem_codes SET status='void', voided_at=now(), void_reason=$2
		 WHERE id=ANY($1) AND status='unused'`, ids, reason)
	return int(tag.RowsAffected()), err
}

// CountCardsByStatus 统计各状态卡密数量（仪表盘用）。
func (s *Store) CountCardsByStatus(ctx context.Context) (map[string]int, error) {
	rows, err := s.Pool.Query(ctx, `SELECT status, count(*) FROM redeem_codes GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]int{models.CardUnused: 0, models.CardUsed: 0, models.CardVoid: 0}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		m[st] = n
	}
	return m, rows.Err()
}

// AllCards 导出用。
func (s *Store) AllCards(ctx context.Context) ([]models.Card, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT c.id, c.code, c.valid_days, c.status, c.created_by, c.used_by_user_id, c.used_at,
		       c.voided_at, c.void_reason, c.created_at, COALESCE(u.username,'')
		FROM redeem_codes c LEFT JOIN users u ON u.id=c.used_by_user_id
		ORDER BY c.id DESC LIMIT 100000`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.Card
	for rows.Next() {
		var c models.Card
		if err := rows.Scan(&c.ID, &c.Code, &c.ValidDays, &c.Status, &c.CreatedBy,
			&c.UsedByUserID, &c.UsedAt, &c.VoidedAt, &c.VoidReason, &c.CreatedAt, &c.UsedByUsername); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
