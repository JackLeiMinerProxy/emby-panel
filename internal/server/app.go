// Package server HTTP 应用：路由、模板渲染、业务处理器。
// 前端：html/template 自动转义 + htmx 局部刷新 + Bootstrap5（CDN，不打包）。
package server

import (
	"context"
	"html/template"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"embypanel/internal/config"
	"embypanel/internal/crypto"
	"embypanel/internal/emby"
	"embypanel/internal/models"
	"embypanel/internal/session"
	"embypanel/internal/store"
	"embypanel/internal/tmdb"
)

// App 应用上下文。
type App struct {
	Cfg        *config.Config
	Store      *store.Store
	Cipher     *crypto.Cipher
	Sessions   *session.Store
	Limiter    *RateLimiter
	LoginGuard *loginGuard                   // 登录失败锁定（L4）
	Templates  map[string]*template.Template // 页面名 → 模板集
	Base       *template.Template            // 布局+片段（htmx 局部渲染用）
	setupDone  atomic.Bool                   // 初始化完成标记（首位管理员已创建）
}

// InitSetupState 启动时判定初始化状态：管理员表非空或 setup_done=1 → 已初始化。
// 启动时不创建任何管理员账号；未初始化时 SetupGate 将全站重定向 /setup。
func (a *App) InitSetupState(ctx context.Context) error {
	n, err := a.Store.AdminCount(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		a.setupDone.Store(true)
		return nil
	}
	v, err := a.Store.GetConfig(ctx, "setup_done")
	if err != nil {
		return err
	}
	a.setupDone.Store(v == "1")
	return nil
}

// SetupDone 是否已完成初始化（并发安全）。
func (a *App) SetupDone() bool { return a.setupDone.Load() }

// markSetupDone /setup 成功创建首位管理员后标记完成（此后 /setup 返回 404）。
func (a *App) markSetupDone() { a.setupDone.Store(true) }

// NewApp 构造应用。
func NewApp(cfg *config.Config, st *store.Store, cipher *crypto.Cipher, sessions *session.Store, limiter *RateLimiter) *App {
	return &App{Cfg: cfg, Store: st, Cipher: cipher, Sessions: sessions, Limiter: limiter, LoginGuard: newLoginGuard()}
}

// Biz 读取业务配置。
// 密钥与地址：环境变量优先（安全硬性要求：密钥从环境变量读取，严禁硬编码）；
// 环境变量未提供时回退到后台系统配置页保存的数据库值（便于无环境变量部署）。
// 面板主密钥永远不经过这里，只来自 config.MasterKey。
func (a *App) Biz(ctx context.Context) (*store.BizConfig, error) {
	bc, err := a.Store.LoadBizConfig(ctx)
	if err != nil {
		return nil, err
	}
	if a.Cfg.EmbyURL != "" {
		bc.EmbyURL = a.Cfg.EmbyURL
	}
	if a.Cfg.EmbyAPIKey != "" {
		bc.EmbyAPIKey = a.Cfg.EmbyAPIKey
	}
	if a.Cfg.EmbyTemplateUserID != "" {
		bc.EmbyTemplateUserID = a.Cfg.EmbyTemplateUserID
	}
	if a.Cfg.TMDBAPIKey != "" {
		bc.TMDBAPIKey = a.Cfg.TMDBAPIKey
	}
	if a.Cfg.WebhookURL != "" {
		bc.WebhookURL = a.Cfg.WebhookURL
	}
	return bc, nil
}

// Emby 构造当前配置下的 Emby 客户端。
func (a *App) Emby(ctx context.Context) (*emby.Client, error) {
	bc, err := a.Biz(ctx)
	if err != nil {
		return nil, err
	}
	return emby.New(bc.EmbyURL, bc.EmbyAPIKey), nil
}

// TMDB 构造当前配置下的 TMDB 客户端。
func (a *App) TMDB(ctx context.Context) (*tmdb.Client, error) {
	bc, err := a.Biz(ctx)
	if err != nil {
		return nil, err
	}
	return tmdb.New(bc.TMDBAPIKey), nil
}

// ---- 模板 ----

// funcMap 模板辅助函数。全部返回纯文本，由 html/template 自动转义，
// 不提供任何 template.HTML 不安全渲染入口。
var funcMap = template.FuncMap{
	"fmtTime": func(t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		return t.Format("2006-01-02 15:04")
	},
	"fmtTimePtr": func(t *time.Time) string {
		if t == nil {
			return "—"
		}
		return t.Format("2006-01-02 15:04")
	},
	"fmtDatePtr": func(t *time.Time) string {
		if t == nil {
			return "—"
		}
		return t.Format("2006-01-02")
	},
	"add": func(x, y int) int { return x + y },
	"sub": func(x, y int) int { return x - y },
	"reqStatusText": func(s string) string {
		switch s {
		case models.ReqRequested:
			return "已求片"
		case models.ReqDownloading:
			return "下载中"
		case models.ReqCompleted:
			return "已入库"
		case models.ReqRejected:
			return "已拒绝"
		}
		return s
	},
	"reqStatusClass": func(s string) string {
		switch s {
		case models.ReqRequested:
			return "warning"
		case models.ReqDownloading:
			return "primary"
		case models.ReqCompleted:
			return "success"
		case models.ReqRejected:
			return "danger"
		}
		return "secondary"
	},
	"cardStatusText": func(s string) string {
		switch s {
		case models.CardUnused:
			return "未使用"
		case models.CardUsed:
			return "已使用"
		case models.CardVoid:
			return "已作废"
		}
		return s
	},
	"userStatusText": func(s string) string {
		switch s {
		case models.UserActive:
			return "正常"
		case models.UserDisabled:
			return "禁用"
		case models.UserArchived:
			return "归档"
		}
		return s
	},
	"mediaText": func(s string) string {
		if s == models.MediaTV {
			return "剧集"
		}
		return "电影"
	},
	"diffKindText": func(s string) string {
		switch s {
		case models.DiffAdded:
			return "Emby 新增"
		case models.DiffRemoved:
			return "Emby 已删除"
		case models.DiffChanged:
			return "信息不一致"
		}
		return s
	},
	"annKindText": func(s string) string {
		if s == models.AnnounceExternal {
			return "站外公告"
		}
		return "站内公告"
	},
	"renewKindText": func(s string) string {
		switch s {
		case "renew":
			return "续费"
		case "redeem":
			return "卡密兑换"
		case "whitelist_redeem":
			return "白名单兑换(仅记日志)"
		case "admin_adjust":
			return "管理员调整"
		case "import":
			return "导入"
		case "gift":
			return "首次赠送"
		case "whitelist":
			return "白名单变更"
		}
		return s
	},
	"posterURL": func(p string) string {
		if p == "" {
			return ""
		}
		return tmdb.ImageBase + "w92" + p
	},
}

// LoadTemplates 解析全部模板：
//   - layout + partials + fragments 组成基础集；
//   - 每个页面克隆基础集后解析自身（页面统一定义 "content"）；
//   - fragments 可独立渲染（htmx 局部刷新）。
func (a *App) LoadTemplates(fsys fs.FS) error {
	base, err := template.New("base").Funcs(funcMap).ParseFS(fsys,
		"templates/layout.html", "templates/partials/*.html", "templates/fragments/*.html")
	if err != nil {
		return err
	}
	a.Base = base
	a.Templates = map[string]*template.Template{}
	pages, err := fs.Glob(fsys, "templates/pages/*.html")
	if err != nil {
		return err
	}
	for _, p := range pages {
		clone, err := base.Clone()
		if err != nil {
			return err
		}
		if _, err := clone.ParseFS(fsys, p); err != nil {
			return err
		}
		name := strings.TrimSuffix(path.Base(p), ".html")
		a.Templates[name] = clone
	}
	return nil
}

// baseData 页面公共数据（会话、CSRF、当前年份）。
func (a *App) baseData(r *http.Request) map[string]any {
	m := map[string]any{"Year": time.Now().Year(), "Path": r.URL.Path}
	if sess := SessFrom(r.Context()); sess != nil {
		m["Sess"] = sess
		m["CSRF"] = sess.CSRF
	}
	return m
}

// renderPage 渲染完整页面（layout + content）。
func (a *App) renderPage(w http.ResponseWriter, r *http.Request, name string, data map[string]any) {
	t, ok := a.Templates[name]
	if !ok {
		logErr("render", errString("模板不存在: "+name))
		http.Error(w, "内部错误", http.StatusInternalServerError)
		return
	}
	for k, v := range a.baseData(r) {
		if _, exists := data[k]; !exists {
			data[k] = v
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.ExecuteTemplate(w, "layout", data); err != nil {
		logErr("render:"+name, err)
	}
}

// renderFrag 渲染 htmx 片段（无布局）。
func (a *App) renderFrag(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := a.Base.ExecuteTemplate(w, name, data); err != nil {
		logErr("frag:"+name, err)
	}
}

// fail 统一错误输出：htmx 请求返回错误片段（app.js 已配置 4xx/5xx 也交换），
// 普通请求返回错误页。401 的 htmx 请求通过 HX-Redirect 跳转登录。
func (a *App) fail(w http.ResponseWriter, r *http.Request, code int, msg string) {
	if r.Header.Get("HX-Request") == "true" {
		if code == http.StatusUnauthorized {
			w.Header().Set("HX-Redirect", "/login")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(code)
		a.renderFrag(w, "error_frag", map[string]any{"Msg": msg})
		return
	}
	w.WriteHeader(code)
	a.renderPage(w, r, "error", map[string]any{"Msg": msg, "Code": code})
}

// okFrag 成功提示片段（htmx 局部刷新用）。
func (a *App) okFrag(w http.ResponseWriter, msg string) {
	a.renderFrag(w, "ok_frag", map[string]any{"Msg": msg})
}

type errString string

func (e errString) Error() string { return string(e) }
