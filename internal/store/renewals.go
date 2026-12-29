package store

import (
	"context"

	"embypanel/internal/models"
)

// addRenewalTx 事务内追加续费/兑换台账（只增不改）。
func addRenewalTx(ctx context.Context, q querier, r models.Renewal) error {
	_, err := q.Exec(ctx, `
		INSERT INTO renewals (user_id, operator, kind, package_days, old_expire_at, new_expire_at, code, note)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		r.UserID, r.Operator, r.Kind, r.PackageDays, r.OldExpireAt, r.NewExpireAt, r.Code, r.Note)
	return err
}

// AddRenewal 独立追加台账（批量操作等场景）。
func (s *Store) AddRenewal(ctx context.Context, r models.Renewal) error {
	return addRenewalTx(ctx, s.Pool, r)
}

// AddRenewalTx 事务内追加台账（供处理器在业务事务中留痕）。
func AddRenewalTx(ctx context.Context, q querier, r models.Renewal) error {
	return addRenewalTx(ctx, q, r)
}

// ListRenewals 分页查询台账；userID=0 表示全部用户。
func (s *Store) ListRenewals(ctx context.Context, userID int64, page, size int) ([]models.Renewal, int, error) {
	cond, args := "1=1", []any{}
	if userID > 0 {
		cond, args = "r.user_id=$1", []any{userID}
	}
	var total int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM renewals r WHERE `+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	page, size = normalizePage(page, size)
	args = append(args, size, (page-1)*size)
	rows, err := s.Pool.Query(ctx, `
		SELECT r.id, r.user_id, u.username, r.operator, r.kind, r.package_days,
		       r.old_expire_at, r.new_expire_at, r.code, r.note, r.created_at
		FROM renewals r LEFT JOIN users u ON u.id=r.user_id
		WHERE `+cond+` ORDER BY r.id DESC LIMIT $`+itoa(len(args)-1)+` OFFSET $`+itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []models.Renewal
	for rows.Next() {
		var r models.Renewal
		if err := rows.Scan(&r.ID, &r.UserID, &r.Username, &r.Operator, &r.Kind, &r.PackageDays,
			&r.OldExpireAt, &r.NewExpireAt, &r.Code, &r.Note, &r.CreatedAt); err != nil {
			return nil, 0, err
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// AllRenewals 导出用（上限 10 万行，防止超大导出拖垮服务）。
func (s *Store) AllRenewals(ctx context.Context) ([]models.Renewal, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT r.id, r.user_id, u.username, r.operator, r.kind, r.package_days,
		       r.old_expire_at, r.new_expire_at, r.code, r.note, r.created_at
		FROM renewals r LEFT JOIN users u ON u.id=r.user_id
		ORDER BY r.id DESC LIMIT 100000`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.Renewal
	for rows.Next() {
		var r models.Renewal
		if err := rows.Scan(&r.ID, &r.UserID, &r.Username, &r.Operator, &r.Kind, &r.PackageDays,
			&r.OldExpireAt, &r.NewExpireAt, &r.Code, &r.Note, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
