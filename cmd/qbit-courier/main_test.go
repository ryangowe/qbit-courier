package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const qbitSection = "\n[qbittorrent]\nurl = \"http://qbit:8080\"\n"

func TestConfigTargets(t *testing.T) {
	for name, tc := range map[string]struct{ body, wantErr string }{
		"list":         {`deliver_targets = ["/data/movies", "/data/tv/"]` + qbitSection, ""},
		"table":        {qbitSection + "[deliver_targets]\nmovies = \"/data/movies\"\ntv = \"/data/tv\"", ""},
		"dotted":       {"deliver_targets.movies = \"/data/movies\"\ndeliver_targets.\"tv\" = \"/data/tv\"" + qbitSection, ""},
		"both":         {"deliver_targets = [\"/a\"]\ndeliver_targets.tv = \"/data/tv\"" + qbitSection, "cannot be combined"},
		"both swapped": {"deliver_targets.tv = \"/data/tv\"\ndeliver_targets = [\"/a\"]" + qbitSection, "cannot be combined"},
		"dup":          {`deliver_targets = ["/a/movies", "/b/movies/"]` + qbitSection, "same folder name"},
		"none":         {qbitSection, "at least one"},
		"relative":     {`deliver_targets = ["movies"]` + qbitSection, "absolute"},
		"root":         {`deliver_targets = ["/"]` + qbitSection, "absolute"},
		"unknown key":  {"deliver_metod = \"copy\"\ndeliver_targets = [\"/a\"]" + qbitSection, "unknown key"},
		"method":       {"deliver_method = \"move\"\ndeliver_targets = [\"/a\"]" + qbitSection, "deliver_method"},
		"interval":     {"poll_interval = 30\ndeliver_targets = [\"/a\"]" + qbitSection, "poll_interval"},
		"tag":          {"delivered_tag = \"a,b\"\ndeliver_targets = [\"/a\"]" + qbitSection, "delivered_tag"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := parseConfig([]byte(tc.body))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.DeliverTargets) != 2 || cfg.DeliverTargets["movies"] != "/data/movies" || cfg.DeliverTargets["tv"] != "/data/tv" {
				t.Fatalf("targets = %v", cfg.DeliverTargets)
			}
			if cfg.DeliveredTag != "delivered" || cfg.DeliverMethod != methodCopy {
				t.Fatalf("bad defaults: %+v", cfg)
			}
		})
	}
}

func TestExampleConfig(t *testing.T) {
	raw, err := os.ReadFile("../../config.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseConfig(raw); err != nil {
		t.Fatal(err)
	}
	// README 内联了同一份配置，两者必须保持一致。
	if !strings.Contains(read(t, "../../README.md"), "```toml\n"+string(raw)+"```") {
		t.Fatal("README.md is out of sync with config.example.toml")
	}
}

func TestLocalPath(t *testing.T) {
	cfg := Config{PathMapping: map[string]string{"/downloads": "/data/dl", "/downloads/tv": "/tv"}}
	for in, want := range map[string]string{
		"/downloads/":       "/data/dl",
		"/downloads/a":      "/data/dl/a",
		"/downloads/tv/x":   "/tv/x",
		"/downloads-old/a":  "/downloads-old/a",
		"/somewhere/else/a": "/somewhere/else/a",
	} {
		if got := cfg.localPath(in); got != want {
			t.Errorf("localPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fixture 返回源目录、目标目录和包含一个未选中文件的文件列表。
func fixture(t *testing.T) (src, dst string, files []TorrentFile) {
	src, dst = t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "Show/e1.mkv"), "one")
	write(t, filepath.Join(src, "Show/subs/e1.srt"), "subtitle")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(src, "Show/e1.mkv"), old, old); err != nil {
		t.Fatal(err)
	}
	return src, dst, []TorrentFile{
		{Name: "Show/e1.mkv", Size: 3, Progress: 1, Priority: 1},
		{Name: "Show/subs/e1.srt", Size: 8, Progress: 1, Priority: 7},
		{Name: "Show/skipped.nfo", Size: 5, Progress: 0.2, Priority: 0},
	}
}

func TestDeliver(t *testing.T) {
	for _, method := range []string{methodCopy, methodReflink, methodHardlink} {
		t.Run(method, func(t *testing.T) {
			src, dst, files := fixture(t)
			// 第二次执行必须幂等。
			for range 2 {
				err := deliver(t.Context(), method, src, dst, files)
				if method == methodReflink && errors.Is(err, unix.EOPNOTSUPP) {
					// 不支持时必须报错，不得退回普通复制。
					if entries, _ := os.ReadDir(dst); len(entries) != 0 {
						t.Fatalf("leftovers: %v", entries)
					}
					t.Skip("filesystem does not support reflink; set TMPDIR to a btrfs mount")
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if read(t, filepath.Join(dst, "Show/e1.mkv")) != "one" || read(t, filepath.Join(dst, "Show/subs/e1.srt")) != "subtitle" {
				t.Fatal("wrong content")
			}
			a, _ := os.Stat(filepath.Join(src, "Show/e1.mkv"))
			b, _ := os.Stat(filepath.Join(dst, "Show/e1.mkv"))
			if os.SameFile(a, b) != (method == methodHardlink) {
				t.Fatal("wrong link relationship")
			}
			if !a.ModTime().Equal(b.ModTime()) {
				t.Fatal("mtime not preserved")
			}
			for _, name := range []string{stagingName, "Show/skipped.nfo"} {
				if _, err := os.Lstat(filepath.Join(dst, name)); !os.IsNotExist(err) {
					t.Fatalf("%s should not exist", name)
				}
			}
		})
	}
}

func TestDeliverResumesPartialPublish(t *testing.T) {
	src, dst, files := fixture(t)
	if err := deliver(t.Context(), methodCopy, src, dst, files); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dst, "Show/subs/e1.srt")); err != nil {
		t.Fatal(err)
	}
	if err := deliver(t.Context(), methodCopy, src, dst, files); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(dst, "Show/subs/e1.srt")) != "subtitle" {
		t.Fatal("missing file was not redelivered")
	}
}

func TestDeliverRefuses(t *testing.T) {
	type setup func(t *testing.T, src string, dst *string, files []TorrentFile)
	for name, tc := range map[string]struct {
		method, wantErr string
		setup           setup
	}{
		"conflict": {methodCopy, "conflict", func(t *testing.T, _ string, dst *string, _ []TorrentFile) {
			write(t, filepath.Join(*dst, "Show/subs/e1.srt"), "mine")
		}},
		"target is source": {methodHardlink, "conflict", func(_ *testing.T, src string, dst *string, _ []TorrentFile) { *dst = src }},
		"existing hardlink is no copy": {methodCopy, "conflict", func(t *testing.T, src string, dst *string, _ []TorrentFile) {
			if err := os.Mkdir(filepath.Join(*dst, "Show"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(filepath.Join(src, "Show/e1.mkv"), filepath.Join(*dst, "Show/e1.mkv")); err != nil {
				t.Fatal(err)
			}
		}},
		"missing target": {methodCopy, "target directory", func(_ *testing.T, _ string, dst *string, _ []TorrentFile) { *dst += "/nope" }},
		"traversal":      {methodCopy, "unsafe", func(_ *testing.T, _ string, _ *string, f []TorrentFile) { f[1].Name = "../evil" }},
		"wrong size":     {methodCopy, "expected", func(_ *testing.T, _ string, _ *string, f []TorrentFile) { f[1].Size = 9 }},
		"incomplete":     {methodCopy, "not fully", func(_ *testing.T, _ string, _ *string, f []TorrentFile) { f[1].Progress = 0.9 }},
		"symlink source": {methodCopy, "regular", func(t *testing.T, src string, _ *string, _ []TorrentFile) {
			p := filepath.Join(src, "Show/subs/e1.srt")
			os.Remove(p)
			if err := os.Symlink("/etc/passwd", p); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			src, dst, files := fixture(t)
			tc.setup(t, src, &dst, files)
			err := deliver(t.Context(), tc.method, src, dst, files)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if name == "conflict" {
				if read(t, filepath.Join(dst, "Show/subs/e1.srt")) != "mine" {
					t.Fatal("existing file was overwritten")
				}
				if _, err := os.Stat(filepath.Join(dst, "Show/e1.mkv")); !os.IsNotExist(err) {
					t.Fatal("partial delivery on conflict")
				}
			}
		})
	}
}

func TestDeliverCancelled(t *testing.T) {
	src, dst, files := fixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := deliver(ctx, methodCopy, src, dst, files); err == nil {
		t.Fatal("expected an error")
	}
	if entries, _ := os.ReadDir(dst); len(entries) != 0 {
		t.Fatalf("leftovers: %v", entries)
	}
}

// fakeQBit 模拟需要登录的 WebUI。
type fakeQBit struct {
	torrents []Torrent
	files    []TorrentFile
	logins   int
	tagFails int
}

func (f *fakeQBit) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v2/auth/login" {
		f.logins++
		if r.FormValue("password") != "secret" {
			fmt.Fprint(w, "Fails.")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "ok", Path: "/"})
		fmt.Fprint(w, "Ok.")
		return
	}
	c, err := r.Cookie("SID")
	if (err != nil || c.Value != "ok") && r.Header.Get("Authorization") != "Bearer qbt_key" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch r.URL.Path {
	case "/api/v2/torrents/info":
		json.NewEncoder(w).Encode(f.torrents)
	case "/api/v2/torrents/files":
		json.NewEncoder(w).Encode(f.files)
	case "/api/v2/torrents/addTags":
		if f.tagFails > 0 {
			f.tagFails--
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		for i := range f.torrents {
			if f.torrents[i].Hash == r.FormValue("hashes") {
				f.torrents[i].Tags += ", " + r.FormValue("tags")
			}
		}
	}
}

func startCourier(t *testing.T, fake *fakeQBit, target, password string) (*Courier, string) {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	path := filepath.Join(t.TempDir(), "config.toml")
	write(t, path, fmt.Sprintf("[deliver_targets]\ntv = %q\n[qbittorrent]\nurl = %q\nusername = \"admin\"\npassword = %q\n", target, srv.URL, password))
	c, err := newCourier(path, new(slog.LevelVar))
	if err != nil {
		t.Fatal(err)
	}
	return c, path
}

func TestCourier(t *testing.T) {
	src, dst, files := fixture(t)
	fake := &fakeQBit{files: files, tagFails: 1, torrents: []Torrent{
		{Hash: "a", Category: "tv", State: "stalledUP", Tags: "x", SavePath: src},
		{Hash: "b", Category: "tv", State: "moving", SavePath: src},
		{Hash: "c", Category: "tv/sub", State: "uploading", SavePath: src},
	}}
	c, _ := startCourier(t, fake, dst, "secret")

	c.poll(t.Context()) // 递交成功，但打 tag 失败
	if fake.torrents[0].hasTag("delivered") {
		t.Fatal("tagged too early")
	}
	// 用户此时移走文件也不应触发重复递交，只需补打 tag。
	if err := os.RemoveAll(filepath.Join(dst, "Show")); err != nil {
		t.Fatal(err)
	}
	c.poll(t.Context())
	if !fake.torrents[0].hasTag("delivered") || !fake.torrents[0].hasTag("x") {
		t.Fatalf("tags = %q", fake.torrents[0].Tags)
	}
	if entries, _ := os.ReadDir(dst); len(entries) != 0 {
		t.Fatal("delivered twice")
	}
	if fake.torrents[1].Tags != "" || fake.torrents[2].Tags != "" {
		t.Fatal("torrent that is not eligible was delivered")
	}
	if fake.logins != 1 {
		t.Fatalf("logins = %d", fake.logins)
	}

	// 手动移除 tag 即可重新递交。
	fake.torrents[0].Tags = ""
	c.poll(t.Context())
	read(t, filepath.Join(dst, "Show/e1.mkv"))
}

func TestCourierBacksOff(t *testing.T) {
	src, dst, files := fixture(t)
	fake := &fakeQBit{files: files, torrents: []Torrent{{Hash: "a", Category: "tv", State: "stalledUP", SavePath: src + "/gone"}}}
	c, _ := startCourier(t, fake, dst, "secret")
	c.poll(t.Context())
	if c.retries["a"].delay != retryMin {
		t.Fatalf("retry = %+v", c.retries["a"])
	}
	fake.torrents[0].SavePath = src
	c.poll(t.Context())
	if fake.torrents[0].hasTag("delivered") {
		t.Fatal("retried without waiting")
	}
	c.resetRetries()
	c.poll(t.Context())
	if !fake.torrents[0].hasTag("delivered") {
		t.Fatal("not delivered after reset")
	}
}

func TestAuthFailureAndReload(t *testing.T) {
	src, dst, files := fixture(t)
	fake := &fakeQBit{files: files, torrents: []Torrent{{Hash: "a", Category: "tv", State: "stalledUP", SavePath: src}}}
	c, path := startCourier(t, fake, dst, "wrong")
	c.poll(t.Context())
	c.poll(t.Context())
	if fake.logins != 1 {
		t.Fatalf("logins = %d, must not hammer the login endpoint", fake.logins)
	}

	good := strings.Replace(read(t, path), "wrong", "secret", 1)
	write(t, path, "not toml")
	old := c.cfg
	c.reload()
	if c.cfg != old {
		t.Fatal("invalid config was applied")
	}
	write(t, path, good)
	c.reload()
	c.poll(t.Context())
	if !fake.torrents[0].hasTag("delivered") {
		t.Fatal("not delivered after config reload")
	}
}

func TestAPIKey(t *testing.T) {
	src, dst, files := fixture(t)
	fake := &fakeQBit{files: files, torrents: []Torrent{{Hash: "a", Category: "tv", State: "stalledUP", SavePath: src}}}
	t.Setenv("QBIT_API_KEY", "qbt_wrong")
	c, _ := startCourier(t, fake, dst, "secret")
	c.poll(t.Context())
	if c.authUntil.IsZero() || fake.torrents[0].hasTag("delivered") {
		t.Fatal("wrong key must be treated as an authentication failure")
	}
	t.Setenv("QBIT_API_KEY", "qbt_key")
	c, _ = startCourier(t, fake, dst, "secret")
	c.poll(t.Context())
	if !fake.torrents[0].hasTag("delivered") {
		t.Fatal("not delivered with a valid key")
	}
	if fake.logins != 0 {
		t.Fatalf("logins = %d, the key must replace the login", fake.logins)
	}
}
