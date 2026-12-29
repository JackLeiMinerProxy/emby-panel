// Package emby 对接 Emby Server 4.9.x REST API。
// 鉴权：管理操作使用 API Key（X-Emby-Token 头）；用户登录校验使用
// AuthenticateByName（需要 X-Emby-Authorization 客户端标识头）。
// 安全：API Key 只从环境变量/系统配置读取，绝不写入日志或返回前端。
package emby

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client Emby API 客户端。
type Client struct {
	baseURL string
	apiKey  string
	hc      *http.Client
}

// New 创建客户端。baseURL/apiKey 任一为空表示未配置（Configured()==false）。
func New(baseURL, apiKey string) *Client {
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiKey:  strings.TrimSpace(apiKey),
		hc: &http.Client{
			Timeout:       20 * time.Second,
			CheckRedirect: sameHostRedirect, // L5：拒绝跨主机重定向，防 X-Emby-Token 外泄
		},
	}
}

// sameHostRedirect 仅允许同主机重定向且最多 5 次（L5）。
func sameHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("重定向次数过多")
	}
	if len(via) > 0 && req.URL.Host != via[0].URL.Host {
		return errors.New("拒绝跨主机重定向")
	}
	return nil
}

// sanitizeTransportErr 剥离 *url.Error 中的完整 URL，只保留操作类型与底层原因，
// 避免地址/查询参数进入日志与前端（与 tmdb 包同款防护）。
func sanitizeTransportErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s: %v", ue.Op, ue.Err)
	}
	return err
}

// Configured 是否已配置地址与 API Key。
func (c *Client) Configured() bool { return c != nil && c.baseURL != "" && c.apiKey != "" }

// RemoteUser Emby 侧用户基础信息 + 完整 Policy（map 保留全部字段，
// 复制模板用户权限时原样透传，避免遗漏转码/字幕等策略字段）。
type RemoteUser struct {
	ID              string         `json:"Id"`
	Name            string         `json:"Name"`
	PrimaryImageTag string         `json:"PrimaryImageTag"`
	Policy          map[string]any `json:"Policy"`
}

// IsAdmin Emby 侧是否管理员。
func (u *RemoteUser) IsAdmin() bool {
	v, _ := u.Policy["IsAdministrator"].(bool)
	return v
}

// IsDisabled Emby 侧是否禁用。
func (u *RemoteUser) IsDisabled() bool {
	v, _ := u.Policy["IsDisabled"].(bool)
	return v
}

// MaxStream Emby 侧最大同时播放流（0=不限）。
func (u *RemoteUser) MaxStream() int {
	if v, ok := u.Policy["SimultaneousStreamLimit"].(float64); ok {
		return int(v)
	}
	return 0
}

// do 发送请求并解析 JSON。out 可为 nil。
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	if !c.Configured() {
		return fmt.Errorf("Emby 未配置（地址或 API Key 缺失）")
	}
	u := c.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("请求 Emby 失败: %v", sanitizeTransportErr(err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 错误信息截断，避免把敏感响应整体带入日志
		snippet := string(data)
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return fmt.Errorf("Emby 返回 %d: %s", resp.StatusCode, snippet)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("解析 Emby 响应失败: %w", err)
		}
	}
	return nil
}

// ListUsers 拉取 Emby 全部用户（仅基础信息 + Policy，Emby 不返回密码）。
func (c *Client) ListUsers(ctx context.Context) ([]RemoteUser, error) {
	var users []RemoteUser
	if err := c.do(ctx, http.MethodGet, "/Users", nil, nil, &users); err != nil {
		return nil, err
	}
	return users, nil
}

// GetUser 读取单个 Emby 用户。
func (c *Client) GetUser(ctx context.Context, id string) (*RemoteUser, error) {
	var u RemoteUser
	if err := c.do(ctx, http.MethodGet, "/Users/"+url.PathEscape(id), nil, nil, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

// FindUserByName 按用户名查找 Emby 用户（大小写不敏感）。未找到返回 nil,nil。
func (c *Client) FindUserByName(ctx context.Context, name string) (*RemoteUser, error) {
	users, err := c.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	for i := range users {
		if strings.EqualFold(users[i].Name, name) {
			return &users[i], nil
		}
	}
	return nil, nil
}

// CreateUser 在 Emby 创建用户，返回新用户 ID。
func (c *Client) CreateUser(ctx context.Context, name string) (string, error) {
	var u RemoteUser
	if err := c.do(ctx, http.MethodPost, "/Users/New", nil, map[string]any{"Name": name}, &u); err != nil {
		return "", err
	}
	if u.ID == "" {
		return "", fmt.Errorf("Emby 创建用户未返回 ID")
	}
	return u.ID, nil
}

// UpdatePolicy 覆盖写入用户 Policy（整对象提交）。
func (c *Client) UpdatePolicy(ctx context.Context, userID string, policy map[string]any) error {
	return c.do(ctx, http.MethodPost, "/Users/"+url.PathEscape(userID)+"/Policy", nil, policy, nil)
}

// SetPassword 管理员通过 API Key 重置用户 Emby 密码（ResetPassword 跳过原密码）。
func (c *Client) SetPassword(ctx context.Context, userID, newPassword string) error {
	body := map[string]any{
		"Id":            userID,
		"NewPassword":   newPassword,
		"ResetPassword": true,
	}
	return c.do(ctx, http.MethodPost, "/Users/"+url.PathEscape(userID)+"/Password", nil, body, nil)
}

// AuthenticateByName Emby 官方账号密码校验（面板本地无密码时的兜底登录）。
// 需要 X-Emby-Authorization 客户端标识头；密码放在 Pw 字段。
func (c *Client) AuthenticateByName(ctx context.Context, username, password string) (*RemoteUser, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("Emby 未配置")
	}
	body, _ := json.Marshal(map[string]any{"Username": username, "Pw": password})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/Users/AuthenticateByName", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Authorization",
		`MediaBrowser Client="EmbyPanel", Device="Web", DeviceId="emby-self-panel", Version="1.0.0"`)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 Emby 认证失败: %v", sanitizeTransportErr(err))
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("用户名或密码错误")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby 认证返回 %d", resp.StatusCode)
	}
	var out struct {
		User RemoteUser `json:"User"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if out.User.ID == "" {
		return nil, fmt.Errorf("Emby 认证未返回用户信息")
	}
	return &out.User, nil
}

// SetDisabled 更新 Emby 用户启用/禁用状态（保留其余 Policy 字段）。
func (c *Client) SetDisabled(ctx context.Context, userID string, disabled bool) error {
	u, err := c.GetUser(ctx, userID)
	if err != nil {
		return err
	}
	if u.Policy == nil {
		u.Policy = map[string]any{}
	}
	u.Policy["IsDisabled"] = disabled
	return c.UpdatePolicy(ctx, userID, u.Policy)
}

// SetMaxStream 同步并发配额到 Emby Policy（SimultaneousStreamLimit，0=不限）。
func (c *Client) SetMaxStream(ctx context.Context, userID string, maxStream int) error {
	u, err := c.GetUser(ctx, userID)
	if err != nil {
		return err
	}
	if u.Policy == nil {
		u.Policy = map[string]any{}
	}
	u.Policy["SimultaneousStreamLimit"] = maxStream
	return c.UpdatePolicy(ctx, userID, u.Policy)
}

// ApplyTemplatePolicy 复制模板用户的全部权限策略到目标用户：
// 原样透传模板 Policy（最大播放流、转码、字幕下载等全部字段），
// 仅覆盖：IsAdministrator=false（面板创建的一律普通用户）、
// IsDisabled=false（新建即启用）、SimultaneousStreamLimit=面板并发配额。
func (c *Client) ApplyTemplatePolicy(ctx context.Context, templateID, targetID string, maxStream int) error {
	tpl, err := c.GetUser(ctx, templateID)
	if err != nil {
		return fmt.Errorf("读取模板用户失败: %w", err)
	}
	policy := map[string]any{}
	for k, v := range tpl.Policy {
		policy[k] = v
	}
	policy["IsAdministrator"] = false
	policy["IsDisabled"] = false
	policy["SimultaneousStreamLimit"] = maxStream
	return c.UpdatePolicy(ctx, targetID, policy)
}

// DeleteUser 删除 Emby 用户（仅用于激活事务失败后的残留清理）。
func (c *Client) DeleteUser(ctx context.Context, userID string) error {
	return c.do(ctx, http.MethodDelete, "/Users/"+url.PathEscape(userID), nil, nil, nil)
}

// FetchAvatar 拉取用户头像（面板代理输出，避免向前端暴露 Emby 地址与 API Key）。
func (c *Client) FetchAvatar(ctx context.Context, userID string) ([]byte, string, error) {
	if !c.Configured() {
		return nil, "", fmt.Errorf("Emby 未配置")
	}
	q := url.Values{}
	q.Set("maxHeight", "96")
	q.Set("maxWidth", "96")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.baseURL+"/Users/"+url.PathEscape(userID)+"/Images/Primary?"+q.Encode(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("头像返回 %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, "", err
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "image/jpeg"
	}
	return data, ct, nil
}
