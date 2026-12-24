// qbit-courier 将 qBittorrent 中下载完成的种子递交到外部目录。
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	path := flag.String("config", "/config/config.toml", "path to the config file")
	flag.Parse()

	level := new(slog.LevelVar)
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level})))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)

	if err := createConfig(*path); err != nil {
		slog.Error("cannot create default config", "err", err)
	}
	if courier := waitCourier(ctx, *path, level); courier != nil {
		courier.run(ctx, hup)
	}
	slog.Info("stopped")
}

// waitCourier 等到配置有效为止。不直接退出，否则 s6 会不断重启服务并刷屏。
// ctx 取消时返回 nil。
func waitCourier(ctx context.Context, path string, level *slog.LevelVar) *Courier {
	last := ""
	for {
		courier, err := newCourier(path, level)
		if err == nil {
			return courier
		}
		if err.Error() != last {
			last = err.Error()
			slog.Error("invalid config, waiting for it to be fixed", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(5 * time.Second):
		}
	}
}
