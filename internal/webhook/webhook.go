// Package webhook 求片状态变更通知钩子（预留对接 MoviePilot 等下游）。
// 异步发送、失败仅记日志，不阻断主业务。
package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"time"
)

// webhookClient L6：独立客户端，超时 10 秒；重定向仅允许同主机且最多 5 次，
// 防止回调地址被重定向到内网其他主机。
var webhookClient = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return http.ErrUseLastResponse
		}
		if len(via) > 0 && req.URL.Host != via[0].URL.Host {
			return http.ErrUseLastResponse
		}
		return nil
	},
}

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
func NotifyRequestStatus(hookURL string, p RequestStatusPayload) {
	if hookURL == "" {
		return
	}
	// L6：仅允许 http/https，拒绝 file:// 等其他协议
	u, err := url.Parse(hookURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		log.Printf("[webhook] 回调地址非法（仅支持 http/https），已跳过")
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
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, hookURL, bytes.NewReader(body))
		if err != nil {
			log.Printf("[webhook] 构造请求失败: %v", err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := webhookClient.Do(req)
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
