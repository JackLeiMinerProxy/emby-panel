package server

import (
	"net/http"
	"strings"
)

// SetupGate 全局初始化门禁（零配置一键启动）：
// 管理员表为空时，除 /setup 与静态资源外所有请求重定向到 /setup；
// 初始化完成后本中间件直接放行，原有鉴权/CSRF/限流逻辑完全不变。
func (a *App) SetupGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.SetupDone() {
			next.ServeHTTP(w, r)
			return
		}
		p := r.URL.Path
		if p == "/setup" || strings.HasPrefix(p, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		if isHTMX(r) {
			w.Header().Set("HX-Redirect", "/setup")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/setup", http.StatusFound) // 302
	})
}
