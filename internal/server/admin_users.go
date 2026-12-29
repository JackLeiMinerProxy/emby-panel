package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/crypto"
	"embypanel/internal/models"
	"embypanel/internal/store"
)

// embySyncTask 批量操作后需要同步到 Emby 的任务。
type embySyncTask struct {
	embyID  string
	stream  int
	disable bool
	kind    string // stream / disable
}

// handleAdminUsers GET /admin/users 用户列表（白名单醒目标记、配额/已用、剩余天数、
// 小于时效阈值的行高亮预警）。
func (a *App) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	bc, err := a.Biz(ctx)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取配置失败")
		return
	}
	page, size := queryPage(r)
	f := store.UserFilter{
		Query:     formStr(r, "q", 64),
		Status:    formStr(r, "status", 16),
		Whitelist: formStr(r, "whitelist", 2),
		Page:      page, PageSize: size,
	}
	users, total, err := a.Store.ListUsers(ctx, f)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "查询用户失败")
		return
	}
	views := buildUserViews(users, bc.MonthlyDefaultQuota)
	baseURL := "/admin/users?q=" + f.Query + "&status=" + f.Status + "&whitelist=" + f.Whitelist
	a.renderPage(w, r, "admin_users", map[string]any{
		"Users": views, "PageInfo": NewPageInfo(page, size, total, baseURL),
		"Filter": f, "Threshold": bc.ExpiryThresholdDays, "DefaultQuota": bc.MonthlyDefaultQuota,
	})
}

// handleAdminUserDetail GET /admin/users/{id} 用户详情与编辑。
func (a *App) handleAdminUserDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := formInt64Str(r.PathValue("id"))
	u, err := a.Store.UserByID(ctx, id)
	if err != nil {
		a.fail(w, r, http.StatusNotFound, "用户不存在")
		return
	}
	bc, _ := a.Biz(ctx)
	views := buildUserViews([]models.User{*u}, bc.MonthlyDefaultQuota)
	renewals, _, _ := a.Store.ListRenewals(ctx, u.ID, 1, 10)
	if isHTMX(r) {
		a.renderFrag(w, "user_detail_frag", map[string]any{
			"U": views[0], "Renewals": renewals, "Threshold": bc.ExpiryThresholdDays,
			"Presets": models.PresetPackages, "CSRF": SessFrom(ctx).CSRF,
		})
		return
	}
	a.renderPage(w, r, "admin_user_detail", map[string]any{
		"U": views[0], "Renewals": renewals, "Threshold": bc.ExpiryThresholdDays,
		"Presets": models.PresetPackages,
	})
}

func formInt64Str(s string) int64 {
	var n int64
	_, _ = fmt.Sscanf(strings.TrimSpace(s), "%d", &n)
	return n
}

// handleAdminUserSave POST /admin/users/{id}/save
// 保存到期时间、白名单、并发配额、自定义月度额度、备注、启用/禁用。
// 并发配额与启用状态同步到 Emby；白名单/配额/到期变更记录台账与审计。
func (a *App) handleAdminUserSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := formInt64Str(r.PathValue("id"))
	whitelist := formBool(r, "is_whitelist")
	maxStream := formInt(r, "max_stream", 0)
	if maxStream < 0 || maxStream > 100 {
		a.fail(w, r, http.StatusBadRequest, "并发配额必须在 0~100 之间（0=不限）")
		return
	}
	quotaStr := formStr(r, "monthly_request_quota", 10)
	var quota *int
	if quotaStr != "" {
		q := formInt(r, "monthly_request_quota", -1)
		if q < 0 {
			a.fail(w, r, http.StatusBadRequest, "自定义月度求片额度必须为非负整数（留空=跟随全局）")
			return
		}
		quota = &q
	}
	var expireAt *time.Time
	if v := formStr(r, "expire_at", 32); v != "" {
		t, err := parseDateFlexible(v)
		if err != nil {
			a.fail(w, r, http.StatusBadRequest, "到期时间格式非法（支持 2006-01-02 或 2006-01-02 15:04）")
			return
		}
		expireAt = &t
	}
	status := formStr(r, "status", 16)
	if status != models.UserActive && status != models.UserDisabled {
		status = models.UserActive
	}
	note := formStr(r, "note", 500)
	banNote := formStr(r, "ban_note", 500)

	var oldWhitelist bool
	var oldStream int
	var oldQuota *int
	var oldStatus string
	err := a.Store.InTx(ctx, func(tx pgx.Tx) error {
		u, e := store.UserByIDTx(ctx, tx, id)
		if e != nil {
			return e
		}
		oldWhitelist, oldStream, oldQuota, oldStatus = u.IsWhitelist, u.MaxStream, u.MonthlyRequestQuota, u.Status
		u.IsWhitelist, u.MaxStream, u.MonthlyRequestQuota = whitelist, maxStream, quota
		u.ExpireAt, u.Status, u.Note, u.BanNote = expireAt, status, note, banNote
		if e := store.SaveUserTx(ctx, tx, u); e != nil {
			return e
		}
		if oldWhitelist != whitelist {
			if e := store.AddRenewalTx(ctx, tx, models.Renewal{
				UserID: id, Operator: SessFrom(ctx).Username, Kind: "whitelist",
				Note: fmt.Sprintf("白名单变更: %v → %v", oldWhitelist, whitelist),
			}); e != nil {
				return e
			}
		}
		if !quotaEqual(oldQuota, quota) {
			if e := store.AddRenewalTx(ctx, tx, models.Renewal{
				UserID: id, Operator: SessFrom(ctx).Username, Kind: "admin_adjust",
				Note: "自定义月度求片额度变更: " + quotaText(oldQuota) + " → " + quotaText(quota),
			}); e != nil {
				return e
			}
		}
		return store.AuditTx(ctx, tx, auditEvent(r, "user_update", "user", fmt.Sprintf("%d", id),
			fmt.Sprintf("白名单=%v 并发=%d 额度=%s 状态=%s", whitelist, maxStream, quotaText(quota), status)))
	})
	if err != nil {
		logErr("user.save", err)
		a.fail(w, r, http.StatusInternalServerError, "保存失败")
		return
	}

	// 同步 Emby（失败不阻断面板保存，记录提示）
	warnings := []string{}
	cli, err := a.Emby(ctx)
	if err == nil && cli.Configured() {
		u, _ := a.Store.UserByID(ctx, id)
		if u != nil {
			if oldStream != maxStream {
				if e := cli.SetMaxStream(ctx, u.EmbyUserID, maxStream); e != nil {
					warnings = append(warnings, "Emby 并发配额同步失败")
					logErr("user.save.stream", e)
				}
			}
			if oldStatus != status {
				if e := cli.SetDisabled(ctx, u.EmbyUserID, status == models.UserDisabled); e != nil {
					warnings = append(warnings, "Emby 启用状态同步失败")
					logErr("user.save.disabled", e)
				}
			}
		}
	}
	msg := "保存成功"
	if len(warnings) > 0 {
		msg += "（" + strings.Join(warnings, "；") + "）"
	}
	w.Header().Set("HX-Refresh", "true")
	a.okFrag(w, msg)
}

func quotaEqual(x, y *int) bool {
	if x == nil && y == nil {
		return true
	}
	if x == nil || y == nil {
		return false
	}
	return *x == *y
}

func quotaText(q *int) string {
	if q == nil {
		return "跟随全局"
	}
	return fmt.Sprintf("%d", *q)
}

// parseDateFlexible 支持日期/日期时间/RFC3339。
func parseDateFlexible(v string) (time.Time, error) {
	for _, layout := range []string{"2006-01-02", "2006-01-02 15:04", "2006-01-02 15:04:05", time.RFC3339} {
		if t, err := time.ParseInLocation(layout, v, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("无法解析日期: %s", v)
}

// handleAdminUserRenew POST /admin/users/{id}/renew 续费（叠加不覆盖）。
func (a *App) handleAdminUserRenew(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := formInt64Str(r.PathValue("id"))
	days := formInt(r, "days", 0)
	if days <= 0 || days > 36500 {
		a.fail(w, r, http.StatusBadRequest, "续费天数必须为正整数")
		return
	}
	note := formStr(r, "note", 200)
	var newExp *time.Time
	err := a.Store.InTx(ctx, func(tx pgx.Tx) error {
		var e error
		_, newExp, e = store.RenewUserTx(ctx, tx, id, days, SessFrom(ctx).Username, "renew", "", note)
		if e != nil {
			return e
		}
		return store.AuditTx(ctx, tx, auditEvent(r, "user_renew", "user", fmt.Sprintf("%d", id),
			fmt.Sprintf("续费 +%d 天", days)))
	})
	if err != nil {
		logErr("user.renew", err)
		a.fail(w, r, http.StatusInternalServerError, "续费失败")
		return
	}
	w.Header().Set("HX-Refresh", "true")
	a.okFrag(w, fmt.Sprintf("续费成功：+%d 天，新到期 %s", days, newExp.Format("2006-01-02 15:04")))
}

// handleAdminPasswordEmby POST 管理员重置 Emby 密码（跳过原密码校验）。
// 同时强制双存面板凭证，保证面板登录与 Emby 一致。
func (a *App) handleAdminPasswordEmby(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := formInt64Str(r.PathValue("id"))
	newPw := r.FormValue("new_password")
	if err := crypto.ValidatePassword(newPw); err != nil {
		a.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if !a.Cipher.Available() {
		a.fail(w, r, http.StatusServiceUnavailable, "主密钥缺失，无法执行密码操作")
		return
	}
	u, err := a.Store.UserByID(ctx, id)
	if err != nil {
		a.fail(w, r, http.StatusNotFound, "用户不存在")
		return
	}
	cli, err := a.Emby(ctx)
	if err != nil || !cli.Configured() {
		a.fail(w, r, http.StatusServiceUnavailable, "Emby 未配置")
		return
	}
	if err := cli.SetPassword(ctx, u.EmbyUserID, newPw); err != nil {
		logErr("admin.password.emby", err)
		a.fail(w, r, http.StatusBadGateway, "Emby 密码重置失败")
		return
	}
	if err := a.dualStorePassword(ctx, r, id, newPw, "password_reset_emby"); err != nil {
		a.fail(w, r, http.StatusInternalServerError, "面板凭证保存失败")
		return
	}
	a.okFrag(w, "Emby 密码已重置（面板凭证同步双存）")
}

// handleAdminPasswordLocal POST 管理员设置/重置面板本地密码（强制双存）。
func (a *App) handleAdminPasswordLocal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := formInt64Str(r.PathValue("id"))
	newPw := r.FormValue("new_password")
	if err := crypto.ValidatePassword(newPw); err != nil {
		a.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if !a.Cipher.Available() {
		a.fail(w, r, http.StatusServiceUnavailable, "主密钥缺失，无法执行密码操作")
		return
	}
	if _, err := a.Store.UserByID(ctx, id); err != nil {
		a.fail(w, r, http.StatusNotFound, "用户不存在")
		return
	}
	if err := a.dualStorePassword(ctx, r, id, newPw, "password_set_local"); err != nil {
		a.fail(w, r, http.StatusInternalServerError, "保存失败")
		return
	}
	a.okFrag(w, "面板本地密码已设置（bcrypt + AES-GCM 双存）")
}

// dualStorePassword 强制双存 + 审计（事务内）。
func (a *App) dualStorePassword(ctx context.Context, r *http.Request, userID int64, plain, action string) error {
	hash, err := crypto.HashPassword(plain)
	if err != nil {
		return err
	}
	enc, err := a.Cipher.Encrypt(plain)
	if err != nil {
		return err
	}
	return a.Store.InTx(ctx, func(tx pgx.Tx) error {
		if e := store.SetPasswordDualTx(ctx, tx, userID, hash, enc); e != nil {
			return e
		}
		return store.AuditTx(ctx, tx, auditEvent(r, action, "user", fmt.Sprintf("%d", userID), "管理员密码操作（双存，明文不落存储）"))
	})
}

// handleAdminUsersBatch POST /admin/users/batch 批量操作。
// action: add_days / disable / note / whitelist_on / whitelist_off / max_stream / quota
func (a *App) handleAdminUsersBatch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ids := formIDs(r, "ids")
	action := formStr(r, "action", 20)
	if len(ids) == 0 {
		a.fail(w, r, http.StatusBadRequest, "请先选择用户")
		return
	}
	days := formInt(r, "days", 0)
	stream := formInt(r, "max_stream", -1)
	note := formStr(r, "note", 500)
	quotaStr := formStr(r, "quota", 10)

	var embyTasks []embySyncTask
	err := a.Store.InTx(ctx, func(tx pgx.Tx) error {
		for _, id := range ids {
			u, e := store.UserByIDTx(ctx, tx, id)
			if e != nil {
				continue // 不存在的 ID 跳过
			}
			switch action {
			case "add_days":
				if days <= 0 {
					return fmt.Errorf("批量加时长需要正整数天数")
				}
				if _, _, e := store.RenewUserTx(ctx, tx, id, days, SessFrom(ctx).Username, "admin_adjust", "", "批量加时长"); e != nil {
					return e
				}
			case "disable":
				u.Status = models.UserDisabled
				if u.BanNote == "" {
					u.BanNote = note
				}
				if e := store.SaveUserTx(ctx, tx, u); e != nil {
					return e
				}
				embyTasks = append(embyTasks, embySyncTask{embyID: u.EmbyUserID, disable: true, kind: "disable"})
			case "note":
				u.Note = note
				if e := store.SaveUserTx(ctx, tx, u); e != nil {
					return e
				}
			case "whitelist_on", "whitelist_off":
				old := u.IsWhitelist
				u.IsWhitelist = action == "whitelist_on"
				if e := store.SaveUserTx(ctx, tx, u); e != nil {
					return e
				}
				if old != u.IsWhitelist {
					if e := store.AddRenewalTx(ctx, tx, models.Renewal{
						UserID: id, Operator: SessFrom(ctx).Username, Kind: "whitelist",
						Note: fmt.Sprintf("批量白名单变更: %v → %v", old, u.IsWhitelist),
					}); e != nil {
						return e
					}
				}
			case "max_stream":
				if stream < 0 || stream > 100 {
					return fmt.Errorf("并发配额必须 0~100")
				}
				u.MaxStream = stream
				if e := store.SaveUserTx(ctx, tx, u); e != nil {
					return e
				}
				embyTasks = append(embyTasks, embySyncTask{embyID: u.EmbyUserID, stream: stream, kind: "stream"})
			case "quota":
				if quotaStr == "" {
					u.MonthlyRequestQuota = nil
				} else {
					q := formInt(r, "quota", -1)
					if q < 0 {
						return fmt.Errorf("额度必须为非负整数")
					}
					u.MonthlyRequestQuota = &q
				}
				if e := store.SaveUserTx(ctx, tx, u); e != nil {
					return e
				}
				if e := store.AddRenewalTx(ctx, tx, models.Renewal{
					UserID: id, Operator: SessFrom(ctx).Username, Kind: "admin_adjust",
					Note: "批量设置自定义月度求片额度: " + quotaText(u.MonthlyRequestQuota),
				}); e != nil {
					return e
				}
			default:
				return fmt.Errorf("未知批量操作")
			}
		}
		return store.AuditTx(ctx, tx, auditEvent(r, "user_batch_"+action, "user", fmt.Sprintf("%d个", len(ids)),
			fmt.Sprintf("批量操作 ids=%v days=%d stream=%d quota=%s", ids, days, stream, quotaStr)))
	})
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, "批量操作失败："+err.Error())
		return
	}
	// Emby 同步（尽力而为）
	if cli, e := a.Emby(ctx); e == nil && cli.Configured() {
		for _, t := range embyTasks {
			var e error
			if t.kind == "stream" {
				e = cli.SetMaxStream(ctx, t.embyID, t.stream)
			} else {
				e = cli.SetDisabled(ctx, t.embyID, t.disable)
			}
			if e != nil {
				logErr("batch.emby", e)
			}
		}
	}
	w.Header().Set("HX-Refresh", "true")
	a.okFrag(w, fmt.Sprintf("批量操作完成（%d 个用户）", len(ids)))
}
