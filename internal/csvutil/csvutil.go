// Package csvutil CSV 导入导出工具：
//   - 导出统一 UTF-8 带 BOM（Excel 直接打开不乱码）；
//   - 导入自动剥离 BOM，支持系统配置的表头字段映射；
//   - 单元格做 CSV 公式注入防护（= + - @ 开头加前缀引号）。
package csvutil

import (
	"encoding/csv"
	"io"
	"strings"
)

// BOM UTF-8 字节顺序标记。
const BOM = "\xEF\xBB\xBF"

// NewWriter 创建带 BOM 的 CSV 写入器。
func NewWriter(w io.Writer) *csv.Writer {
	_, _ = io.WriteString(w, BOM)
	return csv.NewWriter(w)
}

// ReadAll 读取 CSV 全部记录（自动剥离首字段 BOM）。
func ReadAll(r io.Reader) ([][]string, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1 // 允许列数不齐，逐行校验阶段报错
	cr.LazyQuotes = true
	records, err := cr.ReadAll()
	if err != nil {
		return nil, err
	}
	if len(records) > 0 && len(records[0]) > 0 {
		records[0][0] = strings.TrimPrefix(records[0][0], BOM)
	}
	return records, nil
}

// HeaderIndex 依据表头建立 列名→下标 映射。
// fieldMap：规范字段名 → 用户自定义表头别名（系统配置 csv_field_map）。
// 匹配规则：先按别名精确匹配（忽略大小写/首尾空白），再按规范名匹配。
func HeaderIndex(header []string, fieldMap map[string]string) map[string]int {
	idx := map[string]int{}
	norm := make([]string, len(header))
	for i, h := range header {
		norm[i] = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(h, BOM)))
	}
	find := func(name string) int {
		name = strings.ToLower(strings.TrimSpace(name))
		for i, h := range norm {
			if h == name {
				return i
			}
		}
		return -1
	}
	// 规范字段全集（导入模板）
	canonical := []string{
		"emby_user_id", "username", "expire_at", "is_whitelist", "max_stream",
		"monthly_request_quota", "monthly_request_used", "note", "status",
		"local_password_hash", "plain_password",
	}
	for _, c := range canonical {
		if alias, ok := fieldMap[c]; ok && alias != "" {
			if i := find(alias); i >= 0 {
				idx[c] = i
				continue
			}
		}
		if i := find(c); i >= 0 {
			idx[c] = i
		}
	}
	return idx
}

// Cell 安全取单元格（越界返回空串）。
func Cell(row []string, idx map[string]int, field string) string {
	i, ok := idx[field]
	if !ok || i < 0 || i >= len(row) {
		return ""
	}
	return strings.TrimSpace(row[i])
}

// SafeCell 导出单元格防公式注入（M9）：
//   - 首字符为 = + - @ \t \r 时加单引号前缀（Tab/CR 同样可触发 Excel 公式解析）；
//   - 前导空白后隐藏公式触发字符（如 " =cmd"）同样加前缀。
func SafeCell(s string) string {
	if s == "" {
		return ""
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	if t := strings.TrimLeft(s, " \t\r\n"); t != "" {
		switch t[0] {
		case '=', '+', '-', '@':
			return "'" + s
		}
	}
	return s
}
