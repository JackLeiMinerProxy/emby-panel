package server

import (
	"fmt"
	"net/http"
	"time"

	"embypanel/internal/models"
)

// handleAdminDashboard GET /admin 统计卡片。
func (a *App) handleAdminDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	bc, err := a.Biz(ctx)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取配置失败")
		return
	}
	users, err := a.Store.AllUsers(ctx)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取用户失败")
		return
	}
	total, whitelist, expiring, disabled := 0, 0, 0, 0
	for _, u := range users {
		total++
		if u.IsWhitelist {
			whitelist++
			continue // 白名单不参与到期预警
		}
		if u.Status == models.UserDisabled {
			disabled++
		}
		if bc.ExpiryThresholdDays > 0 && u.ExpireAt != nil {
			remain := int(time.Until(*u.ExpireAt).Hours() / 24)
			if remain < bc.ExpiryThresholdDays {
				expiring++
			}
		}
	}
	reqCounts, _ := a.Store.CountRequestsByStatus(ctx)
	cardCounts, _ := a.Store.CountCardsByStatus(ctx)
	lastSync, _ := a.Store.LastSyncRun(ctx)

	keyStatus := "已初始化"
	if a.Cfg.MasterKeyGenerated {
		keyStatus = "本次启动生成（请立即保存并配置 PANEL_MASTER_KEY）"
	}
	a.renderPage(w, r, "admin_dashboard", map[string]any{
		"TotalUsers": total, "Whitelist": whitelist, "Expiring": expiring, "Disabled": disabled,
		"ReqCounts": reqCounts, "CardUnused": cardCounts[models.CardUnused],
		"MonthlyQuota": bc.MonthlyDefaultQuota, "FirstGift": bc.FirstGiftQuota,
		"Threshold": bc.ExpiryThresholdDays, "TemplateID": bc.EmbyTemplateUserID,
		"KeyStatus": keyStatus, "KeyGenerated": a.Cfg.MasterKeyGenerated,
		"EmbyConfigured": bc.EmbyURL != "" && bc.EmbyAPIKey != "",
		"TMDBConfigured": bc.TMDBAPIKey != "", "LastSync": lastSync,
	})
}

// handleAvatar GET /avatar/{id} 代理 Emby 头像（不向前端暴露 Emby 地址/API Key）。
// 普通用户只能取自己的头像；管理员可取任意。
func (a *App) handleAvatar(w http.ResponseWriter, r *http.Request) {
	sess := SessFrom(r.Context())
	if sess == nil {
		http.NotFound(w, r)
		return
	}
	id := r.PathValue("id")
	if sess.Role == models.RoleUser {
		u, err := a.Store.UserByID(r.Context(), sess.ID)
		if err != nil || u.EmbyUserID != id {
			http.NotFound(w, r)
			return
		}
	}
	cli, err := a.Emby(r.Context())
	if err != nil || !cli.Configured() {
		http.NotFound(w, r)
		return
	}
	data, ct, err := cli.FetchAvatar(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	_, _ = w.Write(data)
}

// userView 管理员用户列表/详情的展示包装（附生效额度）。
type userView struct {
	models.User
	EffectiveQuota int
}

func buildUserViews(users []models.User, defaultQuota int) []userView {
	out := make([]userView, 0, len(users))
	for _, u := range users {
		eq := defaultQuota
		if u.MonthlyRequestQuota != nil && *u.MonthlyRequestQuota > 0 {
			eq = *u.MonthlyRequestQuota
		}
		u.EffectiveQuota = eq
		out = append(out, userView{User: u, EffectiveQuota: eq})
	}
	return out
}

func itoa(n int) string { return fmt.Sprintf("%d", n) }
