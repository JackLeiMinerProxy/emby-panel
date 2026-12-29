package server

import (
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/csvutil"
	"embypanel/internal/store"
)

// csvDownload 设置下载响应头（文件名带日期）。
func csvDownload(w http.ResponseWriter, base string) {
	name := fmt.Sprintf("%s_%s.csv", base, time.Now().Format("20060102"))
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
}

// handleExportUsers POST /admin/export/users 用户数据导出。
// 开关 1 export_hash：导出 local_password_hash（默认关，弹窗风险提示，记审计）。
// 开关 2 export_plain：解密导出明文（默认关，强制红色二次确认 confirm_text=确认解密导出；
// 校验主密钥可用；缺失/解密失败单元格填 [无法解密]；完整审计）。
func (a *App) handleExportUsers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	exportHash := formBool(r, "export_hash")
	exportPlain := formBool(r, "export_plain")
	if exportPlain {
		if formStr(r, "confirm_text", 32) != "确认解密导出" {
			a.fail(w, r, http.StatusBadRequest, "解密导出明文必须输入二次确认文本")
			return
		}
		if !a.Cipher.Available() {
			a.Store.Audit(ctx, auditEvent(r, "export_plain_denied", "export", "", "主密钥缺失，解密导出被拒绝"))
			a.fail(w, r, http.StatusServiceUnavailable, "主密钥缺失或不可用，明文导出已禁用")
			return
		}
	}
	users, err := a.Store.AllUsers(ctx)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取用户失败")
		return
	}
	bc, _ := a.Biz(ctx)

	// M10：高危操作审计必须先事务落库，写入失败立即中止导出（绝不输出无审计的敏感数据）。
	if exportHash || exportPlain {
		err := a.Store.InTx(ctx, func(tx pgx.Tx) error {
			if exportHash {
				if e := store.AuditTx(ctx, tx, auditEvent(r, "export_hash_enabled", "export", "",
					"开启导出本地 bcrypt 密码哈希")); e != nil {
					return e
				}
			}
			if exportPlain {
				if e := store.AuditTx(ctx, tx, auditEvent(r, "export_plain_decrypt", "export", "",
					fmt.Sprintf("解密导出留存明文密码，共 %d 个用户（红色二次确认通过）", len(users)))); e != nil {
					return e
				}
			}
			return nil
		})
		if err != nil {
			logErr("export.audit", err)
			a.fail(w, r, http.StatusInternalServerError, "审计写入失败，导出已中止")
			return
		}
	}

	csvDownload(w, "users")
	cw := csvutil.NewWriter(w)
	header := []string{
		"emby_user_id", "用户名", "到期时间", "是否白名单", "并发配额",
		"自定义月度求片额度", "当月已用求片数", "剩余可用求片数", "备注", "状态", "剩余天数",
	}
	if exportHash {
		header = append(header, "local_password_hash")
	}
	if exportPlain {
		header = append(header, "明文密码")
	}
	_ = cw.Write(header)
	for _, u := range users {
		eq := bc.MonthlyDefaultQuota
		if u.MonthlyRequestQuota != nil && *u.MonthlyRequestQuota > 0 {
			eq = *u.MonthlyRequestQuota
		}
		u.EffectiveQuota = eq
		remain := "永不过期"
		if !u.IsWhitelist {
			remain = fmt.Sprintf("%d", u.RemainingDays)
		}
		row := []string{
			csvutil.SafeCell(u.EmbyUserID), csvutil.SafeCell(u.Username), fmtTimePtr(u.ExpireAt),
			boolText(u.IsWhitelist), fmt.Sprintf("%d", u.MaxStream),
			quotaText(u.MonthlyRequestQuota), fmt.Sprintf("%d", u.MonthlyRequestUsed),
			fmt.Sprintf("%d", u.RemainingQuota()), csvutil.SafeCell(u.Note),
			u.Status, remain,
		}
		if exportHash {
			row = append(row, csvutil.SafeCell(u.LocalPasswordHash))
		}
		if exportPlain {
			plain := "[无法解密]"
			if u.EncryptedPassword != "" {
				if p, e := a.Cipher.Decrypt(u.EncryptedPassword); e == nil {
					plain = p
				}
			}
			row = append(row, csvutil.SafeCell(plain))
		}
		_ = cw.Write(row)
	}
	cw.Flush()
	a.Store.Audit(ctx, auditEvent(r, "export_users", "export", "",
		fmt.Sprintf("导出用户 CSV：%d 行 hash=%v plain=%v", len(users), exportHash, exportPlain)))
}

func fmtTimePtr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format("2006-01-02 15:04:05")
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// handleExportRenewals GET 续费/兑换记录导出。
func (a *App) handleExportRenewals(w http.ResponseWriter, r *http.Request) {
	rows, err := a.Store.AllRenewals(r.Context())
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取台账失败")
		return
	}
	csvDownload(w, "renewals")
	cw := csvutil.NewWriter(w)
	_ = cw.Write([]string{"id", "用户", "操作人", "类型", "套餐天数", "旧到期", "新到期", "卡密", "备注", "时间"})
	for _, x := range rows {
		_ = cw.Write([]string{
			fmt.Sprintf("%d", x.ID), csvutil.SafeCell(x.Username), csvutil.SafeCell(x.Operator),
			x.Kind, fmt.Sprintf("%d", x.PackageDays), fmtTimePtr(x.OldExpireAt), fmtTimePtr(x.NewExpireAt),
			csvutil.SafeCell(x.Code), csvutil.SafeCell(x.Note), x.CreatedAt.Format("2006-01-02 15:04:05"),
		})
	}
	cw.Flush()
	a.Store.Audit(r.Context(), auditEvent(r, "export_renewals", "export", "", fmt.Sprintf("导出台账 %d 行", len(rows))))
}

// handleExportRequests GET 求片记录导出。
func (a *App) handleExportRequests(w http.ResponseWriter, r *http.Request) {
	rows, err := a.Store.AllRequests(r.Context())
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取求片失败")
		return
	}
	csvDownload(w, "requests")
	cw := csvutil.NewWriter(w)
	_ = cw.Write([]string{"id", "提交用户", "TMDB标题", "tmdb_id", "类型", "年份", "状态", "管理员备注", "是否占用额度", "提交时间"})
	for _, x := range rows {
		_ = cw.Write([]string{
			fmt.Sprintf("%d", x.ID), csvutil.SafeCell(x.Username), csvutil.SafeCell(x.Title),
			fmt.Sprintf("%d", x.TmdbID), x.MediaType, fmt.Sprintf("%d", x.Year), x.Status,
			csvutil.SafeCell(x.AdminNote), boolText(x.ConsumesQuota), x.CreatedAt.Format("2006-01-02 15:04:05"),
		})
	}
	cw.Flush()
	a.Store.Audit(r.Context(), auditEvent(r, "export_requests", "export", "", fmt.Sprintf("导出求片 %d 行", len(rows))))
}

// handleExportCards GET 卡密导出。
func (a *App) handleExportCards(w http.ResponseWriter, r *http.Request) {
	rows, err := a.Store.AllCards(r.Context())
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取卡密失败")
		return
	}
	csvDownload(w, "cards")
	cw := csvutil.NewWriter(w)
	_ = cw.Write([]string{"code", "绑定天数", "状态", "创建人", "兑换用户", "兑换时间", "作废原因", "创建时间"})
	for _, x := range rows {
		_ = cw.Write([]string{
			csvutil.SafeCell(x.Code), fmt.Sprintf("%d", x.ValidDays), x.Status, csvutil.SafeCell(x.CreatedBy),
			csvutil.SafeCell(x.UsedByUsername), fmtTimePtr(x.UsedAt), csvutil.SafeCell(x.VoidReason),
			x.CreatedAt.Format("2006-01-02 15:04:05"),
		})
	}
	cw.Flush()
	a.Store.Audit(r.Context(), auditEvent(r, "export_cards", "export", "", fmt.Sprintf("导出卡密 %d 行", len(rows))))
}

// handleExportAudit GET 审计日志导出。
func (a *App) handleExportAudit(w http.ResponseWriter, r *http.Request) {
	rows, err := a.Store.AllAudit(r.Context())
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取审计失败")
		return
	}
	csvDownload(w, "audit")
	cw := csvutil.NewWriter(w)
	_ = cw.Write([]string{"id", "操作者类型", "操作者", "动作", "对象类型", "对象ID", "详情", "IP", "时间"})
	for _, x := range rows {
		_ = cw.Write([]string{
			fmt.Sprintf("%d", x.ID), x.ActorType, csvutil.SafeCell(x.ActorName), x.Action,
			x.TargetType, csvutil.SafeCell(x.TargetID), csvutil.SafeCell(x.Detail), x.IP,
			x.CreatedAt.Format("2006-01-02 15:04:05"),
		})
	}
	cw.Flush()
	a.Store.Audit(r.Context(), auditEvent(r, "export_audit", "export", "", fmt.Sprintf("导出审计 %d 行", len(rows))))
}
