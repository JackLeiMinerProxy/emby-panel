// Package tmdb 调用 TMDB v3 接口搜索影片（电影/剧集）。
// API Key 从环境变量/系统配置读取；搜索结果不含分辨率字段——
// 用户只选择影片条目，不提供分辨率选项。
package tmdb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// APIBase TMDB v3 接口地址（固定官方端点）。
const APIBase = "https://api.themoviedb.org/3"

// ImageBase TMDB 官方图片 CDN（无需 API Key，可直接在前端引用）。
const ImageBase = "https://image.tmdb.org/t/p/"

// Client TMDB 客户端。
type Client struct {
	apiKey string
	hc     *http.Client
}

// New 创建客户端。
func New(apiKey string) *Client {
	return &Client{apiKey: strings.TrimSpace(apiKey), hc: &http.Client{Timeout: 15 * time.Second}}
}

// Configured 是否已配置 API Key。
func (c *Client) Configured() bool { return c != nil && c.apiKey != "" }

// Item 搜索结果条目（电影/剧集）。
type Item struct {
	ID         int    `json:"id"`
	Title      string `json:"title"`
	Year       int    `json:"year"`
	MediaType  string `json:"media_type"` // movie / tv
	PosterPath string `json:"poster_path"`
	Overview   string `json:"overview"`
}

// PosterURL 小尺寸海报地址（w92 缩略图）。
func (i Item) PosterURL() string {
	if i.PosterPath == "" {
		return ""
	}
	return ImageBase + "w92" + i.PosterPath
}

// searchMultiResponse TMDB 原始响应结构。
type searchMultiResponse struct {
	Results []struct {
		ID           int    `json:"id"`
		MediaType    string `json:"media_type"`
		Title        string `json:"title"`          // movie
		Name         string `json:"name"`           // tv
		ReleaseDate  string `json:"release_date"`   // movie
		FirstAirDate string `json:"first_air_date"` // tv
		PosterPath   string `json:"poster_path"`
		Overview     string `json:"overview"`
	} `json:"results"`
}

// SearchMulti 搜索电影与剧集（zh-CN 优先），最多返回 20 条。
func (c *Client) SearchMulti(ctx context.Context, query string) ([]Item, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("TMDB API Key 未配置")
	}
	query = strings.TrimSpace(query)
	if query == "" || len(query) > 200 {
		return nil, fmt.Errorf("搜索关键词长度非法")
	}
	q := url.Values{}
	q.Set("api_key", c.apiKey)
	q.Set("query", query)
	q.Set("language", "zh-CN")
	q.Set("include_adult", "false")
	q.Set("page", "1")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, APIBase+"/search/multi?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 TMDB 失败: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("TMDB API Key 无效")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("TMDB 返回 %d", resp.StatusCode)
	}
	var raw searchMultiResponse
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("解析 TMDB 响应失败: %w", err)
	}
	var out []Item
	for _, r := range raw.Results {
		if r.MediaType != "movie" && r.MediaType != "tv" {
			continue // 只保留电影/剧集，忽略人物等
		}
		title, date := r.Title, r.ReleaseDate
		if r.MediaType == "tv" {
			title, date = r.Name, r.FirstAirDate
		}
		year := 0
		if len(date) >= 4 {
			year, _ = strconv.Atoi(date[:4])
		}
		overview := r.Overview
		if len(overview) > 500 {
			overview = overview[:500]
		}
		out = append(out, Item{
			ID: r.ID, Title: title, Year: year, MediaType: r.MediaType,
			PosterPath: r.PosterPath, Overview: overview,
		})
		if len(out) >= 20 {
			break
		}
	}
	return out, nil
}
