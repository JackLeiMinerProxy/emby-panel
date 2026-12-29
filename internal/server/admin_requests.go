package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/jackc/pgx/v5"

	"embypanel/internal/models"
	"embypanel/internal/store"
	"embypanel/internal/webhook"
)

// errBadTransition 非法求片状态流转（M3 状态机校验）。
var errBadTransition = errors.New("非法状态流转")

// validRequestTransition M3：已求片→下载中/已拒绝；下载中→已入库/已拒绝；
// 已入库/已拒绝为终态不可再变；old==new 允许（仅修改备注）。
func validRequestTransition(old, next string) bool {
	if old == next {
		return true
	}
	switch old {
	case models.ReqRequested:
		return next == models.ReqDownloading || next == models.ReqRejected
	case models.ReqDownloading:
		return next == models.ReqCompleted || next == models.ReqRejected
	default:
		return false
	}
}

// handleAdminRequests GET /admin/requests 求片管理列表。
func (a *App) handleAdminRequests(w http.ResponseWriter, r *http.Request) {
	page, size := queryPage(r)
	status := formStr(r, "status", 16)
	rows, total, err := a.Store.ListRequests(r.Context(), store.RequestFilter{
		Status: status, Page: page, PageSize: size,
	})
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "读取求片失败")
		return
	}
	a.renderPage(w, r, "admin_requests", map[string]any{
		"Requests": rows, "PageInfo": NewPageInfo(page, size, total, "/admin/requests?status="+url.QueryEscape(status)),
		"Status": status,
	})
}

// handleAdminRequestStatus POST /admin/requests/{id}/status
// 状态切换（已求片→下载中→已入库，另可已拒绝）+ 管理员备注 + Webhook 钩子。
func (a *App) handleAdminRequestStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := formInt64Str(r.PathValue("id"))
	status := formStr(r, "status", 16)
	note := formStr(r, "admin_note", 500)
	switch status {
	case models.ReqRequested, models.ReqDownloading, models.ReqCompleted, models.ReqRejected:
	default:
		a.fail(w, r, http.StatusBadRequest, "非法状态")
		return
	}
	var oldStatus string
	var req models.MediaRequest
	err := a.Store.InTx(ctx, func(tx pgx.Tx) error {
		rq, e := store.RequestByIDTx(ctx, tx, id)
		if e != nil {
			return e
		}
		req = *rq
		oldStatus = rq.Status
		if !validRequestTransition(rq.Status, status) {
			return errBadTransition
		}
		if e := store.SetRequestStatusTx(ctx, tx, id, status, note); e != nil {
			return e
		}
		return store.AuditTx(ctx, tx, auditEvent(r, "request_status_change", "request", fmt.Sprintf("%d", id),
			fmt.Sprintf("求片状态 %s → %s（%s）", oldStatus, status, rq.Title)))
	})
	if err != nil {
		if errors.Is(err, errBadTransition) {
			a.fail(w, r, http.StatusBadRequest,
				fmt.Sprintf("非法状态流转：%s → %s（已入库/已拒绝为终态）", oldStatus, status))
			return
		}
		a.fail(w, r, http.StatusNotFound, "求片不存在或更新失败")
		return
	}
	// 预留 Webhook 钩子（对接 MoviePilot 等）
	bc, _ := a.Biz(ctx)
	if bc != nil {
		webhook.NotifyRequestStatus(bc.WebhookURL, webhook.RequestStatusPayload{
			RequestID: id, UserID: req.UserID, Username: req.Username,
			TmdbID: req.TmdbID, Title: req.Title, MediaType: req.MediaType, Year: req.Year,
			OldStatus: oldStatus, NewStatus: status, AdminNote: note,
		})
	}
	w.Header().Set("HX-Refresh", "true")
	a.okFrag(w, "状态已更新")
}
