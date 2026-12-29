package store

import (
	"context"
	"log"

	"embypanel/internal/models"
)

// 审计日志只增不删：本包不提供任何 DELETE / UPDATE audit_logs 的函数。

// Audit 写入一条审计日志（独立执行）。写失败仅记服务日志，不阻断业务，
// 但关键高危路径（解密导出等）使用 AuditTx 与业务同事务，保证必留痕。
func (s *Store) Audit(ctx context.Context, e models.AuditLog) {
	if err := AuditTx(ctx, s.Pool, e); err != nil {
		log.Printf("[audit] 写入审计日志失败 action=%s: %v", e.Action, err)
	}
}

// AuditTx 事务内写入审计日志。
func AuditTx(ctx context.Context, q querier, e models.AuditLog) error {
	_, err := q.Exec(ctx, `
		INSERT INTO audit_logs (actor_type, actor_id, actor_name, action, target_type, target_id, detail, ip)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		e.ActorType, e.ActorID, e.ActorName, e.Action, e.TargetType, e.TargetID, e.Detail, e.IP)
	return err
}

// AuditFilter 审计日志过滤。
type AuditFilter struct {
	Action    string
	ActorType string
	Page      int
	PageSize  int
}

// ListAudit 分页查询审计日志。
func (s *Store) ListAudit(ctx context.Context, f AuditFilter) ([]models.AuditLog, int, error) {
	where, args := "1=1", []any{}
	if f.Action != "" {
		args = append(args, f.Action)
		where += " AND action=$" + itoa(len(args))
	}
	if f.ActorType != "" {
		args = append(args, f.ActorType)
		where += " AND actor_type=$" + itoa(len(args))
	}
	var total int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	page, size := normalizePage(f.Page, f.PageSize)
	args = append(args, size, (page-1)*size)
	rows, err := s.Pool.Query(ctx, `
		SELECT id, actor_type, actor_id, actor_name, action, target_type, target_id, detail, ip, created_at
		FROM audit_logs WHERE `+where+` ORDER BY id DESC LIMIT $`+itoa(len(args)-1)+` OFFSET $`+itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []models.AuditLog
	for rows.Next() {
		var e models.AuditLog
		if err := rows.Scan(&e.ID, &e.ActorType, &e.ActorID, &e.ActorName, &e.Action,
			&e.TargetType, &e.TargetID, &e.Detail, &e.IP, &e.CreatedAt); err != nil {
			return nil, 0, err
		}
		out = append(out, e)
	}
	return out, total, rows.Err()
}

// AllAudit 导出用（上限 10 万行）。
func (s *Store) AllAudit(ctx context.Context) ([]models.AuditLog, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT id, actor_type, actor_id, actor_name, action, target_type, target_id, detail, ip, created_at
		FROM audit_logs ORDER BY id DESC LIMIT 100000`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.AuditLog
	for rows.Next() {
		var e models.AuditLog
		if err := rows.Scan(&e.ID, &e.ActorType, &e.ActorID, &e.ActorName, &e.Action,
			&e.TargetType, &e.TargetID, &e.Detail, &e.IP, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
