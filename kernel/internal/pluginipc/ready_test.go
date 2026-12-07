package pluginipc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fastWait() ReadyWait { return ReadyWait{Interval: 5 * time.Millisecond} }

func ctxMillis(t *testing.T, ms int) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(ms)*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}

func TestWaitReadyFileReadsAtomicallyWrittenFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ready")
	var writeErr error
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		time.Sleep(60 * time.Millisecond)
		writeErr = WriteReadyFile(p, "127.0.0.1:4242")
	}()
	// 主流程提前 Fatal 时也要等写文件的协程结束，避免与 t.TempDir 清理竞态。
	t.Cleanup(func() { <-finished })
	got, err := WaitReadyFile(ctxMillis(t, 10_000), p, fastWait())
	if err != nil {
		t.Fatal(err)
	}
	if got != "127.0.0.1:4242" {
		t.Fatalf("端点 %q", got)
	}
	<-finished
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	// 临时文件已被重命名走，目录里只剩就绪文件。
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 || ents[0].Name() != "ready" {
		t.Fatalf("目录里应只有就绪文件: %v", ents)
	}
}

func TestWaitReadyFileStripsOneTrailingNewline(t *testing.T) {
	for in, want := range map[string]string{"127.0.0.1:1": "127.0.0.1:1", "127.0.0.1:1\n": "127.0.0.1:1", "127.0.0.1:1\r\n": "127.0.0.1:1", "127.0.0.1:1\n\n": "127.0.0.1:1\n"} {
		p := filepath.Join(t.TempDir(), "ready")
		if err := os.WriteFile(p, []byte(in), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := WaitReadyFile(ctxMillis(t, 5000), p, fastWait())
		if err != nil || got != want {
			t.Errorf("%q -> %q, %v；期望 %q", in, got, err, want)
		}
	}
}

func TestWaitReadyFileTimesOutWhenMissing(t *testing.T) {
	_, err := WaitReadyFile(ctxMillis(t, 80), filepath.Join(t.TempDir(), "ready"), fastWait())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应因 ctx 超时返回: %v", err)
	}
}

func TestWaitReadyFileReportsPluginExit(t *testing.T) {
	exited := make(chan struct{})
	finished := make(chan struct{})
	go func() { defer close(finished); time.Sleep(40 * time.Millisecond); close(exited) }()
	t.Cleanup(func() { <-finished })
	_, err := WaitReadyFile(ctxMillis(t, 10_000), filepath.Join(t.TempDir(), "ready"), ReadyWait{Interval: 5 * time.Millisecond, Exited: exited})
	if !errors.Is(err, ErrPluginExited) {
		t.Fatalf("应返回 ErrPluginExited: %v", err)
	}
}

// 进程“写完就达成退出”：Exited 已关闭但就绪文件已落盘，仍然读到。
func TestWaitReadyFileReadsFileWrittenJustBeforeExit(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ready")
	if err := WriteReadyFile(p, "127.0.0.1:9"); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	close(exited)
	got, err := WaitReadyFile(ctxMillis(t, 5000), p, ReadyWait{Exited: exited})
	if err != nil || got != "127.0.0.1:9" {
		t.Fatalf("%q, %v", got, err)
	}
}

// 恶意/异常的就绪文件：立即拒绝（不是“未就绪”，不能等到超时才报）。
func TestWaitReadyFileRejectsMalformed(t *testing.T) {
	cases := map[string]func(t *testing.T, p string){
		"空文件":  func(t *testing.T, p string) { writeFile(t, p, "") },
		"仅换行":  func(t *testing.T, p string) { writeFile(t, p, "\n") },
		"超大文件": func(t *testing.T, p string) { writeFile(t, p, strings.Repeat("a", maxReadyFileSize+1)) },
		"目录":   func(t *testing.T, p string) { mustNoErr(t, os.Mkdir(p, 0o700)) },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "ready")
			setup(t, p)
			start := time.Now()
			_, err := WaitReadyFile(ctxMillis(t, 10_000), p, fastWait())
			if !errors.Is(err, ErrInvalidReadyFile) {
				t.Fatalf("应返回 ErrInvalidReadyFile: %v", err)
			}
			if time.Since(start) > 5*time.Second {
				t.Fatal("坏文件应立即拒绝，而不是等到超时")
			}
		})
	}
	// 恰好 4 KiB 的内容大小合法（再由端点校验拒绝）。
	p := filepath.Join(t.TempDir(), "ready")
	writeFile(t, p, strings.Repeat("a", maxReadyFileSize))
	if _, err := WaitReadyFile(ctxMillis(t, 5000), p, fastWait()); err != nil {
		t.Fatalf("恰好上限大小不应在读取层被拒绝: %v", err)
	}
}

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	mustNoErr(t, os.WriteFile(p, []byte(s), 0o600))
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestWriteReadyFileFailsWhenDirMissing(t *testing.T) {
	if err := WriteReadyFile(filepath.Join(t.TempDir(), "no", "ready"), "x"); err == nil {
		t.Fatal("目录不存在应返回错误")
	}
}
