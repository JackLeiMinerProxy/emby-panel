package server

import (
	"io"
	"strings"
	"testing"
	"time"

	"embypanel/internal/config"
	"embypanel/internal/models"
	"embypanel/internal/session"
	"embypanel/internal/tmdb"
	"embypanel/web"
)

// 模板冒烟测试：go build 不检查模板内容，这里全量解析并逐页/逐片段执行，
// 捕获字段名拼写、函数缺失、类型不匹配等运行期才会暴露的错误。无需数据库。

func testApp(t *testing.T) *App {
	t.Helper()
	a := &App{Cfg: &config.Config{}}
	if err := a.LoadTemplates(web.FS); err != nil {
		t.Fatalf("模板解析失败: %v", err)
	}
	return a
}

func adminSess() *session.Session {
	return &session.Session{Token: "t", Role: models.RoleAdmin, ID: 1, Username: "admin", CSRF: "csrf-test", ExpiresAt: time.Now().Add(time.Hour)}
}

func userSess() *session.Session {
	return &session.Session{Token: "t", Role: models.RoleUser, ID: 2, Username: "tester", CSRF: "csrf-test", ExpiresAt: time.Now().Add(time.Hour)}
}

// pageData 模拟 baseData 注入的公共键。
func pageData(sess *session.Session, extra map[string]any) map[string]any {
	m := map[string]any{"Year": 2026, "Path": "/", "CSRF": "csrf-test", "Sess": sess}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func sampleUsers() []models.User {
	now := time.Now()
	exp := now.AddDate(0, 0, 3)
	far := now.AddDate(0, 0, 200)
	q := 5
	return []models.User{
		{ID: 1, EmbyUserID: "emby-1", Username: "临期用户", ExpireAt: &exp, MaxStream: 2,
			MonthlyRequestUsed: 1, GiftBalance: 2, RemainingDays: 3, EffectiveQuota: 3,
			Status: models.UserActive, CreatedAt: now, UpdatedAt: now},
		{ID: 2, EmbyUserID: "emby-2", Username: "白名单用户", IsWhitelist: true, MaxStream: 3,
			RemainingDays: -1, EffectiveQuota: 3, Status: models.UserActive, CreatedAt: now, UpdatedAt: now},
		{ID: 3, EmbyUserID: "emby-3", Username: "自定义额度", MonthlyRequestQuota: &q, ExpireAt: &far,
			RemainingDays: 200, EffectiveQuota: 5, Status: models.UserDisabled, BanNote: "测试封禁",
			LocalPasswordHash: "$2a$12$abcdefghijklmnopqrstuu", CreatedAt: now, UpdatedAt: now},
	}
}

func sampleRenewals() []models.Renewal {
	now := time.Now()
	old := now.AddDate(0, 0, -10)
	new := now.AddDate(0, 0, 20)
	return []models.Renewal{
		{ID: 1, UserID: 1, Username: "临期用户", Operator: "admin", Kind: "renew", PackageDays: 30,
			OldExpireAt: &old, NewExpireAt: &new, Note: "续费", CreatedAt: now},
		{ID: 2, UserID: 2, Username: "白名单用户", Operator: "tester", Kind: "whitelist_redeem",
			PackageDays: 90, Code: "ABCD-EFGH-JKMN-PQRS", CreatedAt: now},
	}
}

func sampleCards() []models.Card {
	now := time.Now()
	uid := int64(1)
	used := now.Add(-time.Hour)
	return []models.Card{
		{ID: 1, Code: "ABCD-EFGH-JKMN-PQRS", ValidDays: 30, Status: models.CardUnused, CreatedBy: "admin", CreatedAt: now},
		{ID: 2, Code: "WXYZ-2345-6789-ABCD", ValidDays: 365, Status: models.CardUsed, CreatedBy: "admin",
			UsedByUserID: &uid, UsedByUsername: "临期用户", UsedAt: &used, CreatedAt: now},
		{ID: 3, Code: "VOID-2345-6789-ABCD", ValidDays: 7, Status: models.CardVoid, CreatedBy: "admin",
			VoidedAt: &used, VoidReason: "活动结束", CreatedAt: now},
	}
}

func sampleRequests() []models.MediaRequest {
	now := time.Now()
	mk := func(id int64, status string) models.MediaRequest {
		return models.MediaRequest{ID: id, UserID: 1, Username: "临期用户", TmdbID: 603, Title: "黑客帝国",
			MediaType: models.MediaMovie, Year: 1999, PosterPath: "/p.jpg", Status: status,
			AdminNote: "已安排", ConsumesQuota: true, CreatedAt: now, UpdatedAt: now}
	}
	return []models.MediaRequest{
		mk(1, models.ReqRequested), mk(2, models.ReqDownloading),
		mk(3, models.ReqCompleted), mk(4, models.ReqRejected),
	}
}

func sampleDiffs() []models.SyncDiff {
	now := time.Now()
	lid := int64(1)
	return []models.SyncDiff{
		{ID: 1, RunAt: now, Kind: models.DiffAdded, EmbyUserID: "emby-new", EmbyName: "新用户"},
		{ID: 2, RunAt: now, Kind: models.DiffRemoved, EmbyUserID: "emby-1", LocalUserID: &lid, LocalName: "临期用户"},
		{ID: 3, RunAt: now, Kind: models.DiffChanged, EmbyUserID: "emby-2", EmbyName: "改名了",
			LocalUserID: &lid, LocalName: "白名单用户", Changes: "用户名: 白名单用户 → 改名了"},
	}
}

func sampleAnns() []models.Announcement {
	now := time.Now()
	return []models.Announcement{
		{ID: 1, Kind: models.AnnounceExternal, Content: "站外公告内容", Enabled: true, MustRead: true, Version: 2, UpdatedAt: now},
		{ID: 2, Kind: models.AnnounceInternal, Content: "站内公告内容", Enabled: false, MustRead: false, Version: 1, UpdatedAt: now},
	}
}

func TestAllPagesRender(t *testing.T) {
	a := testApp(t)
	users := sampleUsers()
	views := buildUserViews(users, 3)
	pi := NewPageInfo(2, 20, 45, "/admin/users?status=active")
	anns := sampleAnns()
	reqs := sampleRequests()
	renewals := sampleRenewals()
	meU := &users[0]

	cases := []struct {
		name string
		sess *session.Session
		data map[string]any
	}{
		{"login", nil, map[string]any{}},
		{"setup", nil, map[string]any{}},
		{"activate", nil, map[string]any{}},
		{"error", nil, map[string]any{"Msg": "出错了", "Code": 500}},
		{"admin_dashboard", adminSess(), map[string]any{
			"TotalUsers": 3, "Whitelist": 1, "Expiring": 1, "Disabled": 1,
			"ReqCounts":  map[string]int{"requested": 2, "downloading": 1, "completed": 3, "rejected": 1},
			"CardUnused": 5, "MonthlyQuota": 3, "FirstGift": 2, "Threshold": 7,
			"TemplateID": "tpl-1", "KeyStatus": "已初始化", "KeyGenerated": false,
			"EmbyConfigured": true, "TMDBConfigured": true, "LastSync": time.Time{},
		}},
		{"admin_users", adminSess(), map[string]any{
			"Users": views, "PageInfo": pi,
			"Filter":    struct{ Query, Status, Whitelist string }{"", "active", ""},
			"Threshold": 7, "DefaultQuota": 3,
			"CipherOK": true, "KeyFingerprint": "abcd1234",
		}},
		{"admin_user_detail", adminSess(), map[string]any{
			"U": views[0], "Renewals": renewals, "Threshold": 7, "Presets": models.PresetPackages,
			"CipherOK": true, "KeyFingerprint": "abcd1234",
		}},
		{"admin_sync", adminSess(), map[string]any{"Diffs": sampleDiffs(), "LastSync": time.Time{}, "Msg": ""}},
		{"admin_import", adminSess(), map[string]any{}},
		{"admin_cards", adminSess(), map[string]any{
			"Cards": sampleCards(), "PageInfo": pi, "Status": "", "Presets": models.PresetPackages,
		}},
		{"admin_requests", adminSess(), map[string]any{"Requests": reqs, "PageInfo": pi, "Status": ""}},
		{"admin_announcements", adminSess(), map[string]any{"External": anns[0], "Internal": anns[1]}},
		{"admin_settings", adminSess(), map[string]any{
			"EmbyURL": "http://127.0.0.1:8096", "EmbyKeySet": true, "TemplateID": "tpl-1",
			"TMDBKeySet": false, "WebhookURL": "", "MonthlyQuota": 3, "FirstGift": 2,
			"Threshold": 7, "Interval": 60, "RateLimit": 30, "SessionTTL": 168,
			"CSVMap": "", "EnvEmbyKey": true, "EnvTMDBKey": false,
			"KeyStatus": "已配置（不回显）", "KeyGenerated": false,
		}},
		{"admin_audit", adminSess(), map[string]any{
			"Logs": []models.AuditLog{
				{ID: 1, ActorType: "admin", ActorID: 1, ActorName: "admin", Action: "login",
					TargetType: "session", Detail: "登录成功", IP: "127.0.0.1", CreatedAt: time.Now()},
			},
			"PageInfo": pi, "Action": "", "ActorType": "",
		}},
		{"me", userSess(), map[string]any{
			"U": meU, "Renewals": renewals, "RecentRequests": reqs, "Threshold": 7,
			"Announcements": anns, "HasLocalPassword": true, "EmbyReady": true,
		}},
		{"my_requests", userSess(), map[string]any{"Requests": reqs, "PageInfo": pi, "U": &users[1]}},
		{"request_new", userSess(), map[string]any{"U": meU, "Threshold": 7}},
		{"my_announcements", userSess(), map[string]any{"Announcements": anns}},
	}

	tested := map[string]bool{}
	for _, c := range cases {
		tested[c.name] = true
		t.Run(c.name, func(t *testing.T) {
			tpl, ok := a.Templates[c.name]
			if !ok {
				t.Fatalf("页面模板未加载: %s", c.name)
			}
			if err := tpl.ExecuteTemplate(io.Discard, "layout", pageData(c.sess, c.data)); err != nil {
				t.Fatalf("页面渲染失败 %s: %v", c.name, err)
			}
		})
	}
	// 覆盖完整性：不允许存在未冒烟的页面
	for name := range a.Templates {
		if !tested[name] {
			t.Fatalf("页面 %s 缺少渲染冒烟用例", name)
		}
	}
}

func TestAllFragmentsRender(t *testing.T) {
	a := testApp(t)
	views := buildUserViews(sampleUsers(), 3)
	frags := map[string]any{
		"error_frag":      map[string]any{"Msg": "错误提示"},
		"ok_frag":         map[string]any{"Msg": "成功提示"},
		"activate_ok":     map[string]any{"Msg": "激活成功", "Username": "新用户"},
		"cards_generated": map[string]any{"Codes": []string{"ABCD-EFGH-JKMN-PQRS", "WXYZ-2345-6789-ABCD"}, "Days": 30},
		"tmdb_results": map[string]any{
			"Items": []tmdb.Item{
				{ID: 603, Title: "黑客帝国", Year: 1999, MediaType: models.MediaMovie, PosterPath: "/p.jpg", Overview: "简介"},
				{ID: 1399, Title: "权力的游戏", Year: 2011, MediaType: models.MediaTV, PosterPath: "", Overview: ""},
			},
			"CSRF": "csrf-test",
		},
		"announcement_queue": map[string]any{
			"Pending": []pendingAnnouncement{
				{Kind: models.AnnounceExternal, Title: "站外公告", Content: "必须读完的内容", MustRead: true, Version: 2},
				{Kind: models.AnnounceInternal, Title: "站内公告", Content: "可随时关闭", MustRead: false, Version: 1},
			},
			"CSRF": "csrf-test",
		},
		"sync_table": map[string]any{"Diffs": sampleDiffs(), "CSRF": "csrf-test", "Msg": ""},
		"import_preview": map[string]any{
			"Rows": []models.ImportRow{
				{Line: 2, EmbyUserID: "e1", Username: "合法行", Action: "new"},
				{Line: 3, EmbyUserID: "e2", Username: "失败行", Errors: []string{"到期时间格式非法"}, Action: "update"},
			},
			"Token": "tok", "SyncEmby": true, "Conflict": "skip", "FailMode": "skip",
			"Filename": "test.csv", "CSRF": "csrf-test", "ConflictWarning": "",
		},
		"import_report": map[string]any{
			"Results": []models.ImportResult{
				{Line: 2, EmbyUserID: "e1", Username: "合法行", Status: "success"},
				{Line: 3, EmbyUserID: "e2", Username: "失败行", Status: "failed", Reason: "日期非法"},
			},
			"BatchID": int64(7),
		},
		"user_detail_frag": map[string]any{
			"U": views[0], "Renewals": sampleRenewals(), "Threshold": 7,
			"Presets": models.PresetPackages, "CSRF": "csrf-test",
		},
	}
	for name, data := range frags {
		t.Run(name, func(t *testing.T) {
			if err := a.Base.ExecuteTemplate(io.Discard, name, data); err != nil {
				t.Fatalf("片段渲染失败 %s: %v", name, err)
			}
		})
	}
}

func TestPartialsRender(t *testing.T) {
	a := testApp(t)
	if err := a.Base.ExecuteTemplate(io.Discard, "nav_admin", pageData(adminSess(), nil)); err != nil {
		t.Fatalf("nav_admin 渲染失败: %v", err)
	}
	if err := a.Base.ExecuteTemplate(io.Discard, "nav_user", pageData(userSess(), nil)); err != nil {
		t.Fatalf("nav_user 渲染失败: %v", err)
	}
	pi := NewPageInfo(2, 20, 45, "/admin/users")
	if err := a.Base.ExecuteTemplate(io.Discard, "pagination", pi); err != nil {
		t.Fatalf("pagination 渲染失败: %v", err)
	}
	single := NewPageInfo(1, 20, 5, "/admin/cards")
	if err := a.Base.ExecuteTemplate(io.Discard, "pagination", single); err != nil {
		t.Fatalf("单页 pagination 渲染失败: %v", err)
	}
}

// TestXSSAutoEscape 验证 html/template 自动转义：恶意脚本必须原样转义输出。
func TestXSSAutoEscape(t *testing.T) {
	a := testApp(t)
	var buf strings.Builder
	payload := `<script>alert(1)</script>`
	if err := a.Base.ExecuteTemplate(&buf, "ok_frag", map[string]any{"Msg": payload}); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, "<script>alert(1)</script>") {
		t.Fatal("输出包含未转义脚本，存在 XSS 风险")
	}
	if !strings.Contains(out, "&lt;script&gt;") {
		t.Fatalf("脚本应被转义输出: %s", out)
	}
}
