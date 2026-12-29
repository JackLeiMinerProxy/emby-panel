// Package webhook 求片状态变更通知钩子（预留对接 MoviePilot 等下游）。
// 异步发送、失败仅记日志，不阻断主业务。
package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"
)

// RequestStatusPayload 状态变更事件载荷。
// MoviePilot 侧可订阅本事件，按 tmdb_id/media_type 触发订阅下载。
type RequestStatusPayload struct {
	Event     string `json:"event"` // request_status_changed
	RequestID int64  `json:"request_id"`
	UserID    int64  `json:"user_id"`
	Username  string `json:"username"`
	TmdbID    int    `json:"tmdb_id"`
	Title     string `json:"title"`
	MediaType string `json:"media_type"` // movie / tv
	Year      int    `json:"year"`
	OldStatus string `json:"old_status"`
	NewStatus string `json:"new_status"`
	AdminNote string `json:"admin_note"`
	Timestamp string `json:"timestamp"` // RFC3339
}

// NotifyRequestStatus 异步推送状态变更。url 为空则静默跳过（未配置钩子）。
func NotifyRequestStatus(url string, p RequestStatusPayload) {
	if url == "" {
		return
	}
	p.Event = "request_status_changed"
	p.Timestamp = time.Now().Format(time.RFC3339)
	go func() {
		body, err := json.Marshal(p)
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			log.Printf("[webhook] 构造请求失败: %v", err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			log.Printf("[webhook] 推送失败: %v", err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			log.Printf("[webhook] 下游返回 %d", resp.StatusCode)
		}
	}()
}
