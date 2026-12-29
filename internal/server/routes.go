package server

import (
	"io/fs"
	"net/http"

	"embypanel/web"
)

// Routes 组装全部路由。统一鉴权中间件 + 角色校验 + CSRF + 限流，
// 普通用户无法访问任何管理员路由（后端强制，不靠前端隐藏）。
func (a *App) Routes() http.Handler {
	mux := http.NewServeMux()

	// 静态资源（Bootstrap/htmx 走 CDN，这里只有自有 app.js/app.css）
	staticFS, _ := fs.Sub(web.FS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	// ---- 公开 ----
	mux.HandleFunc("GET /{$}", a.handleRoot)
	mux.HandleFunc("GET /login", a.handleLoginPage)
	mux.Handle("POST /login", a.RateLimit("login", a.handleLogin))
	mux.HandleFunc("GET /activate", a.handleActivatePage)
	mux.Handle("POST /activate", a.RateLimit("activate", a.handleActivate))
	mux.Handle("POST /logout", a.RequireRoleAny(a.handleLogout))
	mux.HandleFunc("GET /avatar/{id}", a.handleAvatar)

	// ---- 初始化引导（管理员表为空时开放；已初始化后 /setup 返回 404）----
	mux.HandleFunc("GET /setup", a.handleSetupPage)
	mux.Handle("POST /setup", a.RateLimit("setup", a.handleSetupSubmit))

	// ---- 管理员 ----
	admin := func(h http.HandlerFunc) http.Handler { return a.RequireRole("admin", h) }
	mux.Handle("GET /admin", admin(a.handleAdminDashboard))

	mux.Handle("GET /admin/users", admin(a.handleAdminUsers))
	mux.Handle("GET /admin/users/{id}", admin(a.handleAdminUserDetail))
	mux.Handle("POST /admin/users/{id}/save", admin(a.handleAdminUserSave))
	mux.Handle("POST /admin/users/{id}/renew", admin(a.handleAdminUserRenew))
	mux.Handle("POST /admin/users/{id}/password/emby", admin(a.handleAdminPasswordEmby))
	mux.Handle("POST /admin/users/{id}/password/local", admin(a.handleAdminPasswordLocal))
	mux.Handle("POST /admin/users/batch", admin(a.handleAdminUsersBatch))

	mux.Handle("GET /admin/sync", admin(a.handleAdminSyncPage))
	mux.Handle("POST /admin/sync/run", a.RateLimit("sync", a.RequireRole("admin", a.handleAdminSyncRun)))
	mux.Handle("POST /admin/sync/handle", admin(a.handleAdminSyncHandle))

	mux.Handle("GET /admin/import", admin(a.handleAdminImportPage))
	mux.Handle("GET /admin/import/template", admin(a.handleImportTemplate))
	mux.Handle("POST /admin/import/preview", a.RateLimit("import", a.RequireRole("admin", a.handleImportPreview)))
	mux.Handle("POST /admin/import/commit", a.RateLimit("import", a.RequireRole("admin", a.handleImportCommit)))

	mux.Handle("POST /admin/export/users", a.RateLimit("export", a.RequireRole("admin", a.handleExportUsers)))
	mux.Handle("GET /admin/export/renewals", admin(a.handleExportRenewals))
	mux.Handle("GET /admin/export/requests", admin(a.handleExportRequests))
	mux.Handle("GET /admin/export/cards", admin(a.handleExportCards))
	mux.Handle("GET /admin/export/cards/text", admin(a.handleExportCardsText))
	mux.Handle("GET /admin/export/audit", admin(a.handleExportAudit))

	mux.Handle("GET /admin/cards", admin(a.handleAdminCards))
	mux.Handle("POST /admin/cards/generate", a.RateLimit("cardgen", a.RequireRole("admin", a.handleCardGenerate)))
	mux.Handle("POST /admin/cards/void", admin(a.handleCardVoid))

	mux.Handle("GET /admin/requests", admin(a.handleAdminRequests))
	mux.Handle("POST /admin/requests/{id}/status", admin(a.handleAdminRequestStatus))

	mux.Handle("GET /admin/announcements", admin(a.handleAdminAnnouncements))
	mux.Handle("POST /admin/announcements/save", admin(a.handleAdminAnnouncementSave))

	mux.Handle("GET /admin/settings", admin(a.handleAdminSettings))
	mux.Handle("POST /admin/settings/save", admin(a.handleAdminSettingsSave))
	mux.Handle("POST /admin/settings/password", a.RateLimit("password", a.RequireRole("admin", a.handleAdminSelfPassword)))

	mux.Handle("GET /admin/audit", admin(a.handleAdminAudit))

	// ---- 普通用户 ----
	user := func(h http.HandlerFunc) http.Handler { return a.RequireRole("user", h) }
	mux.Handle("GET /me", user(a.handleMe))
	mux.Handle("GET /me/requests", user(a.handleMyRequests))
	mux.Handle("GET /me/request/new", user(a.handleRequestNewPage))
	mux.Handle("GET /me/tmdb/search", a.RateLimit("tmdb", a.RequireRole("user", a.handleTMDBSearch)))
	mux.Handle("POST /me/requests", a.RateLimit("request", a.RequireRole("user", a.handleRequestSubmit)))
	mux.Handle("POST /me/requests/{id}/cancel", a.RateLimit("request", a.RequireRole("user", a.handleRequestCancel)))
	mux.Handle("POST /me/redeem", a.RateLimit("redeem", a.RequireRole("user", a.handleRedeem)))
	mux.Handle("POST /me/password", a.RateLimit("password", a.RequireRole("user", a.handleChangePassword)))
	mux.Handle("GET /me/announcements", user(a.handleMyAnnouncements))

	// 公告弹窗（登录用户）
	mux.Handle("GET /announcements/pending", a.RequireRoleAny(a.handleAnnouncementsPending))
	mux.Handle("POST /announcements/read", a.RateLimit("annread", a.RequireRoleAny(a.handleAnnouncementRead)))

	// 全局中间件链：安全头 → 初始化门禁 → 会话解析 → CSRF → 路由
	var h http.Handler = mux
	h = a.CSRF(h)
	h = a.WithSession(h)
	h = a.SetupGate(h)
	h = SecurityHeaders(h)
	if a.Cfg.SecureCookie {
		h = hstsHeader(h) // L14：仅 HTTPS 部署（启用 Secure Cookie）时发送 HSTS
	}
	return h
}

// RequireRoleAny 任意已登录角色（登出、公告、头像）。
func (a *App) RequireRoleAny(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if SessFrom(r.Context()) == nil {
			if isHTMX(r) {
				w.Header().Set("HX-Redirect", "/login")
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

func (a *App) handleRoot(w http.ResponseWriter, r *http.Request) {
	if sess := SessFrom(r.Context()); sess != nil {
		loginRedirect(w, r, sess.Role)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
