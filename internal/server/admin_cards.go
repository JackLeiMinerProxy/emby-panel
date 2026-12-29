package server

import (
	"crypto/rand"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/csvutil"
	"embypanel/internal/models"
	"embypanel/internal/store"
)

// cardAlphabet 卡密码字符集（去掉易混淆的 0/O/1/I/L）。
const cardAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

// genCardCode 生成 XXXX-XXXX-XXXX-XXXX 格式唯一卡密（加密安全随机）。
func genCardCode() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	var sb strings.Builder
	for i, b := range buf {
		if i > 0 && i%4 == 0 {
			sb.WriteByte('-')
		}
		sb.WriteByte(cardAlphabet[int(b)%len(cardAlphabet)])
	}
	return sb.String(), nil
}

// handleAdminCards GET /admin/cards 卡密管理页。
func (a *App) handleAdminCards(w http.ResponseWriter, r *http.Request) {
	page, size := queryPage(r)
	status := formStr(r, "status", 10)
	cards, total, err := a.Store.ListCards(r.Context(), status, page, size)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取卡密失败")
		return
	}
	a.renderPage(w, r, "admin_cards", map[string]any{
		"Cards": cards, "PageInfo": NewPageInfo(page, size, total, "/admin/cards?status="+url.QueryEscape(status)),
		"Status": status, "Presets": models.PresetPackages,
	})
}

// handleCardGenerate POST /admin/cards/generate 批量生成。
// 预设套餐（30/90/180/365）与自定义天数二选一；自定义必须为正整数。
func (a *App) handleCardGenerate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	days := 0
	if v := formStr(r, "preset_days", 10); v != "" {
		days = formInt(r, "preset_days", 0)
	} else {
		days = formInt(r, "custom_days", 0)
	}
	if days <= 0 {
		a.fail(w, r, http.StatusBadRequest, "天数必须为正整数（预设套餐或自定义天数）")
		return
	}
	if days > 36500 {
		a.fail(w, r, http.StatusBadRequest, "天数过大（上限 36500）")
		return
	}
	count := formInt(r, "count", 0)
	if count < 1 || count > 500 {
		a.fail(w, r, http.StatusBadRequest, "生成数量必须为 1~500")
		return
	}
	codes := make([]string, 0, count)
	for len(codes) < count {
		c, err := genCardCode()
		if err != nil {
			a.fail(w, r, http.StatusInternalServerError, "生成卡密失败")
			return
		}
		codes = append(codes, c)
	}
	// L1：生成与审计同事务提交，审计失败则卡密一并回滚
	err := a.Store.InTx(ctx, func(tx pgx.Tx) error {
		if e := store.CreateCardsTx(ctx, tx, codes, days, SessFrom(ctx).Username); e != nil {
			return e
		}
		return store.AuditTx(ctx, tx, auditEvent(r, "card_generate", "card", fmt.Sprintf("%d张", count),
			fmt.Sprintf("生成卡密 %d 张，绑定天数 %d（%s）", count, days, daySource(r))))
	})
	if err != nil {
		logErr("cards.generate", err)
		a.fail(w, r, http.StatusInternalServerError, "保存卡密失败（可能存在重复，请重试）")
		return
	}
	a.renderFrag(w, "cards_generated", map[string]any{"Codes": codes, "Days": days})
}

func daySource(r *http.Request) string {
	if formStr(r, "preset_days", 10) != "" {
		return "预设套餐"
	}
	return "自定义天数"
}

// handleCardVoid POST /admin/cards/void 单条/批量作废（仅未使用可作废）。
func (a *App) handleCardVoid(w http.ResponseWriter, r *http.Request) {
	ids := formIDs(r, "ids")
	reason := formStr(r, "reason", 200)
	if len(ids) == 0 {
		a.fail(w, r, http.StatusBadRequest, "请先选择卡密")
		return
	}
	ctx := r.Context()
	var n int
	// L1：作废与审计同事务提交，审计失败则作废一并回滚
	err := a.Store.InTx(ctx, func(tx pgx.Tx) error {
		var e error
		n, e = store.VoidCardsTx(ctx, tx, ids, reason)
		if e != nil {
			return e
		}
		return store.AuditTx(ctx, tx, auditEvent(r, "card_void", "card", fmt.Sprintf("%d张", n),
			fmt.Sprintf("作废卡密 %d 张（请求 %d），原因：%s", n, len(ids), reason)))
	})
	if err != nil {
		logErr("cards.void", err)
		a.fail(w, r, http.StatusInternalServerError, "作废失败")
		return
	}
	w.Header().Set("HX-Refresh", "true")
	a.okFrag(w, fmt.Sprintf("已作废 %d 张未使用卡密", n))
}

// handleExportCardsText 卡密纯文本导出（生成结果弹窗内直接下载）。
func (a *App) handleExportCardsText(w http.ResponseWriter, r *http.Request) {
	codes := strings.Split(formStr(r, "codes", 20000), ",")
	csvDownload(w, "cards_new")
	cw := csvutil.NewWriter(w)
	_ = cw.Write([]string{"code"})
	for _, c := range codes {
		c = strings.TrimSpace(c)
		if c != "" {
			_ = cw.Write([]string{c})
		}
	}
	cw.Flush()
}
