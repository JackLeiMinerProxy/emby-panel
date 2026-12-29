package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"embypanel/internal/models"
)

// ErrDuplicateRequest 同用户 + tmdb_id 重复求片。
var ErrDuplicateRequest = errors.New("您已提交过该影片的求片，请勿重复提交")

// ErrCancelNotAllowed 仅【已求片】状态允许撤销。
var ErrCancelNotAllowed = errors.New("仅「已求片」状态的申请可以撤销")

// ErrAccountDisabled 账户已禁用/归档，禁止写操作（H5）。
var ErrAccountDisabled = errors.New("账户已禁用，无法执行该操作")

const reqCols = `r.id, r.user_id, u.username, r.tmdb_id, r.title, r.media_type, r.year,
	r.poster_path, r.overview, r.status, r.admin_note, r.consumes_quota, r.gift_consumed,
	r.quota_returned, r.created_at, r.updated_at`

func scanRequest(row pgx.Row) (*models.MediaRequest, error) {
	var r models.MediaRequest
	err := row.Scan(&r.ID, &r.UserID, &r.Username, &r.TmdbID, &r.Title, &r.MediaType, &r.Year,
		&r.PosterPath, &r.Overview, &r.Status, &r.AdminNote, &r.ConsumesQuota, &r.GiftConsumed,
		&r.QuotaReturned, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return &r, nil
}

// CreateRequestTx 事务内创建求片；唯一索引兜底防重复。
func CreateRequestTx(ctx context.Context, q querier, r *models.MediaRequest) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, `
		INSERT INTO media_requests (user_id, tmdb_id, title, media_type, year, poster_path,
			overview, status, consumes_quota, gift_consumed)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'requested',$8,$9)
		RETURNING id`,
		r.UserID, r.TmdbID, r.Title, r.MediaType, r.Year, r.PosterPath, r.Overview,
		r.ConsumesQuota, r.GiftConsumed).Scan(&id)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return 0, ErrDuplicateRequest
	}
	return id, err
}

// UserHasRequest 判断用户是否已提交过该 TMDB 条目（任意状态；电影/剧集同 ID 不互斥，M15）。
func (s *Store) UserHasRequest(ctx context.Context, userID int64, tmdbID int, mediaType string) (bool, error) {
	var n int
	err := s.Pool.QueryRow(ctx,
		`SELECT count(*) FROM media_requests WHERE user_id=$1 AND tmdb_id=$2 AND media_type=$3`,
		userID, tmdbID, mediaType).Scan(&n)
	return n > 0, err
}

// UserHasRequestTx 事务内重复求片校验（提交事务中与额度校验同锁执行，L21）。
func UserHasRequestTx(ctx context.Context, q querier, userID int64, tmdbID int, mediaType string) (bool, error) {
	var n int
	err := q.QueryRow(ctx,
		`SELECT count(*) FROM media_requests WHERE user_id=$1 AND tmdb_id=$2 AND media_type=$3`,
		userID, tmdbID, mediaType).Scan(&n)
	return n > 0, err
}

// RequestFilter 求片列表过滤。
type RequestFilter struct {
	UserID   int64 // 0=全部（仅管理员）
	Status   string
	Page     int
	PageSize int
}

// ListRequests 分页查询求片（联表用户名）。
func (s *Store) ListRequests(ctx context.Context, f RequestFilter) ([]models.MediaRequest, int, error) {
	where, args := "1=1", []any{}
	if f.UserID > 0 {
		args = append(args, f.UserID)
		where += " AND r.user_id=$" + itoa(len(args))
	}
	if f.Status != "" {
		args = append(args, f.Status)
		where += " AND r.status=$" + itoa(len(args))
	}
	var total int
	if err := s.Pool.QueryRow(ctx,
		`SELECT count(*) FROM media_requests r WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	page, size := normalizePage(f.Page, f.PageSize)
	args = append(args, size, (page-1)*size)
	rows, err := s.Pool.Query(ctx, `
		SELECT `+reqCols+` FROM media_requests r LEFT JOIN users u ON u.id=r.user_id
		WHERE `+where+` ORDER BY r.id DESC LIMIT $`+itoa(len(args)-1)+` OFFSET $`+itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []models.MediaRequest
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *r)
	}
	return out, total, rows.Err()
}

// RequestByIDTx 事务内加锁读取求片。
func RequestByIDTx(ctx context.Context, q querier, id int64) (*models.MediaRequest, error) {
	return scanRequest(q.QueryRow(ctx,
		`SELECT `+reqCols+` FROM media_requests r LEFT JOIN users u ON u.id=r.user_id
		 WHERE r.id=$1 FOR UPDATE OF r`, id))
}

// SetRequestStatusTx 管理员切换状态 + 备注（事务内）。
func SetRequestStatusTx(ctx context.Context, q querier, id int64, status, adminNote string) error {
	_, err := q.Exec(ctx,
		`UPDATE media_requests SET status=$2, admin_note=$3, updated_at=now() WHERE id=$1`,
		id, status, adminNote)
	return err
}

// CancelRequestTx 用户撤销【已求片】状态的申请并返还额度（事务内）。
// 规则：
//   - 仅 status='requested' 且属于本人可撤销；下载中/已入库/已拒绝不返还也不允许撤销；
//   - 消耗赠送余额的返还到 gift_balance，消耗月度计数的返还 monthly_request_used（不低于 0）；
//   - 撤销后删除该求片记录（允许日后重新提交同一影片），审计日志保留痕迹。
func CancelRequestTx(ctx context.Context, q querier, requestID, userID int64) (*models.MediaRequest, error) {
	r, err := RequestByIDTx(ctx, q, requestID)
	if err != nil {
		return nil, err
	}
	if r.UserID != userID {
		return nil, errors.New("无权操作他人的求片")
	}
	if r.Status != models.ReqRequested || r.QuotaReturned {
		return nil, ErrCancelNotAllowed
	}
	// H5：锁定用户行并校验状态——禁用/归档账户一律禁止撤销（含不消耗额度的记录）
	u, err := userByIDTx(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	if u.Status != models.UserActive {
		return nil, ErrAccountDisabled
	}
	if r.ConsumesQuota {
		if r.GiftConsumed {
			u.GiftBalance++
		} else if u.MonthlyRequestUsed > 0 {
			u.MonthlyRequestUsed--
		}
		if err := SaveUserTx(ctx, q, u); err != nil {
			return nil, err
		}
	}
	if _, err := q.Exec(ctx, `DELETE FROM media_requests WHERE id=$1`, requestID); err != nil {
		return nil, err
	}
	return r, nil
}

// CountRequestsByStatus 各状态求片数量（仪表盘用）。
func (s *Store) CountRequestsByStatus(ctx context.Context) (map[string]int, error) {
	rows, err := s.Pool.Query(ctx, `SELECT status, count(*) FROM media_requests GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]int{models.ReqRequested: 0, models.ReqDownloading: 0, models.ReqCompleted: 0, models.ReqRejected: 0}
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

// AllRequests 导出用。
func (s *Store) AllRequests(ctx context.Context) ([]models.MediaRequest, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT `+reqCols+` FROM media_requests r LEFT JOIN users u ON u.id=r.user_id
		ORDER BY r.id DESC LIMIT 100000`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.MediaRequest
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}
