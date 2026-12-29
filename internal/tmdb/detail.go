package tmdb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

// GetByID 按 TMDB ID 读取电影/剧集详情（后端复核求片条目，
// 不信任前端提交的标题/海报，防止伪造）。未找到返回错误。
func (c *Client) GetByID(ctx context.Context, mediaType string, id int) (*Item, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("TMDB API Key 未配置")
	}
	if mediaType != "movie" && mediaType != "tv" {
		return nil, fmt.Errorf("媒体类型非法")
	}
	if id <= 0 {
		return nil, fmt.Errorf("TMDB ID 非法")
	}
	q := url.Values{}
	q.Set("api_key", c.apiKey)
	q.Set("language", "zh-CN")
	endpoint := APIBase + "/movie/" + strconv.Itoa(id) + "?" + q.Encode()
	if mediaType == "tv" {
		endpoint = APIBase + "/tv/" + strconv.Itoa(id) + "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		// H4：传输错误剥离含 api_key 的完整 URL，防止密钥泄露到前端/日志
		return nil, fmt.Errorf("请求 TMDB 失败: %v", sanitizeTransportErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("TMDB 条目不存在")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("TMDB 返回 %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var raw struct {
		ID           int    `json:"id"`
		Title        string `json:"title"`
		Name         string `json:"name"`
		ReleaseDate  string `json:"release_date"`
		FirstAirDate string `json:"first_air_date"`
		PosterPath   string `json:"poster_path"`
		Overview     string `json:"overview"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	title, date := raw.Title, raw.ReleaseDate
	if mediaType == "tv" {
		title, date = raw.Name, raw.FirstAirDate
	}
	year := 0
	if len(date) >= 4 {
		year, _ = strconv.Atoi(date[:4])
	}
	overview := raw.Overview
	if len(overview) > 500 {
		overview = overview[:500]
	}
	return &Item{
		ID: raw.ID, Title: title, Year: year, MediaType: mediaType,
		PosterPath: raw.PosterPath, Overview: overview,
	}, nil
}
