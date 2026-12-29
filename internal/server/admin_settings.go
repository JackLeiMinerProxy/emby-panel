package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/crypto"
	"embypanel/internal/models"
	"embypanel/internal/store"
)

// handleAdminAnnouncements GET /admin/announcements 两条公告独立编辑表单。
func (a *App) handleAdminAnnouncements(w http.ResponseWriter, r *http.Request) {
	anns, err := a.Store.ListAnnouncements(r.Context())
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取公告失败")
		return
	}
	var ext, inn models.Announcement
	for _, x := range anns {
		if x.Kind == models.AnnounceExternal {
			ext = x
		} else {
			inn = x
		}
	}
	a.renderPage(w, r, "admin_announcements", map[string]any{"External": ext, "Internal": inn})
}

// handleAdminAnnouncementSave POST /admin/announcements/save
// 内容变化自动递增版本号 → 全部用户阅读标记自然失效，重新弹窗。
func (a *App) handleAdminAnnouncementSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	kind := formStr(r, "kind", 10)
	if kind != models.AnnounceExternal && kind != models.AnnounceInternal {
		a.fail(w, r, http.StatusBadRequest, "公告类型非法")
		return
	}
	content := formStr(r, "content", 20000)
	enabled := formBool(r, "enabled")
	mustRead := formBool(r, "must_read")
	var updated *models.Announcement
	err := a.Store.InTx(ctx, func(tx pgx.Tx) error {
		var e error
		updated, e = store.UpdateAnnouncementTx(ctx, tx, kind, content, enabled, mustRead)
		if e != nil {
			return e
		}
		return store.AuditTx(ctx, tx, auditEvent(r, "announcement_update", "announcement", kind,
			fmt.Sprintf("公告更新 kind=%s version=%d enabled=%v must_read=%v", kind, updated.Version, enabled, mustRead)))
	})
	if err != nil {
		logErr("announcement.save", err)
		a.fail(w, r, http.StatusInternalServerError, "保存失败")
		return
	}
	w.Header().Set("HX-Refresh", "true")
	a.okFrag(w, fmt.Sprintf("公告已保存（版本 v%d，内容变更将使所有用户重新弹窗）", updated.Version))
}

// handleAdminSettings GET /admin/settings 系统配置页。
// 密钥字段只回显“已配置/未配置”状态，绝不回显密钥值（敏感信息不暴露到前端）。
func (a *App) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	bc, err := a.Biz(ctx)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取配置失败")
		return
	}
	mask := func(v string) string {
		if v == "" {
			return ""
		}
		return "已配置（不回显）"
	}
	a.renderPage(w, r, "admin_settings", map[string]any{
		"EmbyURL": bc.EmbyURL, "EmbyKeySet": bc.EmbyAPIKey != "",
		"TemplateID": bc.EmbyTemplateUserID, "TMDBKeySet": bc.TMDBAPIKey != "",
		"WebhookURL": bc.WebhookURL, "MonthlyQuota": bc.MonthlyDefaultQuota,
		"FirstGift": bc.FirstGiftQuota, "Threshold": bc.ExpiryThresholdDays,
		"Interval": bc.ExpireCheckIntervalMinutes, "RateLimit": bc.RateLimitPerMinute,
		"SessionTTL": bc.SessionTTLHours, "CSVMap": csvMapJSON(bc.CSVFieldMap),
		"EnvEmbyKey": a.Cfg.EmbyAPIKey != "", "EnvTMDBKey": a.Cfg.TMDBAPIKey != "",
		"KeyStatus": mask(a.Cfg.MasterKey), "KeyGenerated": a.Cfg.MasterKeyGenerated,
	})
}

func csvMapJSON(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// handleAdminSettingsSave POST /admin/settings/save
func (a *App) handleAdminSettingsSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// 数值校验
	monthly := formInt(r, "monthly_default_quota", -1)
	gift := formInt(r, "first_gift_quota", -1)
	threshold := formInt(r, "expiry_threshold_days", -1)
	interval := formInt(r, "expire_check_interval_minutes", -1)
	rate := formInt(r, "rate_limit_per_minute", -1)
	ttl := formInt(r, "session_ttl_hours", -1)
	if monthly < 0 || gift < 0 || threshold < 0 || interval < 1 || rate < 1 || ttl < 1 {
		a.fail(w, r, http.StatusBadRequest, "数值配置非法：额度/赠送/阈值≥0，周期/限流/会话时长≥1")
		return
	}
	if threshold > 3650 || monthly > 100000 || gift > 100000 {
		a.fail(w, r, http.StatusBadRequest, "数值超出合理范围")
		return
	}
	// L6：Webhook URL 仅允许 http/https（留空=关闭钩子）
	webhookURL := formStr(r, "webhook_url", 300)
	if webhookURL != "" {
		u, err := url.Parse(webhookURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			a.fail(w, r, http.StatusBadRequest, "Webhook URL 必须是合法的 http/https 地址")
			return
		}
	}
	// CSV 字段映射 JSON 校验
	csvMap := formStr(r, "csv_field_map", 2000)
	if csvMap != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(csvMap), &m); err != nil {
			a.fail(w, r, http.StatusBadRequest, "CSV 字段映射必须是 JSON 对象")
			return
		}
	}
	sets := map[string]string{
		"emby_url":                      strings.TrimRight(formStr(r, "emby_url", 300), "/"),
		"emby_template_user_id":         formStr(r, "emby_template_user_id", 64),
		"webhook_url":                   webhookURL,
		"monthly_default_quota":         strconv.Itoa(monthly),
		"first_gift_quota":              strconv.Itoa(gift),
		"expiry_threshold_days":         strconv.Itoa(threshold),
		"expire_check_interval_minutes": strconv.Itoa(interval),
		"rate_limit_per_minute":         strconv.Itoa(rate),
		"session_ttl_hours":             strconv.Itoa(ttl),
		"csv_field_map":                 csvMap,
	}
	// 密钥：留空=保持现状；环境变量已提供时数据库值不生效（环境变量优先）
	if v := formStr(r, "emby_api_key", 200); v != "" {
		sets["emby_api_key"] = v
	}
	if v := formStr(r, "tmdb_api_key", 200); v != "" {
		sets["tmdb_api_key"] = v
	}
	for k, v := range sets {
		if err := a.Store.SetConfig(ctx, k, v); err != nil {
			logErr("settings.save", err)
			a.fail(w, r, http.StatusInternalServerError, "保存失败")
			return
		}
	}
	a.Limiter.SetRate(rate)
	// M18：会话时长热更新，保存后立即生效（已有会话按创建时 TTL 到期）
	a.Sessions.SetTTL(time.Duration(ttl) * time.Hour)
	a.Store.Audit(ctx, auditEvent(r, "settings_update", "system", "",
		fmt.Sprintf("系统配置更新：月度额度=%d 首次赠送=%d 时效阈值=%d 检测周期=%d分钟 限流=%d/分钟",
			monthly, gift, threshold, interval, rate)))
	w.Header().Set("HX-Refresh", "true")
	a.okFrag(w, "系统配置已保存")
}

// handleAdminAudit GET /admin/audit 审计日志（只读，不可删除）。
func (a *App) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	page, size := queryPage(r)
	action := formStr(r, "action", 40)
	actorType := formStr(r, "actor_type", 10)
	rows, total, err := a.Store.ListAudit(r.Context(), store.AuditFilter{
		Action: action, ActorType: actorType, Page: page, PageSize: size,
	})
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取审计失败")
		return
	}
	a.renderPage(w, r, "admin_audit", map[string]any{
		"Logs": rows, "PageInfo": NewPageInfo(page, size, total,
			"/admin/audit?action="+url.QueryEscape(action)+"&actor_type="+url.QueryEscape(actorType)),
		"Action": action, "ActorType": actorType,
	})
}

// handleAdminSelfPassword POST /admin/settings/password 管理员修改自己的密码。
// 校验旧密码 → 更新 bcrypt 哈希。管理员表只存单向哈希（双存策略仅针对用户表）。
func (a *App) handleAdminSelfPassword(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sess := SessFrom(ctx)
	oldPW := r.FormValue("old_password")
	newPW := r.FormValue("new_password")
	// 旧密码按 bcrypt 72 字节语义比对；新密码超长直接拒绝（L10），不再静默截断。
	if len(oldPW) > 72 {
		oldPW = oldPW[:72]
	}
	adm, err := a.Store.AdminByID(ctx, sess.ID)
	if err != nil {
		a.fail(w, r, http.StatusUnauthorized, "管理员不存在，请重新登录")
		return
	}
	if !crypto.CheckPassword(adm.PasswordHash, oldPW) {
		a.fail(w, r, http.StatusForbidden, "原密码不正确")
		return
	}
	if err := crypto.ValidatePassword(newPW); err != nil {
		a.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	hash, err := crypto.HashPassword(newPW)
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.Store.UpdateAdminPassword(ctx, sess.ID, hash); err != nil {
		logErr("admin.selfpw", err)
		a.fail(w, r, http.StatusInternalServerError, "密码更新失败")
		return
	}
	a.Store.Audit(ctx, auditEvent(r, "admin_password_change", "admin", fmt.Sprintf("%d", sess.ID),
		"管理员修改自身密码"))
	// M12：改密后吊销该管理员其余全部会话（保留当前会话）
	a.Sessions.DestroyByUser(models.RoleAdmin, sess.ID, sess.Token)
	a.okFrag(w, "管理员密码已更新，其他设备的登录已失效，下次登录请使用新密码")
}
