package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/models"
)

// ImportBatchMeta 导入批次元信息。
type ImportBatchMeta struct {
	Filename       string
	Operator       string
	FailMode       string // skip / rollback
	SyncEmby       bool
	ConflictPolicy string // skip / overwrite_policy / reset_password
}

// CreateImportBatch 创建导入批次并写入逐行结果（同一事务，报告留痕）。
func (s *Store) CreateImportBatch(ctx context.Context, meta ImportBatchMeta, results []models.ImportResult) (int64, error) {
	var batchID int64
	err := s.InTx(ctx, func(tx pgx.Tx) error {
		success, failed, skipped := 0, 0, 0
		for _, r := range results {
			switch r.Status {
			case "success":
				success++
			case "failed":
				failed++
			default:
				skipped++
			}
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO import_batches (filename, operator, total_rows, success_rows, failed_rows,
				skipped_rows, fail_mode, sync_emby, conflict_policy)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id`,
			meta.Filename, meta.Operator, len(results), success, failed, skipped,
			meta.FailMode, meta.SyncEmby, meta.ConflictPolicy).Scan(&batchID); err != nil {
			return err
		}
		for _, r := range results {
			if _, err := tx.Exec(ctx, `
				INSERT INTO import_results (batch_id, line_no, emby_user_id, username, status, reason)
				VALUES ($1,$2,$3,$4,$5,$6)`,
				batchID, r.Line, r.EmbyUserID, r.Username, r.Status, r.Reason); err != nil {
				return err
			}
		}
		return nil
	})
	return batchID, err
}
