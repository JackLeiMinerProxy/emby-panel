package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/models"
	"embypanel/internal/store"
	"embypanel/internal/tmdb"
)

// loadMe 读取当前用户并计算生效额度。
func (a *App) loadMe(w http.ResponseWriter, r *http.Request) (*models.User, *store.BizConfig, bool) {
	ctx := r.Context()
	sess := SessFrom(ctx)
	u, err := a.Store.UserByID(ctx, sess.ID)
	if err != nil {
		a.fail(w, r, http.StatusUnauthorized, "用户不存在，请重新登录")
		return nil, nil, false
	}
	// H5 门禁：归档/手动禁用拒绝访问并吊销全部会话；
	// 到期自动禁用（expired）放行恢复模式——仅可浏览与兑换续费自救。
	if u.Status != models.UserActive &&
		!(u.Status == models.UserDisabled && u.DisabledReason == "expired") {
		a.Sessions.DestroyByUser(models.RoleUser, sess.ID, "")
		a.fail(w, r, http.StatusForbidden, "账户已禁用，请联系管理员")
		return nil, nil, false
	}
	bc, err := a.Biz(ctx)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取配置失败")
		return nil, nil, false
	}
	u.EffectiveQuota = bc.MonthlyDefaultQuota
	if u.MonthlyRequestQuota != nil && *u.MonthlyRequestQuota > 0 {
		u.EffectiveQuota = *u.MonthlyRequestQuota
	}
	return u, bc, true
}

// handleMe GET /me 用户自助主页。
func (a *App) handleMe(w http.ResponseWriter, r *http.Request) {
	u, bc, ok := a.loadMe(w, r)
	if !ok {
		return
	}
	renewals, _, _ := a.Store.ListRenewals(r.Context(), u.ID, 1, 10)
	reqs, _, _ := a.Store.ListRequests(r.Context(), store.RequestFilter{UserID: u.ID, Page: 1, PageSize: 5})
	anns, _ := a.Store.ListAnnouncements(r.Context())
	hasLocal := u.LocalPasswordHash != ""
	view := u.SanitizedView() // L9：哈希/密文绝不下发前端
	a.renderPage(w, r, "me", map[string]any{
		"U": &view, "Renewals": renewals, "RecentRequests": reqs,
		"Threshold": bc.ExpiryThresholdDays, "Announcements": anns,
		"HasLocalPassword": hasLocal,
		"EmbyReady":        func() bool { c, e := a.Emby(r.Context()); return e == nil && c.Configured() }(),
	})
}

// handleMyRequests GET /me/requests 我的求片（只看本人）。
func (a *App) handleMyRequests(w http.ResponseWriter, r *http.Request) {
	u, _, ok := a.loadMe(w, r)
	if !ok {
		return
	}
	page, size := queryPage(r)
	rows, total, err := a.Store.ListRequests(r.Context(), store.RequestFilter{UserID: u.ID, Page: page, PageSize: size})
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取求片失败")
		return
	}
	view := u.SanitizedView() // L9
	a.renderPage(w, r, "my_requests", map[string]any{
		"Requests": rows, "PageInfo": NewPageInfo(page, size, total, "/me/requests"), "U": &view,
	})
}

// handleRedeem POST /me/redeem 自助兑换续费。
// 非白名单：叠加卡密绑定天数（以数据库 valid_days 为准）；白名单：只记日志，
// 不改状态/求片额度/并发配额。事务防并发重复兑换。
func (a *App) handleRedeem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u, _, ok := a.loadMe(w, r)
	if !ok {
		return
	}
	code := normalizeCode(formStr(r, "code", 64))
	if code == "" {
		a.fail(w, r, http.StatusBadRequest, "请输入卡密")
		return
	}
	var newExp *time.Time
	var days int
	var restored bool
	err := a.Store.InTx(ctx, func(tx pgx.Tx) error {
		card, e := store.RedeemCardTx(ctx, tx, code, u.ID)
		if e != nil {
			return e
		}
		days = card.ValidDays
		if u.IsWhitelist {
			// 白名单兑换：只记日志，不改时效/额度/并发
			if e := store.AddRenewalTx(ctx, tx, models.Renewal{
				UserID: u.ID, Operator: u.Username, Kind: "whitelist_redeem",
				PackageDays: days, Code: code, Note: "白名单兑换：仅记录，不改变时效与配额",
			}); e != nil {
				return e
			}
		} else {
			_, ne, rs, e := store.RenewUserTx(ctx, tx, u.ID, days, u.Username, "redeem", code, "自助兑换续费")
			if e != nil {
				return e
			}
			newExp, restored = ne, rs
		}
		return store.AuditTx(ctx, tx, auditEvent(r, "card_redeem", "card", code,
			fmt.Sprintf("用户 %s 兑换卡密 %s（%d 天，白名单=%v）", u.Username, code, days, u.IsWhitelist)))
	})
	if err != nil {
		if errors.Is(err, store.ErrCardInvalid) {
			a.fail(w, r, http.StatusBadRequest, "卡密无效、已使用或已作废")
			return
		}
		logErr("redeem", err)
		a.fail(w, r, http.StatusInternalServerError, "兑换失败，请稍后再试")
		return
	}
	if u.IsWhitelist {
		a.okFrag(w, fmt.Sprintf("兑换成功（%d 天）。您是白名单用户，永不过期，本次仅记录台账。", days))
		return
	}
	if restored {
		// M2：到期禁用自动恢复 → 同步 Emby 启用（失败仅告警，对账任务兜底）
		a.syncEmbyEnabled(ctx, u.ID, u.EmbyUserID)
	}
	w.Header().Set("HX-Refresh", "true")
	msg := fmt.Sprintf("兑换成功！+%d 天，新到期时间：%s", days, newExp.Format("2006-01-02 15:04"))
	if restored {
		msg += "。账户已恢复正常"
	}
	a.okFrag(w, msg)
}

func normalizeCode(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

// handleRequestNewPage GET /me/request/new 求片提交页。
func (a *App) handleRequestNewPage(w http.ResponseWriter, r *http.Request) {
	u, bc, ok := a.loadMe(w, r)
	if !ok {
		return
	}
	view := u.SanitizedView() // L9
	a.renderPage(w, r, "request_new", map[string]any{
		"U": &view, "Threshold": bc.ExpiryThresholdDays,
	})
}

// handleTMDBSearch GET /me/tmdb/search?q= 后端调 TMDB 搜索（限流）。
func (a *App) handleTMDBSearch(w http.ResponseWriter, r *http.Request) {
	q := formStr(r, "q", 200)
	if len([]rune(q)) < 1 {
		a.renderFrag(w, "tmdb_results", map[string]any{"Items": []tmdb.Item{}, "CSRF": SessFrom(r.Context()).CSRF})
		return
	}
	cli, err := a.TMDB(r.Context())
	if err != nil || !cli.Configured() {
		a.fail(w, r, http.StatusServiceUnavailable, "TMDB 未配置，请联系管理员")
		return
	}
	items, err := cli.SearchMulti(r.Context(), q)
	if err != nil {
		logErr("tmdb.search", err)
		a.fail(w, r, http.StatusBadGateway, "TMDB 搜索失败，请稍后再试")
		return
	}
	a.renderFrag(w, "tmdb_results", map[string]any{"Items": items, "CSRF": SessFrom(r.Context()).CSRF})
}

// handleRequestSubmit POST /me/requests 提交求片。
// 后端强制校验顺序：
//  1. 非白名单 且 阈值>0 且 剩余天数<阈值 → 拦截（账户即将到期，无法求片，请先续费）；
//  2. 当月剩余额度（生效额度+赠送余额-已用）耗尽 → 拦截（当月求片额度已用完）；
//  3. 白名单同样受额度限制（只免时效，不免额度）。
//
// 消耗顺序：优先消耗一次性赠送余额，再计入当月已用。
func (a *App) handleRequestSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u, _, ok := a.loadMe(w, r)
	if !ok {
		return
	}
	tmdbID := formInt(r, "tmdb_id", 0)
	mediaType := formStr(r, "media_type", 10)
	if tmdbID <= 0 || (mediaType != models.MediaMovie && mediaType != models.MediaTV) {
		a.fail(w, r, http.StatusBadRequest, "请先搜索并选择影片条目")
		return
	}
	// 后端复核 TMDB 条目（不信任前端标题/海报）
	cli, err := a.TMDB(ctx)
	if err != nil || !cli.Configured() {
		a.fail(w, r, http.StatusServiceUnavailable, "TMDB 未配置，请联系管理员")
		return
	}
	item, err := cli.GetByID(ctx, mediaType, tmdbID)
	if err != nil {
		// H4：错误细节只进服务端日志（已脱敏），前端返回通用文案
		logErr("tmdb.getbyid", err)
		a.fail(w, r, http.StatusBadRequest, "影片条目无效或校验失败，请稍后再试")
		return
	}

	// M19/L21：全部业务校验移入事务、用户行加锁后按最新配置复核，杜绝 TOCTOU。
	err = a.Store.InTx(ctx, func(tx pgx.Tx) error {
		lu, e := store.UserByIDTx(ctx, tx, u.ID) // FOR UPDATE 加锁防并发额度竞争
		if e != nil {
			return e
		}
		// H5：写操作门禁——非 active（含到期恢复模式）一律拒绝
		if lu.Status != models.UserActive {
			return store.ErrAccountDisabled
		}
		bc2, e := a.Biz(ctx) // 事务内重读最新配置（阈值/额度可能被管理员刚修改）
		if e != nil {
			return e
		}
		// ① 时效拦截（白名单豁免；阈值 0=关闭；读配置不硬编码）
		if expiryBlocked(lu, bc2.ExpiryThresholdDays) {
			return errExpiryBlocked
		}
		eq := bc2.MonthlyDefaultQuota
		if lu.MonthlyRequestQuota != nil && *lu.MonthlyRequestQuota > 0 {
			eq = *lu.MonthlyRequestQuota
		}
		// ② 额度校验（含白名单——白名单不免额度）
		if eq+lu.GiftBalance-lu.MonthlyRequestUsed <= 0 {
			return errQuotaExhausted
		}
		// ③ 重复求片（同用户+tmdb_id+类型，锁内复核）
		if has, e := store.UserHasRequestTx(ctx, tx, lu.ID, item.ID, item.MediaType); e != nil {
			return e
		} else if has {
			return store.ErrDuplicateRequest
		}
		giftConsumed := false
		if lu.GiftBalance > 0 {
			lu.GiftBalance--
			giftConsumed = true
		} else {
			lu.MonthlyRequestUsed++
		}
		if e := store.SaveUserTx(ctx, tx, lu); e != nil {
			return e
		}
		id, e := store.CreateRequestTx(ctx, tx, &models.MediaRequest{
			UserID: lu.ID, TmdbID: item.ID, Title: item.Title, MediaType: item.MediaType,
			Year: item.Year, PosterPath: item.PosterPath, Overview: item.Overview,
			ConsumesQuota: true, GiftConsumed: giftConsumed,
		})
		if e != nil {
			return e
		}
		return store.AuditTx(ctx, tx, auditEvent(r, "request_submit", "request", fmt.Sprintf("%d", id),
			fmt.Sprintf("求片提交：%s (tmdb=%d, %s)", item.Title, item.ID, item.MediaType)))
	})
	if err != nil {
		switch {
		case errors.Is(err, errExpiryBlocked):
			a.fail(w, r, http.StatusForbidden, "账户即将到期，无法求片，请先续费")
		case errors.Is(err, store.ErrAccountDisabled):
			a.fail(w, r, http.StatusForbidden, "账户已禁用，请先续费或联系管理员")
		case errors.Is(err, errQuotaExhausted):
			a.fail(w, r, http.StatusForbidden, "当月求片额度已用完")
		case errors.Is(err, store.ErrDuplicateRequest):
			a.fail(w, r, http.StatusConflict, "您已提交过该影片的求片，请勿重复提交")
		default:
			logErr("request.submit", err)
			a.fail(w, r, http.StatusInternalServerError, "提交失败，请稍后再试")
		}
		return
	}
	w.Header().Set("HX-Redirect", "/me/requests")
	a.okFrag(w, "求片提交成功")
}

var errQuotaExhausted = errors.New("当月求片额度已用完")

// errExpiryBlocked 时效拦截哨兵（M19：事务内复核后返回）。
var errExpiryBlocked = errors.New("账户即将到期，无法求片，请先续费")

// expiryBlocked 时效拦截规则：非白名单 且 阈值>0 且 剩余天数<阈值。
// 阈值来自系统配置（0=关闭），绝不硬编码天数。
func expiryBlocked(u *models.User, threshold int) bool {
	return !u.IsWhitelist && threshold > 0 && u.RemainingDays < threshold
}

// handleRequestCancel POST /me/requests/{id}/cancel 撤销（仅已求片状态，返还额度）。
func (a *App) handleRequestCancel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sess := SessFrom(ctx)
	id := formInt64Str(r.PathValue("id"))
	var cancelled *models.MediaRequest
	err := a.Store.InTx(ctx, func(tx pgx.Tx) error {
		var e error
		cancelled, e = store.CancelRequestTx(ctx, tx, id, sess.ID)
		if e != nil {
			return e
		}
		return store.AuditTx(ctx, tx, auditEvent(r, "request_cancel", "request", fmt.Sprintf("%d", id),
			fmt.Sprintf("撤销求片并返还额度：%s (tmdb=%d)", cancelled.Title, cancelled.TmdbID)))
	})
	if err != nil {
		if errors.Is(err, store.ErrCancelNotAllowed) {
			a.fail(w, r, http.StatusForbidden, "仅「已求片」状态的申请可以撤销；下载中/已入库/已拒绝不返还额度")
			return
		}
		if errors.Is(err, store.ErrAccountDisabled) {
			a.fail(w, r, http.StatusForbidden, "账户已禁用，请先续费或联系管理员")
			return
		}
		a.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	w.Header().Set("HX-Refresh", "true")
	a.okFrag(w, "已撤销，额度已返还")
}

// handleMyAnnouncements GET /me/announcements 查看公告。
func (a *App) handleMyAnnouncements(w http.ResponseWriter, r *http.Request) {
	anns, err := a.Store.ListAnnouncements(r.Context())
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取公告失败")
		return
	}
	// 只展示已启用的公告；未启用公告仅管理员后台可见。
	enabled := make([]models.Announcement, 0, len(anns))
	for _, x := range anns {
		if x.Enabled {
			enabled = append(enabled, x)
		}
	}
	a.renderPage(w, r, "my_announcements", map[string]any{"Announcements": enabled})
}

// pendingAnnouncement 弹窗载荷。
type pendingAnnouncement struct {
	Kind     string
	Title    string
	Content  string
	MustRead bool
	Version  int
}

// handleAnnouncementsPending GET /announcements/pending
// 顺序：先站外后站内；只返回启用且未读当前版本的公告（后端比对阅读记录）。
func (a *App) handleAnnouncementsPending(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sess := SessFrom(ctx)
	var pending []pendingAnnouncement
	for _, kind := range []string{models.AnnounceExternal, models.AnnounceInternal} {
		ann, err := a.Store.GetAnnouncement(ctx, kind)
		if err != nil || !ann.Enabled || ann.Content == "" {
			continue
		}
		read, err := a.Store.HasRead(ctx, sess.ID, kind, ann.Version)
		if err != nil || read {
			continue
		}
		title := "站内公告"
		if kind == models.AnnounceExternal {
			title = "站外公告"
		}
		pending = append(pending, pendingAnnouncement{
			Kind: kind, Title: title, Content: ann.Content, MustRead: ann.MustRead, Version: ann.Version,
		})
	}
	a.renderFrag(w, "announcement_queue", map[string]any{
		"Pending": pending, "CSRF": sess.CSRF,
	})
}

// handleAnnouncementRead POST /announcements/read 关闭弹窗后写入阅读记录。
// 后端校验版本必须等于当前公告版本（不能只依赖前端标记）。
func (a *App) handleAnnouncementRead(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sess := SessFrom(ctx)
	kind := formStr(r, "kind", 10)
	version := formInt(r, "version", 0)
	if kind != models.AnnounceExternal && kind != models.AnnounceInternal {
		a.fail(w, r, http.StatusBadRequest, "公告类型非法")
		return
	}
	ann, err := a.Store.GetAnnouncement(ctx, kind)
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, "公告不存在")
		return
	}
	if version != ann.Version {
		a.fail(w, r, http.StatusConflict, "公告版本已更新，请刷新后重新阅读")
		return
	}
	if err := a.Store.MarkRead(ctx, sess.ID, kind, version); err != nil {
		a.fail(w, r, http.StatusInternalServerError, "记录失败")
		return
	}
	a.Store.Audit(ctx, auditEvent(r, "announcement_read", "announcement", kind,
		fmt.Sprintf("阅读公告 %s v%d", kind, version)))
	w.WriteHeader(http.StatusNoContent)
}
