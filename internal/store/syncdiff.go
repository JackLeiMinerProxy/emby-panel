package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/models"
)

// ReplaceDiffs 用最新一次同步结果替换未处理差异（已处理历史保留）。
// sync_diffs 是工作表而非审计表，允许清理未处理的过期差异。
func (s *Store) ReplaceDiffs(ctx context.Context, diffs []models.SyncDiff) error {
	return s.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM sync_diffs WHERE handled=FALSE`); err != nil {
			return err
		}
		for _, d := range diffs {
			if _, err := tx.Exec(ctx, `
				INSERT INTO sync_diffs (run_at, kind, emby_user_id, emby_name, emby_avatar,
					is_admin_emby, local_user_id, local_name, changes)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
				d.RunAt, d.Kind, d.EmbyUserID, d.EmbyName, d.EmbyAvatar,
				d.IsAdminEmby, d.LocalUserID, d.LocalName, d.Changes); err != nil {
				return err
			}
		}
		return nil
	})
}

const diffCols = `id, run_at, kind, emby_user_id, emby_name, emby_avatar, is_admin_emby,
	local_user_id, local_name, changes, handled, handled_action`

func scanDiff(row pgx.Row) (*models.SyncDiff, error) {
	var d models.SyncDiff
	err := row.Scan(&d.ID, &d.RunAt, &d.Kind, &d.EmbyUserID, &d.EmbyName, &d.EmbyAvatar,
		&d.IsAdminEmby, &d.LocalUserID, &d.LocalName, &d.Changes, &d.Handled, &d.HandledAction)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return &d, nil
}

// ListDiffs 查询差异；unhandledOnly=true 只返回未处理。
func (s *Store) ListDiffs(ctx context.Context, unhandledOnly bool) ([]models.SyncDiff, error) {
	cond := "1=1"
	if unhandledOnly {
		cond = "handled=FALSE"
	}
	rows, err := s.Pool.Query(ctx,
		`SELECT `+diffCols+` FROM sync_diffs WHERE `+cond+` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.SyncDiff
	for rows.Next() {
		d, err := scanDiff(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// DiffByIDTx 事务内加锁读取差异条目。
func DiffByIDTx(ctx context.Context, q querier, id int64) (*models.SyncDiff, error) {
	return scanDiff(q.QueryRow(ctx, `SELECT `+diffCols+` FROM sync_diffs WHERE id=$1 FOR UPDATE`, id))
}

// MarkDiffHandledTx 标记差异已处理（merge/ignore/archive）。
func MarkDiffHandledTx(ctx context.Context, q querier, id int64, action string) error {
	_, err := q.Exec(ctx,
		`UPDATE sync_diffs SET handled=TRUE, handled_action=$2 WHERE id=$1`, id, action)
	return err
}

// LastSyncRun 最近一次同步时间（无记录返回零值）。
func (s *Store) LastSyncRun(ctx context.Context) (time.Time, error) {
	var t time.Time
	err := s.Pool.QueryRow(ctx, `SELECT COALESCE(max(run_at), 'epoch'::timestamptz) FROM sync_diffs`).Scan(&t)
	if t.Year() <= 1970 {
		return time.Time{}, err
	}
	return t, err
}
