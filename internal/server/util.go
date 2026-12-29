package server

import (
	"net/http"
	"strconv"
	"strings"
)

// formStr 读取并裁剪表单字符串，限制最大长度（防恶意超长输入）。
func formStr(r *http.Request, key string, maxLen int) string {
	v := strings.TrimSpace(r.FormValue(key))
	if len(v) > maxLen {
		v = v[:maxLen]
	}
	return v
}

// formInt 读取整数表单字段（非法回退默认值）。
func formInt(r *http.Request, key string, def int) int {
	v := strings.TrimSpace(r.FormValue(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

// formInt64 读取 int64 表单字段。
func formInt64(r *http.Request, key string, def int64) int64 {
	v := strings.TrimSpace(r.FormValue(key))
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return def
	}
	return n
}

// formBool 读取布尔表单字段（checkbox）。
func formBool(r *http.Request, key string) bool {
	v := strings.ToLower(strings.TrimSpace(r.FormValue(key)))
	return v == "1" || v == "true" || v == "on" || v == "yes"
}

// formIDs 解析批量操作的 ID 列表（逗号分隔或重复字段），上限 1000 防滥用。
func formIDs(r *http.Request, key string) []int64 {
	var out []int64
	_ = r.ParseForm()
	for _, raw := range r.Form[key] {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if n, err := strconv.ParseInt(part, 10, 64); err == nil && n > 0 {
				out = append(out, n)
				if len(out) >= 1000 {
					return out
				}
			}
		}
	}
	return out
}

// queryPage 从 URL 读取分页参数。
func queryPage(r *http.Request) (int, int) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	size, _ := strconv.Atoi(r.URL.Query().Get("size"))
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 100 {
		size = 20
	}
	return page, size
}

// PageInfo 分页信息（模板用）。
type PageInfo struct {
	Page    int
	Size    int
	Total   int
	Pages   int
	HasPrev bool
	HasNext bool
	Prev    int
	Next    int
	BaseURL string // 不含 page 参数的当前查询串
}

// NewPageInfo 构造分页信息。baseURL 形如 "/admin/users?status=active"。
func NewPageInfo(page, size, total int, baseURL string) PageInfo {
	pages := (total + size - 1) / size
	if pages < 1 {
		pages = 1
	}
	if page > pages {
		page = pages
	}
	return PageInfo{
		Page: page, Size: size, Total: total, Pages: pages,
		HasPrev: page > 1, HasNext: page < pages,
		Prev: page - 1, Next: page + 1, BaseURL: baseURL,
	}
}

// Link 生成第 n 页链接（保留原有查询参数）。
func (p PageInfo) Link(n int) string {
	sep := "?"
	if strings.Contains(p.BaseURL, "?") {
		sep = "&"
	}
	return p.BaseURL + sep + "page=" + strconv.Itoa(n)
}

// isHTMX 判断是否 htmx 局部请求。
func isHTMX(r *http.Request) bool { return r.Header.Get("HX-Request") == "true" }
