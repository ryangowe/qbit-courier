package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	methodCopy     = "copy"
	methodReflink  = "reflink"
	methodHardlink = "hardlink"
)

type Config struct {
	DeliverMethod  string            `toml:"deliver_method"`
	DeliverTargets Targets           `toml:"deliver_targets"`
	DeliveredTag   string            `toml:"delivered_tag"`
	CompletedAfter *time.Time        `toml:"completed_after"` // 未设置时为 nil，见 loadConfig
	PollInterval   time.Duration     `toml:"poll_interval"`
	LogLevel       slog.Level        `toml:"log_level"`
	QBittorrent    QBitConfig        `toml:"qbittorrent"`
	PathMapping    map[string]string `toml:"path_mapping"`
}

type QBitConfig struct {
	URL      string `toml:"url"`
	APIKey   string `toml:"api_key"` // 设置后不使用用户名和密码
	Username string `toml:"username"`
	Password string `toml:"password"`
}

// Targets 是 category -> 目标目录 的映射。
type Targets map[string]string

// UnmarshalTOML 接受路径列表（category 取路径末端的文件夹名）或 category -> 路径 的表。
func (t *Targets) UnmarshalTOML(data any) error {
	out := Targets{}
	switch v := data.(type) {
	case []any:
		for _, item := range v {
			path, ok := item.(string)
			if !ok {
				return fmt.Errorf("deliver_targets: expected a path string, got %v", item)
			}
			category := filepath.Base(path)
			if prev, dup := out[category]; dup {
				return fmt.Errorf("deliver_targets: %q and %q have the same folder name %q", prev, path, category)
			}
			out[category] = path
		}
	case map[string]any:
		for category, item := range v {
			path, ok := item.(string)
			if !ok {
				return fmt.Errorf("deliver_targets: path of category %q must be a string", category)
			}
			out[category] = path
		}
	default:
		return errors.New("deliver_targets: must be a list of paths or a table of category = path")
	}
	*t = out
	return nil
}

// defaultConfig 只包含需要用户填写的内容，完整的参考配置在 README 中。
// 不含 completed_after：等用户填好后由 loadConfig 写入。
const defaultConfig = `# 保存后自动生效，全部配置项见 README

# copy | reflink | hardlink
deliver_method = "copy"

# 要监听的 category，以及文件递交到哪里
deliver_targets = []

[qbittorrent]
url = "http://qbittorrent:8080"
# 使用 api_key（qBittorrent 5.2+），或用户名和密码
api_key = ""
username = ""
password = ""
`

// createConfig 在配置文件不存在时生成默认配置。
func createConfig(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	slog.Info("created default config, please edit it", "path", path)
	_, err = f.WriteString(defaultConfig)
	return errors.Join(err, f.Close())
}

// loadConfig 读取并解析配置。没有 completed_after 时视为首次运行，将当前时间写入配置文件。
// 只要文件可读就会返回其内容，即使配置无效。
func loadConfig(path string) ([]byte, *Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := parseConfig(raw)
	if err != nil || cfg.CompletedAfter != nil {
		return raw, cfg, err
	}
	stamped, cfg, err := stampConfig(raw, time.Now().Truncate(time.Second))
	if err == nil {
		err = overwrite(path, stamped)
	}
	if err != nil {
		// 不能只在内存中使用当前时间，否则每次重启都会漏掉停机期间完成的种子。
		return raw, nil, fmt.Errorf("completed_after: not set and cannot be written automatically: %w", err)
	}
	slog.Info("completed_after was not set, wrote the current time to the config", "completed_after", *cfg.CompletedAfter)
	return stamped, cfg, nil
}

// stampConfig 在文件开头插入 completed_after，其余内容原样保留。
func stampConfig(raw []byte, now time.Time) ([]byte, *Config, error) {
	out := append([]byte("completed_after = "+now.Format(time.RFC3339)+"\n"), raw...)
	cfg, err := parseConfig(out)
	return out, cfg, err
}

// overwrite 原地写入比原文件更长的内容。不用 rename，以支持单独挂载配置文件并保留其属主和权限。
func overwrite(path string, content []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(content)
	return errors.Join(err, f.Sync(), f.Close())
}

func parseConfig(raw []byte) (*Config, error) {
	cfg := &Config{
		DeliverMethod: methodCopy,
		DeliveredTag:  "delivered",
		PollInterval:  30 * time.Second,
	}
	meta, err := toml.Decode(string(raw), cfg)
	if err != nil {
		return nil, err
	}
	// 拼错的配置项直接报错，避免悄悄使用默认值。
	for _, key := range meta.Undecoded() {
		if key[0] != "deliver_targets" {
			return nil, fmt.Errorf("unknown key %q", key.String())
		}
	}
	// toml 库不会拒绝 deliver_targets 同时写成列表和 deliver_targets.xxx，而是悄悄丢弃先写的那个。
	if meta.Type("deliver_targets") == "Array" {
		for _, key := range meta.Keys() {
			if len(key) > 1 && key[0] == "deliver_targets" {
				return nil, fmt.Errorf("deliver_targets: remove either the list or %s, they cannot be combined", key)
			}
		}
	}
	if v, ok := os.LookupEnv("QBIT_API_KEY"); ok {
		cfg.QBittorrent.APIKey = v
	}
	if v, ok := os.LookupEnv("QBIT_USERNAME"); ok {
		cfg.QBittorrent.Username = v
	}
	if v, ok := os.LookupEnv("QBIT_PASSWORD"); ok {
		cfg.QBittorrent.Password = v
	}
	return cfg, cfg.validate()
}

func (c *Config) validate() error {
	switch c.DeliverMethod {
	case methodCopy, methodReflink, methodHardlink:
	default:
		return fmt.Errorf("deliver_method: %q is not one of copy, reflink, hardlink", c.DeliverMethod)
	}

	if len(c.DeliverTargets) == 0 {
		return errors.New("deliver_targets: at least one target is required")
	}
	for category, path := range c.DeliverTargets {
		if category == "" {
			return errors.New("deliver_targets: category must not be empty")
		}
		if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
			return fmt.Errorf("deliver_targets: %q must be an absolute path other than /", path)
		}
		c.DeliverTargets[category] = filepath.Clean(path)
	}

	// qbit 的 tag 以逗号分隔，且会去掉首尾空白。
	c.DeliveredTag = strings.TrimSpace(c.DeliveredTag)
	if c.DeliveredTag == "" || strings.Contains(c.DeliveredTag, ",") {
		return errors.New("delivered_tag: must be non-empty and must not contain a comma")
	}
	if c.PollInterval < time.Second {
		return errors.New(`poll_interval: must be at least "1s" (write it as a string with a unit)`)
	}

	u, err := url.Parse(c.QBittorrent.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("qbittorrent.url: must be an http(s) URL")
	}

	for from, to := range c.PathMapping {
		if !filepath.IsAbs(from) || !filepath.IsAbs(to) {
			return fmt.Errorf("path_mapping: %q -> %q must both be absolute paths", from, to)
		}
	}
	return nil
}

// localPath 将 qbit 看到的路径转换为本进程看到的路径，最长前缀优先。
func (c *Config) localPath(path string) string {
	path = filepath.Clean(path)
	best, result := -1, path
	for from, to := range c.PathMapping {
		from = filepath.Clean(from)
		rel, err := filepath.Rel(from, path)
		if err == nil && filepath.IsLocal(rel) && len(from) > best {
			best, result = len(from), filepath.Join(to, rel)
		}
	}
	return result
}
