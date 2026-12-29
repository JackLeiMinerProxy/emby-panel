package csvutil

import (
	"bytes"
	"strings"
	"testing"
)

func TestNewWriterBOM(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	if err := w.Write([]string{"emby_user_id", "用户名"}); err != nil {
		t.Fatal(err)
	}
	if err := w.Write([]string{"abc", "张三"}); err != nil {
		t.Fatal(err)
	}
	w.Flush()
	if err := w.Error(); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(buf.Bytes(), []byte(BOM)) {
		t.Fatal("导出必须带 UTF-8 BOM（Excel 直接打开不乱码）")
	}
}

func TestReadAllStripsBOM(t *testing.T) {
	in := BOM + "emby_user_id,username\nabc,张三\n"
	recs, err := ReadAll(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("应读到 2 行, got %d", len(recs))
	}
	if recs[0][0] != "emby_user_id" {
		t.Fatalf("首字段 BOM 应被剥离, got %q", recs[0][0])
	}
}

func TestReadAllUnevenRows(t *testing.T) {
	// 列数不齐不应在解析阶段报错（逐行校验阶段处理）
	recs, err := ReadAll(strings.NewReader("a,b,c\n1,2\n"))
	if err != nil {
		t.Fatalf("列数不齐应容忍: %v", err)
	}
	if len(recs) != 2 || len(recs[1]) != 2 {
		t.Fatalf("解析结果异常: %v", recs)
	}
}

func TestSafeCell(t *testing.T) {
	cases := map[string]string{
		"":                   "",
		"正常备注":               "正常备注",
		"=cmd|' /C calc'!A0": "'=cmd|' /C calc'!A0",
		"+1+1":               "'+1+1",
		"-2+3":               "'-2+3",
		"@SUM(A1)":           "'@SUM(A1)",
		"a=b":                "a=b", // 非开头不处理
		"\t=cmd":             "'\t=cmd",
		"\r+1":               "'\r+1",
		" =cmd":              "' =cmd",
		"  -2":               "'  -2",
		" \n@SUM(A1)":        "' \n@SUM(A1)",
		"正常 内容":              "正常 内容",
	}
	for in, want := range cases {
		if got := SafeCell(in); got != want {
			t.Fatalf("SafeCell(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHeaderIndexAliasAndFallback(t *testing.T) {
	header := []string{"用户ID", " Username ", "到期"}
	fieldMap := map[string]string{
		"emby_user_id": "用户ID",
		"expire_at":    "到期",
	}
	idx := HeaderIndex(header, fieldMap)
	if idx["emby_user_id"] != 0 {
		t.Fatalf("别名映射失败: %v", idx)
	}
	if idx["username"] != 1 {
		t.Fatalf("规范名应忽略大小写/空白匹配: %v", idx)
	}
	if idx["expire_at"] != 2 {
		t.Fatalf("别名映射失败: %v", idx)
	}
	// 别名未命中 → 回退规范名
	idx2 := HeaderIndex([]string{"emby_user_id"}, map[string]string{"emby_user_id": "不存在的列"})
	if idx2["emby_user_id"] != 0 {
		t.Fatalf("别名未命中应回退规范列名: %v", idx2)
	}
	// BOM 前缀表头
	idx3 := HeaderIndex([]string{BOM + "emby_user_id"}, nil)
	if idx3["emby_user_id"] != 0 {
		t.Fatalf("表头 BOM 应被剥离: %v", idx3)
	}
}

func TestCell(t *testing.T) {
	idx := HeaderIndex([]string{"emby_user_id", "username"}, nil)
	row := []string{" abc "}
	if got := Cell(row, idx, "emby_user_id"); got != "abc" {
		t.Fatalf("应取值并去空白, got %q", got)
	}
	if got := Cell(row, idx, "username"); got != "" {
		t.Fatalf("越界应返回空串, got %q", got)
	}
	if got := Cell(row, idx, "note"); got != "" {
		t.Fatalf("缺失字段应返回空串, got %q", got)
	}
}
