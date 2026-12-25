package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"
)

var errAuth = errors.New("qBittorrent rejected the credentials")

type Torrent struct {
	Hash     string `json:"hash"`
	Name     string `json:"name"`
	Category string `json:"category"`
	State    string `json:"state"`
	Tags     string `json:"tags"`
	SavePath string `json:"save_path"`

	AddedOn int64 `json:"added_on"`
}

type TorrentFile struct {
	Name     string  `json:"name"` // 相对于 save_path
	Size     int64   `json:"size"`
	Progress float64 `json:"progress"`
	Priority int     `json:"priority"` // 0 表示不下载
}

func (t *Torrent) hasTag(tag string) bool {
	for s := range strings.SplitSeq(t.Tags, ",") {
		if strings.TrimSpace(s) == tag {
			return true
		}
	}
	return false
}

// ready 只接受文件已稳定的完成状态；moving、checkingUP、missingFiles 等留待下一轮。
func (t *Torrent) ready() bool {
	switch t.State {
	case "uploading", "stalledUP", "queuedUP", "forcedUP",
		"pausedUP",  // qbit 4.x
		"stoppedUP": // qbit 5.x
		return true
	}
	return false
}

type QBit struct {
	cfg  QBitConfig
	base string
	http *http.Client
}

func newQBit(cfg QBitConfig) *QBit {
	jar, _ := cookiejar.New(nil) // 选项为 nil 时不会出错
	return &QBit{
		cfg:  cfg,
		base: strings.TrimRight(cfg.URL, "/") + "/api/v2/",
		http: &http.Client{Jar: jar, Timeout: 30 * time.Second},
	}
}

// completed 返回某个 category 中已完成的种子。
func (q *QBit) completed(ctx context.Context, category string) ([]Torrent, error) {
	var list []Torrent
	query := url.Values{"filter": {"completed"}, "category": {category}}
	err := q.call(ctx, http.MethodGet, "torrents/info?"+query.Encode(), nil, &list)
	return list, err
}

// categories 返回 qbit 中所有 category 的名字，子分类为完整名称，如 tv/anime。
func (q *QBit) categories(ctx context.Context) (map[string]bool, error) {
	var raw map[string]json.RawMessage
	if err := q.call(ctx, http.MethodGet, "torrents/categories", nil, &raw); err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(raw))
	for name := range raw {
		names[name] = true
	}
	return names, nil
}

func (q *QBit) files(ctx context.Context, hash string) ([]TorrentFile, error) {
	var list []TorrentFile
	query := url.Values{"hash": {hash}}
	err := q.call(ctx, http.MethodGet, "torrents/files?"+query.Encode(), nil, &list)
	return list, err
}

func (q *QBit) addTag(ctx context.Context, hash, tag string) error {
	form := url.Values{"hashes": {hash}, "tags": {tag}}
	return q.call(ctx, http.MethodPost, "torrents/addTags", form, nil)
}

// call 发送请求；session 不存在或过期时登录并重试一次。
func (q *QBit) call(ctx context.Context, method, path string, form url.Values, out any) error {
	status, body, err := q.do(ctx, method, path, form)
	if err != nil {
		return err
	}
	if unauthorized(status) {
		if q.cfg.APIKey != "" {
			return fmt.Errorf("%w: HTTP %d, check api_key", errAuth, status)
		}
		if q.cfg.Username == "" {
			return fmt.Errorf("%w: neither api_key nor username is configured", errAuth)
		}
		if err := q.login(ctx); err != nil {
			return err
		}
		if status, body, err = q.do(ctx, method, path, form); err != nil {
			return err
		}
		if unauthorized(status) {
			return fmt.Errorf("%w: HTTP %d after login", errAuth, status)
		}
	}
	endpoint, _, _ := strings.Cut(path, "?")
	if status/100 != 2 {
		return fmt.Errorf("qBittorrent %s: HTTP %d", endpoint, status)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("qBittorrent %s: %w", endpoint, err)
	}
	return nil
}

func (q *QBit) login(ctx context.Context) error {
	form := url.Values{"username": {q.cfg.Username}, "password": {q.cfg.Password}}
	status, body, err := q.do(ctx, http.MethodPost, "auth/login", form)
	if err != nil {
		return err
	}
	// 旧版密码错误时返回 200 "Fails."，新版返回 401；IP 被封禁时返回 403。
	if unauthorized(status) || strings.TrimSpace(string(body)) == "Fails." {
		return fmt.Errorf("%w: HTTP %d %s", errAuth, status, strings.TrimSpace(string(body)))
	}
	if status/100 != 2 {
		return fmt.Errorf("qBittorrent login: HTTP %d", status)
	}
	return nil
}

func (q *QBit) do(ctx context.Context, method, path string, form url.Values) (int, []byte, error) {
	var payload io.Reader
	if form != nil {
		payload = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, q.base+path, payload)
	if err != nil {
		return 0, nil, err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if q.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+q.cfg.APIKey)
	}
	resp, err := q.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, body, err
}

func unauthorized(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}
