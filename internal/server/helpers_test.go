package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"embypanel/internal/models"
)

// postForm 构造带表单体的 POST 请求。
func postForm(vals url.Values) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(vals.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

func TestParseDateFlexible(t *testing.T) {
	ok := []string{
		"2026-12-31",
		"2026-12-31 10:30",
		"2026-12-31 10:30:00",
		"2026-12-31T10:30:00Z",
	}
	for _, s := range ok {
		tm, err := parseDateFlexible(s)
		if err != nil {
			t.Fatalf("应可解析 %q: %v", s, err)
		}
		if tm.Year() != 2026 || tm.Month() != 12 || tm.Day() != 31 {
			t.Fatalf("解析结果异常 %q → %v", s, tm)
		}
	}
	for _, s := range []string{"", "abc", "2026-13-45", "31/12/2026"} {
		if _, err := parseDateFlexible(s); err == nil {
			t.Fatalf("非法日期 %q 应报错", s)
		}
	}
}

// validBcrypt 合法格式样例（cost=10，53 位摘要），仅用于格式校验测试。
const validBcrypt = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"

func TestValidateImportRow(t *testing.T) {
	base := func() models.ImportRow {
		return models.ImportRow{
			Line: 2, EmbyUserID: "emby-id-1", Username: "用户",
			ExpireAt: "2026-12-31", IsWhitelist: "false", MaxStream: "2",
			Quota: "", Used: "0", Note: "备注", Status: "active",
		}
	}
	// 合法行（含纯哈希分支）
	r := base()
	r.BcryptHash = validBcrypt
	validateImportRow(&r)
	if len(r.Errors) != 0 {
		t.Fatalf("合法行不应有错误: %v", r.Errors)
	}
	// 合法行（明文分支）
	r = base()
	r.PlainPassword = "secret123"
	validateImportRow(&r)
	if len(r.Errors) != 0 {
		t.Fatalf("合法明文行不应有错误: %v", r.Errors)
	}

	bad := []struct {
		name   string
		mutate func(*models.ImportRow)
	}{
		{"缺少ID", func(r *models.ImportRow) { r.EmbyUserID = "" }},
		{"ID过长", func(r *models.ImportRow) { r.EmbyUserID = strings.Repeat("x", 65) }},
		{"用户名过长", func(r *models.ImportRow) { r.Username = strings.Repeat("名", 65) }},
		{"日期非法", func(r *models.ImportRow) { r.ExpireAt = "not-a-date" }},
		{"白名单值非法", func(r *models.ImportRow) { r.IsWhitelist = "maybe" }},
		{"并发超上限", func(r *models.ImportRow) { r.MaxStream = "101" }},
		{"并发负数", func(r *models.ImportRow) { r.MaxStream = "-1" }},
		{"额度负数", func(r *models.ImportRow) { r.Quota = "-2" }},
		{"已用非整数", func(r *models.ImportRow) { r.Used = "abc" }},
		{"状态非法", func(r *models.ImportRow) { r.Status = "banned" }},
		{"备注过长", func(r *models.ImportRow) { r.Note = strings.Repeat("注", 501) }},
		{"哈希格式非法", func(r *models.ImportRow) { r.BcryptHash = "$2a$10$short" }},
		{"明文过短", func(r *models.ImportRow) { r.PlainPassword = "12345" }},
		{"明文过长", func(r *models.ImportRow) { r.PlainPassword = strings.Repeat("a", 73) }},
		{"哈希明文互斥", func(r *models.ImportRow) { r.BcryptHash = validBcrypt; r.PlainPassword = "secret123" }},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			row := base()
			c.mutate(&row)
			validateImportRow(&row)
			if len(row.Errors) == 0 {
				t.Fatalf("%s 应产生校验错误", c.name)
			}
		})
	}
}

func TestNormalizeCode(t *testing.T) {
	cases := map[string]string{
		" abcd-efgh-jkmn-pqrs ": "ABCD-EFGH-JKMN-PQRS",
		"ABCD":                  "ABCD",
		"":                      "",
	}
	for in, want := range cases {
		if got := normalizeCode(in); got != want {
			t.Fatalf("normalizeCode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFormBool(t *testing.T) {
	for _, v := range []string{"1", "true", "on", "yes", "TRUE", " True "} {
		if !formBool(postForm(url.Values{"x": {v}}), "x") {
			t.Fatalf("%q 应解析为 true", v)
		}
	}
	for _, v := range []string{"0", "false", "no", "off", "", "2"} {
		if formBool(postForm(url.Values{"x": {v}}), "x") {
			t.Fatalf("%q 应解析为 false", v)
		}
	}
}

func TestFormStrTruncate(t *testing.T) {
	r := postForm(url.Values{"x": {"  abcdef  "}})
	if got := formStr(r, "x", 3); got != "abc" {
		t.Fatalf("应去空白并截断, got %q", got)
	}
}

func TestFormInt(t *testing.T) {
	r := postForm(url.Values{"a": {"42"}, "b": {"abc"}, "c": {""}})
	if got := formInt(r, "a", -1); got != 42 {
		t.Fatalf("formInt a = %d", got)
	}
	if got := formInt(r, "b", -1); got != -1 {
		t.Fatalf("非法整数应回退默认, got %d", got)
	}
	if got := formInt(r, "c", 7); got != 7 {
		t.Fatalf("空值应回退默认, got %d", got)
	}
}

func TestFormIDs(t *testing.T) {
	r := postForm(url.Values{"ids": {"1,2, 3", "4", "abc", "-5", "0"}})
	got := formIDs(r, "ids")
	want := []int64{1, 2, 3, 4}
	if len(got) != len(want) {
		t.Fatalf("formIDs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("formIDs = %v, want %v", got, want)
		}
	}
}

func TestNewPageInfoAndLink(t *testing.T) {
	p := NewPageInfo(2, 20, 45, "/admin/users?status=active")
	if p.Pages != 3 || !p.HasPrev || !p.HasNext || p.Prev != 1 || p.Next != 3 {
		t.Fatalf("分页计算错误: %+v", p)
	}
	if got := p.Link(3); got != "/admin/users?status=active&page=3" {
		t.Fatalf("Link 应保留查询参数, got %s", got)
	}
	p2 := NewPageInfo(1, 20, 0, "/admin/cards")
	if p2.Pages != 1 || p2.HasPrev || p2.HasNext {
		t.Fatalf("空数据分页错误: %+v", p2)
	}
	if got := p2.Link(1); got != "/admin/cards?page=1" {
		t.Fatalf("无查询串时应用 ? 连接, got %s", got)
	}
	// 页码越界收敛
	p3 := NewPageInfo(99, 20, 45, "/x")
	if p3.Page != 3 {
		t.Fatalf("越界页码应收敛到末页, got %d", p3.Page)
	}
}

func TestBuildUserViewsQuota(t *testing.T) {
	custom := 5
	zero := 0
	users := []models.User{
		{ID: 1, MonthlyRequestQuota: nil, GiftBalance: 2, MonthlyRequestUsed: 1},
		{ID: 2, MonthlyRequestQuota: &custom},
		{ID: 3, MonthlyRequestQuota: &zero}, // 0 不生效，跟随全局
	}
	views := buildUserViews(users, 3)
	if views[0].EffectiveQuota != 3 {
		t.Fatalf("nil 额度应跟随全局: %d", views[0].EffectiveQuota)
	}
	if views[1].EffectiveQuota != 5 {
		t.Fatalf("自定义>0 应优先: %d", views[1].EffectiveQuota)
	}
	if views[2].EffectiveQuota != 3 {
		t.Fatalf("自定义=0 应跟随全局: %d", views[2].EffectiveQuota)
	}
	// 剩余 = 生效额度 + 赠送余额 - 已用
	if got := views[0].RemainingQuota(); got != 3+2-1 {
		t.Fatalf("RemainingQuota = %d, want 4", got)
	}
}

func TestIsBoolTextAndParseBoolText(t *testing.T) {
	for _, s := range []string{"true", "FALSE", "1", "0", "yes", "no"} {
		if !isBoolText(s) {
			t.Fatalf("%q 应为合法布尔文本", s)
		}
	}
	if isBoolText("maybe") {
		t.Fatal("maybe 不应合法")
	}
	if !parseBoolText("YES") || parseBoolText("no") || parseBoolText("0") {
		t.Fatal("parseBoolText 语义错误")
	}
}
