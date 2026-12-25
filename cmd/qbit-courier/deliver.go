package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// stagingName 是目标目录下由本程序独占的暂存目录。放在目标目录内，才能保证最后的 rename 不跨文件系统。
const stagingName = ".qbit-courier"

// copyChunk 决定复制大文件时检查退出信号的粒度。
const copyChunk = 64 << 20

// progressInterval 是复制进度日志的最小间隔。
const progressInterval = time.Minute

var errSourceMissing = errors.New("source file not found")

// progress 统计一个种子的复制进度，并定期输出日志。
type progress struct {
	log         *slog.Logger
	done, total int64
	next        time.Time
}

func (p *progress) add(n int64) {
	p.done += n
	if now := time.Now(); p.done < p.total && !now.Before(p.next) {
		p.next = now.Add(progressInterval)
		p.log.Info("copying",
			"progress", fmt.Sprintf("%d%%", int(float64(p.done)/float64(p.total)*100)),
			"copied_mib", p.done>>20, "total_mib", p.total>>20)
	}
}

type item struct {
	src, dst string
	staged   string // 为空表示目标已存在，无需再处理
}

// deliver 将 srcRoot 下的文件按原有目录结构递交到 target。
//
// 所有文件先进入暂存目录，全部成功后才 rename 到最终位置，因此目标目录中不会出现不完整的文件。
// 重复执行是安全的：已递交的文件会被跳过，内容不同的同名文件不会被覆盖。
func deliver(ctx context.Context, log *slog.Logger, method, srcRoot, target string, files []TorrentFile) error {
	// 不自动创建 target：它不存在往往意味着 volume 没有挂载。
	if st, err := os.Stat(target); err != nil {
		return fmt.Errorf("target directory: %w", err)
	} else if !st.IsDir() {
		return fmt.Errorf("target %s is not a directory", target)
	}

	var items []item
	prog := &progress{log: log, next: time.Now().Add(progressInterval)}
	for _, f := range files {
		if f.Priority == 0 {
			continue
		}
		if f.Progress < 1 {
			return fmt.Errorf("%s is not fully downloaded", f.Name)
		}
		if !filepath.IsLocal(f.Name) {
			return fmt.Errorf("unsafe file path %q", f.Name)
		}
		it := item{src: filepath.Join(srcRoot, f.Name), dst: filepath.Join(target, f.Name)}
		st, err := os.Lstat(it.src)
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %s", errSourceMissing, it.src)
		}
		if err != nil {
			return fmt.Errorf("source file: %w", err)
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("source %s is not a regular file", it.src)
		}
		if st.Size() != f.Size {
			return fmt.Errorf("source %s has size %d, expected %d", it.src, st.Size(), f.Size)
		}
		done, err := alreadyDelivered(method, st, it.dst)
		if err != nil {
			return err
		}
		if !done {
			it.staged = filepath.Join(target, stagingName, strconv.Itoa(len(items)))
			prog.total += f.Size
		}
		items = append(items, it)
	}
	if len(items) == 0 {
		return errors.New("torrent has no selected files")
	}

	staging := filepath.Join(target, stagingName)
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := os.Mkdir(staging, 0o777); err != nil {
		return err
	}

	for _, it := range items {
		if it.staged == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := place(ctx, prog, method, it.src, it.staged); err != nil {
			return fmt.Errorf("%s %s: %w", method, it.src, err)
		}
	}

	dirs := map[string]struct{}{}
	for _, it := range items {
		// 已存在的文件也要同步所在目录：上次可能在 rename 之后、同步之前中断。
		for dir := filepath.Dir(it.dst); ; dir = filepath.Dir(dir) {
			dirs[dir] = struct{}{}
			if dir == target {
				break
			}
		}
		if it.staged == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(it.dst), 0o777); err != nil {
			return err
		}
		if err := renameNoReplace(it.staged, it.dst); err != nil {
			return err
		}
	}
	// 打上 tag 后用户可能随即删除源文件，因此必须先落盘。
	for dir := range dirs {
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

// alreadyDelivered 判断 dst 是否为之前递交的结果；若是无关文件则返回错误。
func alreadyDelivered(method string, src fs.FileInfo, dst string) (bool, error) {
	st, err := os.Lstat(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	same := os.SameFile(src, st)
	if method == methodHardlink {
		// 链接数为 1 说明 dst 就是源文件本身（目标目录与下载目录重合）。
		if same && st.Sys().(*syscall.Stat_t).Nlink > 1 {
			return true, nil
		}
	} else if !same && st.Mode().IsRegular() && st.Size() == src.Size() &&
		// 复制时保留了 mtime；部分文件系统的精度只有 2 秒。
		st.ModTime().Sub(src.ModTime()).Abs() <= 2*time.Second {
		return true, nil
	}
	return false, fmt.Errorf("conflict: %s already exists and was not delivered from this torrent by %s", dst, method)
}

// place 以指定方式在 dst 处生成 src 的副本或链接，dst 必须不存在。
func place(ctx context.Context, prog *progress, method, src, dst string) error {
	if method == methodHardlink {
		return os.Link(src, dst)
	}

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	// 不做 chmod：在 Synology 上它会丢弃从共享文件夹继承的 ACL。
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return err
	}
	defer out.Close()

	if method == methodReflink {
		if err := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err != nil {
			return fmt.Errorf("FICLONE: %w", err)
		}
	} else if err := copyData(ctx, prog, out, in, st.Size()); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, time.Time{}, st.ModTime())
}

func copyData(ctx context.Context, prog *progress, out, in *os.File, size int64) error {
	for left := size; left > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.CopyN(out, in, min(left, copyChunk))
		if err != nil {
			return err // 源文件变短时为 io.EOF
		}
		left -= n
		prog.add(n)
	}
	return nil
}

func renameNoReplace(from, to string) error {
	err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
		// 旧内核或部分文件系统不支持 RENAME_NOREPLACE。
		if _, err := os.Lstat(to); err == nil {
			return &fs.PathError{Op: "rename", Path: to, Err: fs.ErrExist}
		}
		return os.Rename(from, to)
	}
	if err != nil {
		return &fs.PathError{Op: "rename", Path: to, Err: err}
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	// 部分文件系统不支持对目录 fsync，返回 EINVAL。
	if err := d.Sync(); err != nil && !errors.Is(err, unix.EINVAL) {
		return err
	}
	return nil
}
