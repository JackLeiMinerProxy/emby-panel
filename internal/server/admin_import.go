package server

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/crypto"
	"embypanel/internal/csvutil"
	"embypanel/internal/models"
	"embypanel/internal/session"
	"embypanel/internal/store"
)

const (
	maxImportBytes = 5 << 20 // CSV 上传上限 5MB
	maxImportRows  = 5000    // 单次导入行数上限
)

// importSession 预览暂存（内存，30 分钟过期；明文密码仅此刻驻留）。
type importSession struct {
	Rows      []models.ImportRow
	Filename  string
	SyncEmby  bool
	Conflict  string
	FailMode  string
	CreatedAt time.Time
}

var importSessions sync.Map // token → *importSession

// handleAdminImportPage GET /admin/import
func (a *App) handleAdminImportPage(w http.ResponseWriter, r *http.Request) {
	a.renderPage(w, r, "admin_import", map[string]any{})
}

// handleImportTemplate GET /admin/import/template 标准导入模板下载。
func (a *App) handleImportTemplate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="import_template.csv"`)
	cw := csvutil.NewWriter(w)
	_ = cw.Write([]string{
		"emby_user_id", "username", "expire_at", "is_whitelist", "max_stream",
		"monthly_request_quota", "monthly_request_used", "note", "status",
		"local_password_hash", "plain_password",
	})
	_ = cw.Write([]string{
		"替换为EmbyUserId", "示例用户", "2026-12-31", "false", "2",
		"", "0", "示例备注", "active", "", "",
	})
	cw.Flush()
}

// handleImportPreview POST /admin/import/preview 上传 → 逐行校验 → 预览。
func (a *App) handleImportPreview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	r.Body = http.MaxBytesReader(w, r.Body, maxImportBytes)
	if err := r.ParseMultipartForm(maxImportBytes); err != nil {
		a.fail(w, r, http.StatusBadRequest, "文件过大或格式错误（上限 5MB）")
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, "请选择 CSV 文件")
		return
	}
	defer file.Close()
	// L19：扩展名必须 .csv（大小写不敏感）；内容必须合法 UTF-8。
	// Content-Type 不强校验（浏览器差异大），以扩展名+内容编码为准。
	if strings.ToLower(filepath.Ext(hdr.Filename)) != ".csv" {
		a.fail(w, r, http.StatusBadRequest, "仅支持 .csv 文件")
		return
	}
	data, err := io.ReadAll(file) // MaxBytesReader 已限制 5MB
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, "文件过大或读取失败（上限 5MB）")
		return
	}
	if !utf8.Valid(data) {
		a.fail(w, r, http.StatusBadRequest, "文件编码必须是 UTF-8（Excel 请另存为 CSV UTF-8）")
		return
	}
	records, err := csvutil.ReadAll(bytes.NewReader(data))
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, "CSV 解析失败："+err.Error())
		return
	}
	if len(records) < 2 {
		a.fail(w, r, http.StatusBadRequest, "CSV 至少需要表头和一行数据")
		return
	}
	if len(records)-1 > maxImportRows {
		a.fail(w, r, http.StatusBadRequest, fmt.Sprintf("单次导入最多 %d 行", maxImportRows))
		return
	}
	bc, err := a.Biz(ctx)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取配置失败")
		return
	}
	idx := csvutil.HeaderIndex(records[0], bc.CSVFieldMap)
	if _, ok := idx["emby_user_id"]; !ok {
		a.fail(w, r, http.StatusBadRequest, "缺少必需列 emby_user_id（可在系统配置中设置字段映射）")
		return
	}
	syncEmby := formBool(r, "sync_emby")
	conflict := formStr(r, "conflict_policy", 20)
	if conflict != "skip" && conflict != "overwrite_policy" && conflict != "reset_password" {
		conflict = "skip"
	}
	failMode := formStr(r, "fail_mode", 10)
	if failMode != "rollback" {
		failMode = "skip"
	}

	rows := make([]models.ImportRow, 0, len(records)-1)
	for i, rec := range records[1:] {
		row := models.ImportRow{
			Line:          i + 2,
			EmbyUserID:    csvutil.Cell(rec, idx, "emby_user_id"),
			Username:      csvutil.Cell(rec, idx, "username"),
			ExpireAt:      csvutil.Cell(rec, idx, "expire_at"),
			IsWhitelist:   csvutil.Cell(rec, idx, "is_whitelist"),
			MaxStream:     csvutil.Cell(rec, idx, "max_stream"),
			Quota:         csvutil.Cell(rec, idx, "monthly_request_quota"),
			Used:          csvutil.Cell(rec, idx, "monthly_request_used"),
			Note:          csvutil.Cell(rec, idx, "note"),
			Status:        csvutil.Cell(rec, idx, "status"),
			BcryptHash:    csvutil.Cell(rec, idx, "local_password_hash"),
			PlainPassword: csvutil.Cell(rec, idx, "plain_password"),
		}
		validateImportRow(&row)
		if row.EmbyUserID != "" && len(row.Errors) == 0 {
			if _, e := a.Store.UserByEmbyID(ctx, row.EmbyUserID); e == nil {
				row.Action = "update"
			} else {
				row.Action = "new"
			}
		}
		rows = append(rows, row)
	}
	token := session.RandomToken()
	importSessions.Store(token, &importSession{
		Rows: rows, Filename: hdr.Filename, SyncEmby: syncEmby,
		Conflict: conflict, FailMode: failMode, CreatedAt: time.Now(),
	})
	cleanupImportSessions()
	a.Store.Audit(ctx, auditEvent(r, "import_preview", "import", token,
		fmt.Sprintf("导入预览 file=%s rows=%d sync_emby=%v", hdr.Filename, len(rows), syncEmby)))
	// M7：冲突策略对 Emby 的修改在入库前执行、不随导入回滚 → 明确警告
	conflictWarning := ""
	if syncEmby && conflict != "skip" {
		conflictWarning = "冲突策略对已存在 Emby 用户的密码/Policy 修改在入库前执行，不随导入回滚恢复。"
	}
	a.renderFrag(w, "import_preview", map[string]any{
		"Rows": rows, "Token": token, "SyncEmby": syncEmby, "Conflict": conflict,
		"FailMode": failMode, "Filename": hdr.Filename, "CSRF": SessFrom(ctx).CSRF,
		"ConflictWarning": conflictWarning,
	})
}

// validateImportRow 逐行校验：ID、日期、配额、bcrypt 格式、密码长度等。
func validateImportRow(row *models.ImportRow) {
	if row.EmbyUserID == "" {
		row.Errors = append(row.Errors, "emby_user_id 不能为空")
	} else if len(row.EmbyUserID) > 64 {
		row.Errors = append(row.Errors, "emby_user_id 过长")
	}
	if len([]rune(row.Username)) > 64 {
		row.Errors = append(row.Errors, "用户名过长")
	}
	if row.ExpireAt != "" {
		if _, err := parseDateFlexible(row.ExpireAt); err != nil {
			row.Errors = append(row.Errors, "到期时间格式非法")
		}
	}
	if row.IsWhitelist != "" && !isBoolText(row.IsWhitelist) {
		row.Errors = append(row.Errors, "is_whitelist 必须为 true/false/1/0")
	}
	if row.MaxStream != "" {
		if n, err := strconv.Atoi(row.MaxStream); err != nil || n < 0 || n > 100 {
			row.Errors = append(row.Errors, "max_stream 必须为 0~100 整数")
		}
	}
	if row.Quota != "" {
		if n, err := strconv.Atoi(row.Quota); err != nil || n < 0 {
			row.Errors = append(row.Errors, "monthly_request_quota 必须为非负整数")
		}
	}
	if row.Used != "" {
		if n, err := strconv.Atoi(row.Used); err != nil || n < 0 {
			row.Errors = append(row.Errors, "monthly_request_used 必须为非负整数")
		}
	}
	if row.Status != "" && row.Status != models.UserActive && row.Status != models.UserDisabled && row.Status != models.UserArchived {
		row.Errors = append(row.Errors, "status 必须为 active/disabled/archived")
	}
	if len([]rune(row.Note)) > 500 {
		row.Errors = append(row.Errors, "备注过长")
	}
	if row.BcryptHash != "" && !crypto.IsBcryptHash(row.BcryptHash) {
		row.Errors = append(row.Errors, "local_password_hash 不是合法 bcrypt 哈希")
	}
	if row.PlainPassword != "" {
		if err := crypto.ValidatePassword(row.PlainPassword); err != nil {
			row.Errors = append(row.Errors, "plain_password: "+err.Error())
		}
	}
	if row.BcryptHash != "" && row.PlainPassword != "" {
		row.Errors = append(row.Errors, "local_password_hash 与 plain_password 不能同时填写")
	}
}

func isBoolText(s string) bool {
	switch strings.ToLower(s) {
	case "true", "false", "1", "0", "yes", "no":
		return true
	}
	return false
}

func parseBoolText(s string) bool {
	switch strings.ToLower(s) {
	case "true", "1", "yes":
		return true
	}
	return false
}

func cleanupImportSessions() {
	cutoff := time.Now().Add(-30 * time.Minute)
	importSessions.Range(func(k, v any) bool {
		if v.(*importSession).CreatedAt.Before(cutoff) {
			importSessions.Delete(k)
		}
		return true
	})
}

// importPlan 单行入库计划（Emby 侧操作已在预览确认后执行）。
type importPlan struct {
	row         models.ImportRow
	existingID  int64 // 0=新增
	embyID      string
	embyCreated bool
	hash        string
	enc         string
	skipReason  string
}

// mergeImportedPassword 导入凭证合并（H2）：
// 纯哈希分支只写 local_password_hash，绝不用空串覆盖存量 encrypted_password；
// 明文分支 hash/enc 均非空，双存覆盖。
func mergeImportedPassword(u *models.User, hash, enc string) {
	if hash != "" {
		u.LocalPasswordHash = hash
	}
	if enc != "" {
		u.EncryptedPassword = enc
	}
}

// defaultImportUsername 缺省用户名（M5）：短 EmbyID 取实际长度，不越界。
func defaultImportUsername(embyID string) string {
	n := len(embyID)
	if n > 8 {
		n = 8
	}
	return "user-" + embyID[:n]
}

// handleImportCommit POST /admin/import/commit 确认入库。
// 事务策略：rollback=单事务全部行，任一失败整体回滚；skip=逐行事务，失败行记录跳过。
func (a *App) handleImportCommit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token := formStr(r, "token", 128)
	v, ok := importSessions.LoadAndDelete(token)
	if !ok {
		a.fail(w, r, http.StatusBadRequest, "预览已过期或已提交，请重新上传")
		return
	}
	is := v.(*importSession)
	if time.Since(is.CreatedAt) > 30*time.Minute {
		a.fail(w, r, http.StatusBadRequest, "预览已过期，请重新上传")
		return
	}
	bc, err := a.Biz(ctx)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取配置失败")
		return
	}
	cli, err := a.Emby(ctx)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取配置失败")
		return
	}
	if is.SyncEmby && !cli.Configured() {
		a.fail(w, r, http.StatusServiceUnavailable, "Emby 未配置，无法同步创建/更新用户")
		return
	}
	if is.SyncEmby && bc.EmbyTemplateUserID == "" {
		a.fail(w, r, http.StatusBadRequest, "已勾选同步 Emby，但未配置模板用户 ID")
		return
	}

	results := make([]models.ImportResult, 0, len(is.Rows))
	plans := make([]importPlan, 0, len(is.Rows))
	// L7：明文密码用完即清（defer 保证任何返回路径都执行，缩短内存驻留）
	defer func() {
		for i := range is.Rows {
			is.Rows[i].PlainPassword = ""
		}
		for i := range plans {
			plans[i].row.PlainPassword = ""
		}
	}()

	// M8：同步 Emby 时读取模板用户流限，作为新建用户并发配额缺省值
	tplStream := 0
	if is.SyncEmby && bc.EmbyTemplateUserID != "" {
		if tpl, e := cli.GetUser(ctx, bc.EmbyTemplateUserID); e == nil {
			tplStream = tpl.MaxStream()
		} else {
			logErr("import.template", e) // 读取失败按 0（不限）处理
		}
	}
	// M6：本次在 Emby 新建的用户 ID（回滚/失败时补偿删除，防孤儿账号）
	var createdEmby []string

	// 阶段一：校验失败行直接记录；有效行准备 Emby 侧操作与凭证
	for _, row := range is.Rows {
		res := models.ImportResult{Line: row.Line, EmbyUserID: row.EmbyUserID, Username: row.Username}
		if len(row.Errors) > 0 {
			res.Status, res.Reason = "failed", strings.Join(row.Errors, "；")
			results = append(results, res)
			continue
		}
		plan := importPlan{row: row, embyID: row.EmbyUserID}
		if u, e := a.Store.UserByEmbyID(ctx, row.EmbyUserID); e == nil {
			plan.existingID = u.ID
		}
		// 凭证：明文 → 双存；纯哈希 → 仅哈希（不操作 Emby，不填 encrypted_password）
		if row.PlainPassword != "" {
			if !a.Cipher.Available() {
				res.Status, res.Reason = "failed", "主密钥缺失，无法加密明文密码"
				results = append(results, res)
				continue
			}
			h, e := crypto.HashPassword(row.PlainPassword)
			if e != nil {
				res.Status, res.Reason = "failed", e.Error()
				results = append(results, res)
				continue
			}
			enc, e := a.Cipher.Encrypt(row.PlainPassword)
			if e != nil {
				res.Status, res.Reason = "failed", "加密失败"
				results = append(results, res)
				continue
			}
			plan.hash, plan.enc = h, enc
		} else if row.BcryptHash != "" {
			plan.hash = row.BcryptHash // 原样入库，用于同实例凭证迁移
		}

		if is.SyncEmby && row.PlainPassword != "" {
			name := row.Username
			if name == "" && plan.existingID > 0 {
				if u, e := a.Store.UserByID(ctx, plan.existingID); e == nil {
					name = u.Username
				}
			}
			if name == "" {
				res.Status, res.Reason = "failed", "同步 Emby 需要用户名"
				results = append(results, res)
				continue
			}
			exist, e := cli.FindUserByName(ctx, name)
			if e != nil {
				res.Status, res.Reason = "failed", "查询 Emby 失败"
				results = append(results, res)
				continue
			}
			stream := tplStream // M8：缺省继承模板流限，row 有值才覆盖
			if row.MaxStream != "" {
				stream, _ = strconv.Atoi(row.MaxStream)
			}
			if exist != nil {
				switch is.Conflict {
				case "skip":
					res.Status, res.Reason = "skipped", "Emby 用户名已存在（冲突策略：跳过）"
					results = append(results, res)
					continue
				case "overwrite_policy":
					if e := cli.ApplyTemplatePolicy(ctx, bc.EmbyTemplateUserID, exist.ID, stream); e != nil {
						res.Status, res.Reason = "failed", "覆盖 Emby Policy 失败"
						results = append(results, res)
						continue
					}
					// M7：冲突修改已执行且不随回滚恢复 → 审计
					a.Store.Audit(ctx, auditEvent(r, "import_emby_conflict", "user", exist.ID,
						fmt.Sprintf("导入冲突策略 overwrite_policy 已修改 Emby 用户 Policy（不随导入回滚）line=%d", row.Line)))
				case "reset_password":
					if e := cli.SetPassword(ctx, exist.ID, row.PlainPassword); e != nil {
						res.Status, res.Reason = "failed", "重置 Emby 密码失败"
						results = append(results, res)
						continue
					}
					a.Store.Audit(ctx, auditEvent(r, "import_emby_conflict", "user", exist.ID,
						fmt.Sprintf("导入冲突策略 reset_password 已重置 Emby 用户密码（不随导入回滚）line=%d", row.Line)))
				}
				plan.embyID = exist.ID
			} else {
				id, e := cli.CreateUser(ctx, name)
				if e != nil {
					res.Status, res.Reason = "failed", "Emby 创建用户失败"
					results = append(results, res)
					continue
				}
				plan.embyID, plan.embyCreated = id, true
				createdEmby = append(createdEmby, id)
				// M6：设密/复制策略失败 → 就地删除刚建用户，防孤儿账号。
				// 已补偿的 ID 仍留在 createdEmby：整体回滚时重复删除幂等（404 仅记日志）。
				if e := cli.SetPassword(ctx, id, row.PlainPassword); e != nil {
					if de := cli.DeleteUser(ctx, id); de != nil {
						logErr("import.cleanup", de)
					}
					res.Status, res.Reason = "failed", "Emby 设置密码失败"
					results = append(results, res)
					continue
				}
				if e := cli.ApplyTemplatePolicy(ctx, bc.EmbyTemplateUserID, id, stream); e != nil {
					if de := cli.DeleteUser(ctx, id); de != nil {
						logErr("import.cleanup", de)
					}
					res.Status, res.Reason = "failed", "复制模板权限失败"
					results = append(results, res)
					continue
				}
			}
		} else if is.SyncEmby && row.BcryptHash != "" {
			// 纯哈希分支不操作 Emby（无法从哈希还原明文）
			plan.skipReason = "纯哈希导入，不操作 Emby"
		}
		plans = append(plans, plan)
	}

	// 阶段二：入库
	applyPlan := func(tx pgx.Tx, p importPlan) error {
		row := p.row
		if p.existingID > 0 {
			u, e := store.UserByIDTx(ctx, tx, p.existingID)
			if e != nil {
				return e
			}
			if row.Username != "" {
				u.Username = row.Username
			}
			if row.ExpireAt != "" {
				t, _ := parseDateFlexible(row.ExpireAt)
				u.ExpireAt = &t
			}
			if row.IsWhitelist != "" {
				u.IsWhitelist = parseBoolText(row.IsWhitelist)
			}
			if row.MaxStream != "" {
				u.MaxStream, _ = strconv.Atoi(row.MaxStream)
			}
			if row.Quota != "" {
				q, _ := strconv.Atoi(row.Quota)
				u.MonthlyRequestQuota = &q
			}
			if row.Used != "" {
				u.MonthlyRequestUsed, _ = strconv.Atoi(row.Used)
			}
			if row.Note != "" {
				u.Note = row.Note
			}
			if row.Status != "" {
				u.Status = row.Status
				if row.Status == models.UserDisabled {
					u.DisabledReason = "manual"
				} else if row.Status == models.UserActive {
					u.DisabledReason = ""
				}
			}
			mergeImportedPassword(u, p.hash, p.enc) // H2：纯哈希保留存量密文
			if p.embyID != "" {
				u.EmbyUserID = p.embyID
			}
			if e := store.SaveUserTx(ctx, tx, u); e != nil {
				return e
			}
			return store.AddRenewalTx(ctx, tx, models.Renewal{
				UserID: u.ID, Operator: SessFrom(ctx).Username, Kind: "import", Note: "CSV 导入更新",
			})
		}
		u := &models.User{
			EmbyUserID: p.embyID, Username: row.Username, Status: models.UserActive,
			LocalPasswordHash: p.hash, EncryptedPassword: p.enc, Note: row.Note,
		}
		if u.Username == "" {
			u.Username = defaultImportUsername(p.embyID) // M5：短 ID 安全截取
		}
		if row.ExpireAt != "" {
			t, _ := parseDateFlexible(row.ExpireAt)
			u.ExpireAt = &t
		}
		if row.IsWhitelist != "" {
			u.IsWhitelist = parseBoolText(row.IsWhitelist)
		}
		// M8：row 有值用 row；否则同步 Emby 时继承模板流限；否则 0（不限）
		if row.MaxStream != "" {
			u.MaxStream, _ = strconv.Atoi(row.MaxStream)
		} else if is.SyncEmby {
			u.MaxStream = tplStream
		}
		if row.Quota != "" {
			q, _ := strconv.Atoi(row.Quota)
			u.MonthlyRequestQuota = &q
		}
		if row.Used != "" {
			u.MonthlyRequestUsed, _ = strconv.Atoi(row.Used)
		}
		if row.Status != "" {
			u.Status = row.Status
			if row.Status == models.UserDisabled {
				u.DisabledReason = "manual"
			}
		}
		nid, e := store.CreateUserTx(ctx, tx, u)
		if e != nil {
			return e
		}
		// 首次进面板才发放一次性赠送；已存在用户不会走到这里
		if _, e := store.GrantFirstGiftTx(ctx, tx, nid, bc.FirstGiftQuota); e != nil {
			return e
		}
		return store.AddRenewalTx(ctx, tx, models.Renewal{
			UserID: nid, Operator: SessFrom(ctx).Username, Kind: "import", Note: "CSV 导入新增",
		})
	}

	rollbackAll := false
	if is.FailMode == "rollback" {
		err := a.Store.InTx(ctx, func(tx pgx.Tx) error {
			for _, p := range plans {
				if e := applyPlan(tx, p); e != nil {
					return fmt.Errorf("第 %d 行: %w", p.row.Line, e)
				}
			}
			return nil
		})
		if err != nil {
			rollbackAll = true
			for _, p := range plans {
				results = append(results, models.ImportResult{
					Line: p.row.Line, EmbyUserID: p.row.EmbyUserID, Username: p.row.Username,
					Status: "failed", Reason: "整体回滚：" + err.Error(),
				})
			}
		} else {
			for _, p := range plans {
				results = append(results, models.ImportResult{
					Line: p.row.Line, EmbyUserID: p.row.EmbyUserID, Username: p.row.Username,
					Status: "success", Reason: p.skipReason,
				})
			}
		}
	} else {
		for _, p := range plans {
			err := a.Store.InTx(ctx, func(tx pgx.Tx) error { return applyPlan(tx, p) })
			res := models.ImportResult{Line: p.row.Line, EmbyUserID: p.row.EmbyUserID, Username: p.row.Username}
			if err != nil {
				res.Status, res.Reason = "failed", err.Error()
				// M6：单行入库失败 → 补偿删除本次为该行新建的 Emby 用户
				if p.embyCreated && cli.Configured() {
					if de := cli.DeleteUser(ctx, p.embyID); de != nil {
						logErr("import.cleanup", de)
					}
				}
			} else {
				res.Status, res.Reason = "success", p.skipReason
			}
			results = append(results, res)
		}
	}

	// 回滚时清理本次在 Emby 新建的全部用户（含设密失败已就地补偿者，删除失败仅记日志）
	if rollbackAll && cli.Configured() {
		for _, id := range createdEmby {
			if e := cli.DeleteUser(ctx, id); e != nil {
				logErr("import.cleanup", e)
			}
		}
	}

	batchID, err := a.Store.CreateImportBatch(ctx, store.ImportBatchMeta{
		Filename: is.Filename, Operator: SessFrom(ctx).Username,
		FailMode: is.FailMode, SyncEmby: is.SyncEmby, ConflictPolicy: is.Conflict,
	}, results)
	if err != nil {
		logErr("import.batch", err)
	}
	a.Store.Audit(ctx, auditEvent(r, "import_commit", "import", fmt.Sprintf("%d", batchID),
		fmt.Sprintf("导入入库 file=%s rows=%d fail_mode=%s sync_emby=%v rollback=%v",
			is.Filename, len(is.Rows), is.FailMode, is.SyncEmby, rollbackAll)))
	a.renderFrag(w, "import_report", map[string]any{"Results": results, "BatchID": batchID})
}
