package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/models"
	"embypanel/internal/store"
)

// handleAdminSyncPage GET /admin/sync 同步差异 & 迁移导入页。
func (a *App) handleAdminSyncPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	diffs, err := a.Store.ListDiffs(ctx, true)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取差异失败")
		return
	}
	lastSync, _ := a.Store.LastSyncRun(ctx)
	a.renderPage(w, r, "admin_sync", map[string]any{
		"Diffs": diffs, "LastSync": lastSync,
	})
}

// handleAdminSyncRun POST /admin/sync/run 手动刷新同步。
// 同步策略：只拉取 Emby 基础信息（ID/用户名/头像/管理员标记）。
// Emby API 不返回密码，同步绝不迁移密码；绝不覆盖本地到期时间、续费记录、
// 备注、白名单、并发配额、求片额度、已用计数、local_password_hash、encrypted_password。
// 差异（新增/已删除/不一致）写入 sync_diffs 供管理员逐条或批量处理。
func (a *App) handleAdminSyncRun(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cli, err := a.Emby(ctx)
	if err != nil || !cli.Configured() {
		a.fail(w, r, http.StatusServiceUnavailable, "Emby 未配置，无法同步")
		return
	}
	remote, err := cli.ListUsers(ctx)
	if err != nil {
		logErr("sync.list", err)
		a.fail(w, r, http.StatusBadGateway, "拉取 Emby 用户列表失败")
		return
	}
	local, err := a.Store.AllUsers(ctx)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取本地用户失败")
		return
	}
	localByEmby := map[string]models.User{}
	for _, u := range local {
		localByEmby[u.EmbyUserID] = u
	}
	remoteByID := map[string]bool{}
	runAt := time.Now()
	var diffs []models.SyncDiff
	for _, ru := range remote {
		remoteByID[ru.ID] = true
		avatar := ""
		if ru.PrimaryImageTag != "" {
			avatar = "/avatar/" + ru.ID
		}
		lu, ok := localByEmby[ru.ID]
		if !ok {
			diffs = append(diffs, models.SyncDiff{
				RunAt: runAt, Kind: models.DiffAdded, EmbyUserID: ru.ID,
				EmbyName: ru.Name, EmbyAvatar: avatar, IsAdminEmby: ru.IsAdmin(),
			})
			continue
		}
		var changes []string
		if lu.Username != ru.Name {
			changes = append(changes, fmt.Sprintf("用户名: %s → %s", lu.Username, ru.Name))
		}
		if lu.AvatarURL != avatar {
			changes = append(changes, "头像变化")
		}
		if lu.IsAdminEmby != ru.IsAdmin() {
			changes = append(changes, fmt.Sprintf("Emby管理员标记: %v → %v", lu.IsAdminEmby, ru.IsAdmin()))
		}
		if len(changes) > 0 {
			id := lu.ID
			diffs = append(diffs, models.SyncDiff{
				RunAt: runAt, Kind: models.DiffChanged, EmbyUserID: ru.ID,
				EmbyName: ru.Name, EmbyAvatar: avatar, IsAdminEmby: ru.IsAdmin(),
				LocalUserID: &id, LocalName: lu.Username, Changes: strings.Join(changes, "；"),
			})
		}
	}
	for _, lu := range local {
		if remoteByID[lu.EmbyUserID] || lu.Status == models.UserArchived {
			continue
		}
		if strings.HasPrefix(lu.EmbyUserID, "local-") {
			continue // 未配置 Emby 时的本地占位绑定，不算删除
		}
		id := lu.ID
		diffs = append(diffs, models.SyncDiff{
			RunAt: runAt, Kind: models.DiffRemoved, EmbyUserID: lu.EmbyUserID,
			LocalUserID: &id, LocalName: lu.Username, Changes: "Emby 侧已不存在该用户",
		})
	}
	if err := a.Store.ReplaceDiffs(ctx, diffs); err != nil {
		logErr("sync.replace", err)
		a.fail(w, r, http.StatusInternalServerError, "保存差异失败")
		return
	}
	a.Store.Audit(ctx, auditEvent(r, "sync_run", "sync", "",
		fmt.Sprintf("同步完成：Emby %d 人，差异 %d 条（新增/删除/不一致）", len(remote), len(diffs))))
	if isHTMX(r) {
		a.renderFrag(w, "sync_table", map[string]any{"Diffs": diffs, "CSRF": SessFrom(ctx).CSRF})
		return
	}
	http.Redirect(w, r, "/admin/sync", http.StatusSeeOther)
}

// handleAdminSyncHandle POST /admin/sync/handle 批量处理差异：merge/ignore/archive。
//   - merge：新增用户首次入库（发放一次性首次赠送，只发一次）；不一致条目仅更新基础信息；
//   - archive：本地用户归档（不再参与到期检测与统计）；
//   - ignore：仅标记已处理，不做任何变更。
func (a *App) handleAdminSyncHandle(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ids := formIDs(r, "ids")
	action := formStr(r, "action", 16)
	if len(ids) == 0 {
		a.fail(w, r, http.StatusBadRequest, "请先选择差异条目")
		return
	}
	if action != models.SyncMerge && action != models.SyncIgnore && action != models.SyncArchive {
		a.fail(w, r, http.StatusBadRequest, "未知操作")
		return
	}
	bc, err := a.Biz(ctx)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取配置失败")
		return
	}
	processed := 0
	usernameTaken := false
	for _, id := range ids {
		var archivedIDs []int64 // M12：归档成功后吊销该用户全部会话
		err := a.Store.InTx(ctx, func(tx pgx.Tx) error {
			d, e := store.DiffByIDTx(ctx, tx, id)
			if e != nil {
				return e
			}
			if d.Handled {
				return nil
			}
			// M4：各分支不再提前 return，统一落到 MarkDiffHandledTx + 通用审计，
			// 避免差异未标记已处理而反复出现。
			switch action {
			case models.SyncMerge:
				switch d.Kind {
				case models.DiffAdded:
					exist, e := store.UserByEmbyIDTx(ctx, tx, d.EmbyUserID)
					if e == nil {
						// 已入库（可能期间通过登录绑定）：只刷新基础信息
						if e := store.UpdateBasicInfoTx(ctx, tx, exist.ID, d.EmbyName, d.EmbyAvatar, d.IsAdminEmby); e != nil {
							return e
						}
					} else {
						nid, e := store.CreateUserTx(ctx, tx, &models.User{
							EmbyUserID: d.EmbyUserID, Username: d.EmbyName, AvatarURL: d.EmbyAvatar,
							IsAdminEmby: d.IsAdminEmby, Status: models.UserActive,
						})
						if e != nil {
							return e
						}
						// 首次入库一次性赠送（is_first_gifted 保证只发一次）
						if _, e := store.GrantFirstGiftTx(ctx, tx, nid, bc.FirstGiftQuota); e != nil {
							return e
						}
						if e := store.AuditTx(ctx, tx, auditEvent(r, "sync_merge_new", "user", fmt.Sprintf("%d", nid),
							"同步合并新用户入库: "+d.EmbyName)); e != nil {
							return e
						}
					}
				case models.DiffChanged:
					if d.LocalUserID != nil {
						if e := store.UpdateBasicInfoTx(ctx, tx, *d.LocalUserID, d.EmbyName, d.EmbyAvatar, d.IsAdminEmby); e != nil {
							return e
						}
					}
				case models.DiffRemoved:
					// removed 的 merge 按归档处理
					if d.LocalUserID != nil {
						u, e := store.UserByIDTx(ctx, tx, *d.LocalUserID)
						if e != nil {
							return e
						}
						u.Status = models.UserArchived
						if e := store.SaveUserTx(ctx, tx, u); e != nil {
							return e
						}
						archivedIDs = append(archivedIDs, u.ID)
					}
				}
			case models.SyncArchive:
				if d.LocalUserID != nil {
					u, e := store.UserByIDTx(ctx, tx, *d.LocalUserID)
					if e != nil {
						return e
					}
					u.Status = models.UserArchived
					if e := store.SaveUserTx(ctx, tx, u); e != nil {
						return e
					}
					archivedIDs = append(archivedIDs, u.ID)
				}
			case models.SyncIgnore:
				// 不做变更
			}
			if e := store.MarkDiffHandledTx(ctx, tx, id, action); e != nil {
				return e
			}
			return store.AuditTx(ctx, tx, auditEvent(r, "sync_diff_"+action, "sync_diff", fmt.Sprintf("%d", id),
				fmt.Sprintf("差异处理 %s: %s (%s)", action, d.EmbyName, d.EmbyUserID)))
		})
		if err != nil {
			logErr("sync.handle", err)
			if errors.Is(err, store.ErrUsernameTaken) {
				usernameTaken = true
			}
			continue
		}
		for _, uid := range archivedIDs {
			a.Sessions.DestroyByUser(models.RoleUser, uid, "")
		}
		processed++
	}
	msg := fmt.Sprintf("已处理 %d 条", processed)
	if usernameTaken {
		msg += "；部分条目用户名已被占用（不区分大小写），请先处理重名后重试"
	}
	diffs, _ := a.Store.ListDiffs(ctx, true)
	if isHTMX(r) {
		a.renderFrag(w, "sync_table", map[string]any{"Diffs": diffs, "CSRF": SessFrom(ctx).CSRF,
			"Msg": msg})
		return
	}
	http.Redirect(w, r, "/admin/sync", http.StatusSeeOther)
}
