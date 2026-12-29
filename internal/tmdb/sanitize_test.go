package tmdb

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestSanitizeTransportErr H4：传输错误不得携带含 api_key 的完整 URL。
func TestSanitizeTransportErr(t *testing.T) {
	inner := errors.New("connection refused")
	ue := &url.Error{
		Op:  "Get",
		URL: "https://api.themoviedb.org/3/search/multi?api_key=SUPERSECRETKEY&query=x",
		Err: inner,
	}
	got := sanitizeTransportErr(ue)
	s := got.Error()
	if strings.Contains(s, "SUPERSECRETKEY") || strings.Contains(s, "api_key") || strings.Contains(s, "themoviedb.org") {
		t.Fatalf("脱敏后仍泄露 URL/密钥: %s", s)
	}
	if !strings.Contains(s, "Get") || !strings.Contains(s, "connection refused") {
		t.Fatalf("应保留操作类型与底层原因: %s", s)
	}
	// 包装后的错误同样可脱敏（errors.As 穿透 %w）。
	wrapped := fmt.Errorf("tmdb 搜索失败: %w", ue)
	s2 := sanitizeTransportErr(wrapped).Error()
	if strings.Contains(s2, "SUPERSECRETKEY") {
		t.Fatalf("包装错误脱敏失败: %s", s2)
	}
	// 非 url.Error 原样返回。
	plain := errors.New("普通错误")
	if sanitizeTransportErr(plain) != plain {
		t.Fatal("非传输错误应原样返回")
	}
}

// TestSameHostRedirect 重定向策略：同主机放行、跨主机拒绝、次数上限。
func TestSameHostRedirect(t *testing.T) {
	mk := func(raw string) *http.Request {
		r, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first := mk("https://api.themoviedb.org/3/search")
	if err := sameHostRedirect(first, nil); err != nil {
		t.Fatalf("首次请求应放行: %v", err)
	}
	same := mk("https://api.themoviedb.org/3/other")
	if err := sameHostRedirect(same, []*http.Request{first}); err != nil {
		t.Fatalf("同主机重定向应放行: %v", err)
	}
	cross := mk("https://evil.example.com/steal")
	if err := sameHostRedirect(cross, []*http.Request{first}); err == nil {
		t.Fatal("跨主机重定向必须拒绝（防密钥随重定向外泄）")
	}
	via := make([]*http.Request, 5)
	for i := range via {
		via[i] = first
	}
	if err := sameHostRedirect(same, via); err == nil {
		t.Fatal("重定向次数达到上限必须拒绝")
	}
}
