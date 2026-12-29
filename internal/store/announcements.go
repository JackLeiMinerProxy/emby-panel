package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/models"
)

const annCols = `id, kind, content, enabled, must_read, version, updated_at`

func scanAnnouncement(row pgx.Row) (*models.Announcement, error) {
	var a models.Announcement
	err := row.Scan(&a.ID, &a.Kind, &a.Content, &a.Enabled, &a.MustRead, &a.Version, &a.UpdatedAt)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return &a, nil
}

// GetAnnouncement 读取指定类型公告（external/internal）。
func (s *Store) GetAnnouncement(ctx context.Context, kind string) (*models.Announcement, error) {
	return scanAnnouncement(s.Pool.QueryRow(ctx,
		`SELECT `+annCols+` FROM announcements WHERE kind=$1`, kind))
}

// ListAnnouncements 读取两条公告（后台编辑页用）。
func (s *Store) ListAnnouncements(ctx context.Context) ([]models.Announcement, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+annCols+` FROM announcements ORDER BY kind DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.Announcement
	for rows.Next() {
		a, err := scanAnnouncement(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// UpdateAnnouncementTx 事务内更新公告：内容变化自动递增版本号，
// 版本更新后所有用户的旧版本阅读记录自然失效（重新弹窗）。
// 仅开关变化不改版本号。
func UpdateAnnouncementTx(ctx context.Context, q querier, kind, content string, enabled, mustRead bool) (*models.Announcement, error) {
	cur, err := scanAnnouncement(q.QueryRow(ctx,
		`SELECT `+annCols+` FROM announcements WHERE kind=$1 FOR UPDATE`, kind))
	if err != nil {
		return nil, err
	}
	newVersion := cur.Version
	if content != cur.Content {
		newVersion++
	}
	if _, err := q.Exec(ctx,
		`UPDATE announcements SET content=$2, enabled=$3, must_read=$4, version=$5, updated_at=now()
		 WHERE id=$1`, cur.ID, content, enabled, mustRead, newVersion); err != nil {
		return nil, err
	}
	cur.Content, cur.Enabled, cur.MustRead, cur.Version = content, enabled, mustRead, newVersion
	return cur, nil
}

// HasRead 后端校验用户是否已阅读指定公告版本（不依赖前端标记）。
func (s *Store) HasRead(ctx context.Context, userID int64, kind string, version int) (bool, error) {
	var n int
	err := s.Pool.QueryRow(ctx,
		`SELECT count(*) FROM announcement_reads WHERE user_id=$1 AND kind=$2 AND version=$3`,
		userID, kind, version).Scan(&n)
	return n > 0, err
}

// MarkRead 关闭弹窗后写入阅读记录（幂等：同版本重复上报不报错）。
func (s *Store) MarkRead(ctx context.Context, userID int64, kind string, version int) error {
	_, err := s.Pool.Exec(ctx,
		`INSERT INTO announcement_reads (user_id, kind, version) VALUES ($1,$2,$3)
		 ON CONFLICT (user_id, kind, version) DO NOTHING`, userID, kind, version)
	return err
}
