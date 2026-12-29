package server

import (
	"context"
	"crypto/subtle"
	"log"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"embypanel/internal/models"
	"embypanel/internal/session"
)

// ---- 上下文与会话 ----

type ctxKey int

const ctxSessKey ctxKey = 1

// SessFrom 从请求上下文取会话（可能为 nil）。
func SessFrom(ctx context.Context) *session.Session {
	s, _ := ctx.Value(ctxSessKey).(*session.Session)
	return s
}

// cookieName 会话 Cookie 名。
const cookieName = "panel_session"

// preCSRFCookie 未登录页面（登录/激活）的双提交 CSRF Cookie。
const preCSRFCookie = "panel_csrf"

// WithSession 解析会话 Cookie 并注入上下文。
func (a *App) WithSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(cookieName); err == nil && c.Value != "" {
			if sess := a.Sessions.Get(c.Value); sess != nil {
				r = r.WithContext(context.WithValue(r.Context(), ctxSessKey, sess))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// RequireRole 统一角色鉴权中间件：后端强制校验，绝不依赖前端隐藏按钮。
// 未登录 → 跳转登录页；角色不符 → 403（防越权）。
func (a *App) RequireRole(role string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := SessFrom(r.Context())
		if sess == nil {
			if r.Header.Get("HX-Request") == "true" {
				w.Header().Set("HX-Redirect", "/login")
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if sess.Role != role {
			a.fail(w, r, http.StatusForbidden, "无权访问该页面")
			return
		}
		next(w, r)
	}
}

// ---- CSRF ----

// CSRF 校验所有非安全方法请求：
//   - 已登录：表单字段 csrf_token 或请求头 X-CSRF-Token 必须与会话令牌一致；
//   - 未登录（登录/激活页）：双提交 Cookie 模式，表单令牌必须与 panel_csrf Cookie 一致。
func (a *App) CSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		var want string
		if sess := SessFrom(r.Context()); sess != nil {
			want = sess.CSRF
		} else if c, err := r.Cookie(preCSRFCookie); err == nil {
			want = c.Value
		}
		got := r.Header.Get("X-CSRF-Token")
		if got == "" {
			got = r.FormValue("csrf_token")
		}
		if want == "" || got == "" || subtle.ConstantTimeCompare([]byte(want), []byte(got)) != 1 {
			a.fail(w, r, http.StatusForbidden, "CSRF 校验失败，请刷新页面重试")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ensurePreCSRF 为未登录表单页签发双提交 CSRF Cookie，返回令牌供模板嵌入。
func (a *App) ensurePreCSRF(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(preCSRFCookie); err == nil && len(c.Value) >= 32 {
		return c.Value
	}
	token := session.RandomToken()
	http.SetCookie(w, &http.Cookie{
		Name:     preCSRFCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   a.Cfg.SecureCookie,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   3600,
	})
	return token
}

// ---- 安全响应头 ----

// SecurityHeaders 全站安全头：防 MIME 嗅探、点击劫持、Referrer 泄露，
// CSP 限制脚本/样式来源（Bootstrap 与 htmx 走 CDN），动态响应禁止缓存。
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		h.Set("Content-Security-Policy",
			"default-src 'self'; "+
				"script-src 'self' https://cdn.jsdelivr.net; "+
				"style-src 'self' https://cdn.jsdelivr.net 'unsafe-inline'; "+
				"img-src 'self' https://image.tmdb.org data:; "+
				"connect-src 'self'; "+
				"frame-ancestors 'none'; "+
				"base-uri 'self'; "+
				"form-action 'self'")
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// ---- 限流（令牌桶，按 主体+接口 维度） ----

type bucket struct {
	tokens float64
	last   time.Time
}

// RateLimiter 内存令牌桶限流器。速率=每分钟 N 次，突发上限=N。
type RateLimiter struct {
	mu        sync.Mutex
	buckets   map[string]*bucket
	perMinute int
}

// NewRateLimiter 创建限流器。
func NewRateLimiter(perMinute int) *RateLimiter {
	if perMinute < 1 {
		perMinute = 30
	}
	return &RateLimiter{buckets: map[string]*bucket{}, perMinute: perMinute}
}

// SetRate 更新速率（系统配置变更时调用）。
func (rl *RateLimiter) SetRate(perMinute int) {
	rl.mu.Lock()
	if perMinute >= 1 {
		rl.perMinute = perMinute
	}
	rl.mu.Unlock()
}

// Allow 判断是否放行。
func (rl *RateLimiter) Allow(key string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	b, ok := rl.buckets[key]
	if !ok {
		b = &bucket{tokens: float64(rl.perMinute), last: now}
		rl.buckets[key] = b
	}
	elapsed := now.Sub(b.last).Seconds()
	b.last = now
	b.tokens += elapsed * float64(rl.perMinute) / 60.0
	if max := float64(rl.perMinute); b.tokens > max {
		b.tokens = max
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Cleanup 清理 10 分钟未活跃的桶。
func (rl *RateLimiter) Cleanup() {
	rl.mu.Lock()
	cutoff := time.Now().Add(-10 * time.Minute)
	for k, b := range rl.buckets {
		if b.last.Before(cutoff) {
			delete(rl.buckets, k)
		}
	}
	rl.mu.Unlock()
}

// RateLimit 接口级限流中间件。name 区分接口；主体=会话身份或来源 IP。
func (a *App) RateLimit(name string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		subject := clientIP(r)
		if sess := SessFrom(r.Context()); sess != nil {
			subject = sess.Role + ":" + itoa64(sess.ID)
		}
		if !a.Limiter.Allow(name + "|" + subject) {
			a.fail(w, r, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		next(w, r)
	}
}

// clientIP 取来源 IP（默认不信任代理头，避免伪造绕过限流；
// 反向代理部署时可在文档中说明调整）。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// ---- 审计辅助 ----

// auditEvent 依据当前会话构造审计事件。
func auditEvent(r *http.Request, action, targetType, targetID, detail string) models.AuditLog {
	e := models.AuditLog{
		Action: action, TargetType: targetType, TargetID: targetID,
		Detail: detail, IP: clientIP(r),
		ActorType: "anonymous",
	}
	if sess := SessFrom(r.Context()); sess != nil {
		e.ActorType = sess.Role
		e.ActorID = sess.ID
		e.ActorName = sess.Username
	}
	return e
}

// hstsHeader 仅在启用 Secure Cookie（HTTPS 部署）时追加 HSTS 头（L14）。
// HTTP 部署不得发送 HSTS，否则浏览器会强制升级导致站点不可用。
func hstsHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		next.ServeHTTP(w, r)
	})
}

// sensitiveRe 匹配错误信息中可能携带的密钥参数（TMDB api_key 查询串、Emby Token 头等）。
var sensitiveRe = regexp.MustCompile(`(?i)(api_key|api-key|apikey|X-Emby-Token)(=|:\s*)[^&\s"']+`)

// logErr 统一错误日志：先剥离 URL 中的密钥参数再输出（H4），避免密钥进入日志。
func logErr(where string, err error) {
	if err != nil {
		msg := sensitiveRe.ReplaceAllString(err.Error(), "$1$2***")
		log.Printf("[%s] %s", where, msg)
	}
}
