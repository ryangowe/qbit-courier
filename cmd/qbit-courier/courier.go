package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

const (
	retryMin = time.Minute
	retryMax = time.Hour
	// qbit 默认在连续 5 次登录失败后封禁 IP，因此凭据被拒后要大幅降低重试频率。
	authRetry = 30 * time.Minute
)

type retry struct {
	delay time.Duration
	at    time.Time
}

type Courier struct {
	path  string
	raw   []byte // 最近一次读到的配置内容，无论是否有效
	level *slog.LevelVar

	cfg  *Config
	qbit *QBit

	untagged  map[string]string // 已递交但尚未打上 tag 的种子：hash -> 目标目录
	retries   map[string]retry  // 递交失败的种子
	authUntil time.Time
	offline   bool
	skipped   int // 上一轮因早于 completed_after 而跳过的种子数
}

func newCourier(path string, level *slog.LevelVar) (*Courier, error) {
	raw, cfg, err := loadConfig(path)
	if raw == nil {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c := &Courier{path: path, raw: raw, level: level, untagged: map[string]string{}}
	c.apply(cfg)
	return c, nil
}

func (c *Courier) apply(cfg *Config) {
	c.cfg = cfg
	c.qbit = newQBit(cfg.QBittorrent)
	c.level.Set(cfg.LogLevel)
	c.skipped = 0
	c.resetRetries()
	for category, target := range cfg.DeliverTargets {
		slog.Info("watching", "category", category, "target", target, "method", cfg.DeliverMethod)
		if _, err := os.Stat(target); err != nil {
			slog.Warn("target directory is not accessible", "category", category, "err", err)
		}
		// 清理上次异常退出时留下的暂存文件。
		if err := os.RemoveAll(filepath.Join(target, stagingName)); err != nil {
			slog.Warn("cannot remove stale staging directory", "err", err)
		}
	}
}

func (c *Courier) resetRetries() {
	c.retries = map[string]retry{}
	c.authUntil = time.Time{}
}

// reload 在配置内容变化时应用新配置；新配置无效则保留旧配置。
func (c *Courier) reload() {
	raw, err := os.ReadFile(c.path)
	if err != nil {
		slog.Warn("cannot read config, keeping the current one", "err", err)
		return
	}
	if bytes.Equal(raw, c.raw) {
		return
	}
	raw, cfg, err := loadConfig(c.path)
	if raw != nil {
		c.raw = raw
	}
	if err != nil {
		slog.Error("invalid config, keeping the current one", "err", err)
		return
	}
	slog.Info("config reloaded")
	c.apply(cfg)
}

// run 循环执行直到 ctx 取消；wake 立即触发一轮并清除重试等待。
func (c *Courier) run(ctx context.Context, wake <-chan os.Signal) {
	for {
		c.poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-wake:
			c.resetRetries()
		case <-time.After(c.cfg.PollInterval):
		}
		c.reload()
	}
}

func (c *Courier) poll(ctx context.Context) {
	if time.Now().Before(c.authUntil) {
		return
	}
	err := c.scan(ctx)
	switch {
	case ctx.Err() != nil:
	case err == nil:
		if c.offline {
			slog.Info("qBittorrent is reachable again")
		}
		c.offline = false
	case errors.Is(err, errAuth):
		c.authUntil = time.Now().Add(authRetry)
		slog.Error("authentication failed; edit the config or send SIGHUP to retry sooner", "err", err, "retry_in", authRetry)
	case !c.offline:
		c.offline = true
		slog.Warn("qBittorrent request failed, will keep retrying", "err", err)
	default:
		slog.Debug("qBittorrent request failed", "err", err)
	}
}

// scan 执行一轮检查。仅 qbit 通信失败时返回错误，单个种子递交失败不影响其他种子。
func (c *Courier) scan(ctx context.Context) error {
	seen := map[string]bool{}
	skipped := 0
	for category, target := range c.cfg.DeliverTargets {
		torrents, err := c.qbit.completed(ctx, category)
		if err != nil {
			return err
		}
		for _, t := range torrents {
			seen[t.Hash] = true
			// 启用子分类时 qbit 会一并返回 category/sub，这里只接受精确匹配。
			if t.Category != category || t.hasTag(c.cfg.DeliveredTag) || !t.ready() {
				continue
			}
			if t.completedAt().Before(*c.cfg.CompletedAfter) {
				skipped++
				continue
			}
			if err := c.handle(ctx, t, target); err != nil {
				return err
			}
		}
	}
	if skipped != c.skipped && skipped > 0 {
		slog.Info("skipped torrents completed before completed_after", "count", skipped, "completed_after", *c.cfg.CompletedAfter)
	}
	c.skipped = skipped
	// 忘记已从 qbit 移除的种子。
	for hash := range c.retries {
		if !seen[hash] {
			delete(c.retries, hash)
		}
	}
	for hash := range c.untagged {
		if !seen[hash] {
			delete(c.untagged, hash)
		}
	}
	return nil
}

func (c *Courier) handle(ctx context.Context, t Torrent, target string) error {
	log := slog.With("torrent", t.Name, "hash", t.Hash, "category", t.Category)

	if c.untagged[t.Hash] != target {
		r := c.retries[t.Hash]
		if time.Now().Before(r.at) {
			return nil
		}
		files, err := c.qbit.files(ctx, t.Hash)
		if err != nil {
			return err
		}
		log.Info("delivering", "target", target)
		start := time.Now()
		if err := deliver(ctx, c.cfg.DeliverMethod, c.cfg.localPath(t.SavePath), target, files); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r.delay = min(max(r.delay*2, retryMin), retryMax)
			r.at = time.Now().Add(r.delay)
			c.retries[t.Hash] = r
			log.Error("delivery failed", "err", err, "retry_in", r.delay)
			return nil
		}
		delete(c.retries, t.Hash)
		c.untagged[t.Hash] = target
		log.Info("delivered", "target", target, "took", time.Since(start).Round(time.Millisecond))
	}

	if err := c.qbit.addTag(ctx, t.Hash, c.cfg.DeliveredTag); err != nil {
		return err
	}
	delete(c.untagged, t.Hash)
	return nil
}
