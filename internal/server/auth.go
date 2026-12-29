package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/crypto"
	"embypanel/internal/emby"
	"embypanel/internal/models"
	"embypanel/internal/session"
	"embypanel/internal/store"
)

// setSessionCookie 写入会话 Cookie（HttpOnly + SameSite=Lax，HTTPS 部署加 Secure）。
func (a *App) setSessionCookie(w http.ResponseWriter, sess *session.Session) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    sess.Token,
		Path:     "/",
		HttpOnly: true,
		Secure:   a.Cfg.SecureCookie,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(time.Until(sess.ExpiresAt).Seconds()),
	})
}

// loginRedirect 登录成功后的跳转（htmx 用 HX-Redirect）。
func loginRedirect(w http.ResponseWriter, r *http.Request, role string) {
	target := "/me"
	if role == models.RoleAdmin {
		target = "/admin"
	}
	if isHTMX(r) {
		w.Header().Set("HX-Redirect", target)
		w.WriteHeader(http.StatusOK)
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// handleLoginPage GET /login
func (a *App) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if sess := SessFrom(r.Context()); sess != nil {
		loginRedirect(w, r, sess.Role)
		return
	}
	token := a.ensurePreCSRF(w, r)
	a.renderPage(w, r, "login", map[string]any{"CSRF": token})
}

// handleLogin POST /login
// 校验顺序（后端强制）：
//  1. 本地管理员表 bcrypt；
//  2. 面板用户 local_password_hash（bcrypt，登录唯一凭证，绝不读取 encrypted_password）；
//  3. 用户无本地密码 → Emby AuthenticateByName 兜底；面板无此用户时 Emby 认证
//     成功则自动绑定入库（发放一次性首次赠送）。
func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	username := formStr(r, "username", 64)
	password := r.FormValue("password")
	if len(password) > 72 {
		password = password[:72]
	}
	if username == "" || password == "" {
		a.fail(w, r, http.StatusBadRequest, "请输入用户名和密码")
		return
	}

	// 1) 管理员
	if adm, err := a.Store.AdminByUsername(ctx, username); err == nil {
		if crypto.CheckPassword(adm.PasswordHash, password) {
			sess := a.Sessions.Create(models.RoleAdmin, adm.ID, adm.Username)
			a.setSessionCookie(w, sess)
			a.Store.Audit(ctx, auditEvent(r, "login", "admin", fmt.Sprintf("%d", adm.ID), "管理员登录成功"))
			loginRedirect(w, r, models.RoleAdmin)
			return
		}
		a.Store.Audit(ctx, auditEvent(r, "login_failed", "admin", username, "管理员密码错误"))
		a.fail(w, r, http.StatusUnauthorized, "用户名或密码错误")
		return
	}

	// 2) 面板用户（本地 bcrypt 优先）
	u, err := a.Store.UserByUsername(ctx, username)
	if err == nil {
		if u.LocalPasswordHash != "" {
			if crypto.CheckPassword(u.LocalPasswordHash, password) {
				a.userLoginSuccess(w, r, u)
				return
			}
			a.Store.Audit(ctx, auditEvent(r, "login_failed", "user", username, "面板密码错误"))
			a.fail(w, r, http.StatusUnauthorized, "用户名或密码错误")
			return
		}
		// 无本地密码 → Emby 兜底
		ru, aerr := a.embyAuthenticate(ctx, username, password)
		if aerr != nil {
			a.Store.Audit(ctx, auditEvent(r, "login_failed", "user", username, "Emby 认证失败"))
			a.fail(w, r, http.StatusUnauthorized, "用户名或密码错误")
			return
		}
		// 认证通过：只刷新基础信息，绝不覆盖本地业务字段
		_ = a.Store.InTx(ctx, func(tx pgx.Tx) error {
			return store.UpdateBasicInfoTx(ctx, tx, u.ID, ru.Name, avatarPath(ru), ru.IsAdmin())
		})
		u.Username = ru.Name
		a.userLoginSuccess(w, r, u)
		return
	}
	if !errors.Is(err, store.ErrNotFound) {
		logErr("login.query", err)
		a.fail(w, r, http.StatusInternalServerError, "系统繁忙，请稍后再试")
		return
	}

	// 3) 面板无此用户 → Emby 认证成功则首次绑定入库
	ru, aerr := a.embyAuthenticate(ctx, username, password)
	if aerr != nil {
		a.fail(w, r, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	bc, err := a.Biz(ctx)
	if err != nil {
		logErr("login.biz", err)
		a.fail(w, r, http.StatusInternalServerError, "系统繁忙，请稍后再试")
		return
	}
	var newID int64
	err = a.Store.InTx(ctx, func(tx pgx.Tx) error {
		// 并发兜底：可能已被其他请求绑定
		if exist, e := store.UserByEmbyIDTx(ctx, tx, ru.ID); e == nil {
			newID = exist.ID
			return nil
		}
		id, e := store.CreateUserTx(ctx, tx, &models.User{
			EmbyUserID: ru.ID, Username: ru.Name, AvatarURL: avatarPath(ru),
			IsAdminEmby: ru.IsAdmin(), Status: models.UserActive, MaxStream: ru.MaxStream(),
		})
		if e != nil {
			return e
		}
		newID = id
		if _, e := store.GrantFirstGiftTx(ctx, tx, id, bc.FirstGiftQuota); e != nil {
			return e
		}
		return store.AuditTx(ctx, tx, auditEvent(r, "user_first_bind", "user", fmt.Sprintf("%d", id),
			"Emby 认证首次绑定入库: "+ru.Name))
	})
	if err != nil {
		logErr("login.bind", err)
		a.fail(w, r, http.StatusInternalServerError, "系统繁忙，请稍后再试")
		return
	}
	u, err = a.Store.UserByID(ctx, newID)
	if err != nil {
		logErr("login.reload", err)
		a.fail(w, r, http.StatusInternalServerError, "系统繁忙，请稍后再试")
		return
	}
	a.userLoginSuccess(w, r, u)
}

func (a *App) userLoginSuccess(w http.ResponseWriter, r *http.Request, u *models.User) {
	sess := a.Sessions.Create(models.RoleUser, u.ID, u.Username)
	a.setSessionCookie(w, sess)
	a.Store.Audit(r.Context(), auditEvent(r, "login", "user", fmt.Sprintf("%d", u.ID), "用户登录成功: "+u.Username))
	loginRedirect(w, r, models.RoleUser)
}

func (a *App) embyAuthenticate(ctx context.Context, username, password string) (*emby.RemoteUser, error) {
	cli, err := a.Emby(ctx)
	if err != nil {
		return nil, err
	}
	if !cli.Configured() {
		return nil, errors.New("Emby 未配置")
	}
	return cli.AuthenticateByName(ctx, username, password)
}

// handleLogout POST /logout
func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	if sess := SessFrom(r.Context()); sess != nil {
		a.Store.Audit(r.Context(), auditEvent(r, "logout", sess.Role, fmt.Sprintf("%d", sess.ID), "登出"))
		a.Sessions.Destroy(sess.Token)
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	if isHTMX(r) {
		w.Header().Set("HX-Redirect", "/login")
		w.WriteHeader(http.StatusOK)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// handleActivatePage GET /activate
func (a *App) handleActivatePage(w http.ResponseWriter, r *http.Request) {
	if sess := SessFrom(r.Context()); sess != nil {
		loginRedirect(w, r, sess.Role)
		return
	}
	token := a.ensurePreCSRF(w, r)
	a.renderPage(w, r, "activate", map[string]any{"CSRF": token})
}

// handleActivate POST /activate 卡密激活（重点流程）。
// 事务内：创建用户（强制双存）→ 锁定卡密校验未使用 → 按 valid_days 设置到期 →
// 发放一次性首次赠送 → 台账 + 审计。一张卡密只能兑换一次（FOR UPDATE 防并发）。
func (a *App) handleActivate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	code := strings.ToUpper(formStr(r, "code", 64))
	username := formStr(r, "username", 32)
	password := r.FormValue("password")
	if code == "" || username == "" || password == "" {
		a.fail(w, r, http.StatusBadRequest, "卡密、用户名、密码均不能为空")
		return
	}
	if len([]rune(username)) < 2 {
		a.fail(w, r, http.StatusBadRequest, "用户名至少 2 个字符")
		return
	}
	if err := crypto.ValidatePassword(password); err != nil {
		a.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if !a.Cipher.Available() {
		a.fail(w, r, http.StatusServiceUnavailable, "服务器主密钥缺失，无法激活，请联系管理员")
		return
	}
	// 用户名占用检查（面板）
	if _, err := a.Store.UserByUsername(ctx, username); err == nil {
		a.fail(w, r, http.StatusConflict, "用户名已被占用，请更换")
		return
	}
	// 卡密预检（事务内还会加锁复核）
	if _, err := a.Store.CardByCode(ctx, code); err != nil {
		a.fail(w, r, http.StatusBadRequest, "卡密无效、已使用或已作废")
		return
	}

	bc, err := a.Biz(ctx)
	if err != nil {
		logErr("activate.biz", err)
		a.fail(w, r, http.StatusInternalServerError, "系统繁忙，请稍后再试")
		return
	}
	cli, err := a.Emby(ctx)
	if err != nil {
		logErr("activate.emby", err)
		a.fail(w, r, http.StatusInternalServerError, "系统繁忙，请稍后再试")
		return
	}

	// Emby 侧用户名冲突检查 + 创建 Emby 用户（复制模板用户全部权限策略）
	embyID := ""
	embyCreated := false
	embyWarning := ""
	if cli.Configured() {
		if exist, e := cli.FindUserByName(ctx, username); e == nil && exist != nil {
			a.fail(w, r, http.StatusConflict, "该用户名在 Emby 已存在，请直接登录或联系管理员")
			return
		}
		id, e := cli.CreateUser(ctx, username)
		if e != nil {
			a.fail(w, r, http.StatusBadGateway, "Emby 创建用户失败，请稍后再试或联系管理员")
			return
		}
		embyID, embyCreated = id, true
		if e := cli.SetPassword(ctx, id, password); e != nil {
			embyWarning = "Emby 密码设置失败，请联系管理员"
			logErr("activate.emby.password", e)
		}
		if bc.EmbyTemplateUserID != "" {
			if e := cli.ApplyTemplatePolicy(ctx, bc.EmbyTemplateUserID, id, 0); e != nil {
				embyWarning = "模板权限复制失败，请联系管理员"
				logErr("activate.emby.policy", e)
			}
		}
	} else {
		embyID = "local-" + session.RandomToken()[:16] // 未配置 Emby：本地占位绑定
	}

	// 强制双存：bcrypt + AES-GCM（明文仅此刻驻留内存）
	hash, err := crypto.HashPassword(password)
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	enc, err := a.Cipher.Encrypt(password)
	if err != nil {
		a.fail(w, r, http.StatusServiceUnavailable, "主密钥不可用，无法激活")
		return
	}

	var newExpire time.Time
	err = a.Store.InTx(ctx, func(tx pgx.Tx) error {
		id, e := store.CreateUserTx(ctx, tx, &models.User{
			EmbyUserID: embyID, Username: username, Status: models.UserActive,
			LocalPasswordHash: hash, EncryptedPassword: enc,
		})
		if e != nil {
			return e
		}
		card, e := store.RedeemCardTx(ctx, tx, code, id)
		if e != nil {
			return e
		}
		newExpire = time.Now().AddDate(0, 0, card.ValidDays)
		if _, _, e := store.RenewUserTx(ctx, tx, id, card.ValidDays, username, "redeem", code, "卡密激活"); e != nil {
			return e
		}
		if _, e := store.GrantFirstGiftTx(ctx, tx, id, bc.FirstGiftQuota); e != nil {
			return e
		}
		return store.AuditTx(ctx, tx, auditEvent(r, "card_activate", "user", fmt.Sprintf("%d", id),
			fmt.Sprintf("卡密激活 username=%s code=%s days=%d", username, code, card.ValidDays)))
	})
	if err != nil {
		// 事务失败：清理刚创建的 Emby 用户，避免残留
		if embyCreated && cli.Configured() {
			if e := cli.DeleteUser(ctx, embyID); e != nil {
				logErr("activate.cleanup", e)
			}
		}
		if errors.Is(err, store.ErrCardInvalid) {
			a.fail(w, r, http.StatusBadRequest, "卡密无效、已使用或已作废")
			return
		}
		logErr("activate.tx", err)
		a.fail(w, r, http.StatusInternalServerError, "激活失败，请稍后再试")
		return
	}
	_ = newExpire
	msg := "激活成功！请前往登录页使用新账号登录。"
	if embyWarning != "" {
		msg += "（注意：" + embyWarning + "）"
	}
	a.renderFrag(w, "activate_ok", map[string]any{"Msg": msg, "Username": username})
}

// handleChangePassword POST /me/password 用户自助改密。
// mode=local：改面板本地密码（有本地哈希校验 bcrypt；无本地哈希用 Emby 校验原密码）。
// mode=emby：改 Emby 密码（原密码经 Emby AuthenticateByName 校验）。
// 两种模式都强制双存 local_password_hash + encrypted_password。
func (a *App) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sess := SessFrom(ctx)
	u, err := a.Store.UserByID(ctx, sess.ID)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "用户不存在")
		return
	}
	mode := formStr(r, "mode", 10)
	oldPw := r.FormValue("old_password")
	newPw := r.FormValue("new_password")
	if len(oldPw) > 72 {
		oldPw = oldPw[:72]
	}
	if err := crypto.ValidatePassword(newPw); err != nil {
		a.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if !a.Cipher.Available() {
		a.fail(w, r, http.StatusServiceUnavailable, "服务器主密钥缺失，无法修改密码")
		return
	}

	switch mode {
	case "local":
		if u.LocalPasswordHash != "" {
			if !crypto.CheckPassword(u.LocalPasswordHash, oldPw) {
				a.fail(w, r, http.StatusUnauthorized, "原密码错误")
				return
			}
		} else {
			if _, e := a.embyAuthenticate(ctx, u.Username, oldPw); e != nil {
				a.fail(w, r, http.StatusUnauthorized, "原密码错误")
				return
			}
		}
	case "emby":
		if _, e := a.embyAuthenticate(ctx, u.Username, oldPw); e != nil {
			a.fail(w, r, http.StatusUnauthorized, "Emby 原密码错误")
			return
		}
		cli, e := a.Emby(ctx)
		if e != nil || !cli.Configured() {
			a.fail(w, r, http.StatusServiceUnavailable, "Emby 未配置，无法修改 Emby 密码")
			return
		}
		if e := cli.SetPassword(ctx, u.EmbyUserID, newPw); e != nil {
			logErr("password.emby", e)
			a.fail(w, r, http.StatusBadGateway, "Emby 密码修改失败，请稍后再试")
			return
		}
	default:
		a.fail(w, r, http.StatusBadRequest, "未知的修改类型")
		return
	}

	hash, err := crypto.HashPassword(newPw)
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	enc, err := a.Cipher.Encrypt(newPw)
	if err != nil {
		a.fail(w, r, http.StatusServiceUnavailable, "主密钥不可用")
		return
	}
	err = a.Store.InTx(ctx, func(tx pgx.Tx) error {
		if e := store.SetPasswordDualTx(ctx, tx, u.ID, hash, enc); e != nil {
			return e
		}
		return store.AuditTx(ctx, tx, auditEvent(r, "password_change_self", "user", fmt.Sprintf("%d", u.ID),
			"用户自助修改密码 mode="+mode+"（双存）"))
	})
	if err != nil {
		logErr("password.tx", err)
		a.fail(w, r, http.StatusInternalServerError, "保存失败，请稍后再试")
		return
	}
	a.okFrag(w, "密码修改成功")
}

// avatarPath 由 Emby 用户信息生成头像代理路径（不暴露 Emby 地址）。
func avatarPath(u *emby.RemoteUser) string {
	if u.PrimaryImageTag != "" {
		return "/avatar/" + u.ID
	}
	return ""
}
