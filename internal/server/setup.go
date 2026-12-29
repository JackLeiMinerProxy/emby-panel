package server

import (
	"net/http"
	"unicode/utf8"

	"embypanel/internal/crypto"
)

// handleSetupPage GET /setup 首位管理员创建页。
// 仅管理员表为空时开放；已初始化后返回 404（自动禁用）。
func (a *App) handleSetupPage(w http.ResponseWriter, r *http.Request) {
	if a.SetupDone() {
		a.fail(w, r, http.StatusNotFound, "页面不存在")
		return
	}
	token := a.ensurePreCSRF(w, r)
	a.renderPage(w, r, "setup", map[string]any{"CSRF": token})
}

// handleSetupSubmit POST /setup 创建首位管理员（bcrypt 单向哈希存储）。
// 并发安全：store 层咨询事务锁 + 管理员空表检查，只有一个请求能创建成功；
// 成功同事务置 setup_done=1 并写审计，随后跳转登录页。
func (a *App) handleSetupSubmit(w http.ResponseWriter, r *http.Request) {
	if a.SetupDone() {
		a.fail(w, r, http.StatusNotFound, "页面不存在")
		return
	}
	username := formStr(r, "username", 64)
	if utf8.RuneCountInString(username) < 3 {
		a.fail(w, r, http.StatusBadRequest, "用户名至少 3 个字符")
		return
	}
	password := r.FormValue("password")
	if err := crypto.ValidatePassword(password); err != nil {
		a.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	hash, err := crypto.HashPassword(password)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "密码哈希失败")
		return
	}
	created, err := a.Store.SetupFirstAdmin(r.Context(), username, hash, clientIP(r))
	if err != nil {
		logErr("setup.submit", err)
		a.fail(w, r, http.StatusInternalServerError, "创建管理员失败，请重试")
		return
	}
	if !created {
		// 并发请求已完成初始化：本页面随之禁用。
		a.markSetupDone()
		a.fail(w, r, http.StatusConflict, "初始化已完成，请直接登录")
		return
	}
	a.markSetupDone()
	if isHTMX(r) {
		w.Header().Set("HX-Redirect", "/login")
		a.okFrag(w, "首位管理员创建成功，正在跳转登录页…")
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
