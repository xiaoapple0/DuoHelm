package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func TestRegisterHandlerAndLookup(t *testing.T) {
	testsandbox.New(t)
	r := NewRegistry()
	if _, ok := r.Handler("h1"); ok {
		t.Fatal("空注册表不应找到 handler")
	}
	if got := r.Names(); got == nil || len(got) != 0 {
		t.Fatalf("空注册表 Names = %v，期望非 nil 的空切片", got)
	}
	called := ""
	mk := func(tag string) HandlerFunc {
		return func(ctx context.Context, run RunInfo) error {
			called = tag + ":" + run.TaskID
			return errors.New("from " + tag)
		}
	}
	for _, n := range []string{"b.h", "a.h", "c-h"} {
		if err := r.RegisterHandler(n, mk(n)); err != nil {
			t.Fatalf("RegisterHandler(%q): %v", n, err)
		}
	}
	fn, ok := r.Handler("a.h")
	if !ok {
		t.Fatal("应找到 a.h")
	}
	if err := fn(context.Background(), RunInfo{TaskID: "t9"}); err == nil || err.Error() != "from a.h" || called != "a.h:t9" {
		t.Fatalf("找到的不是 a.h 的回调: err=%v called=%q", err, called)
	}
	if got := fmt.Sprint(r.Names()); got != "[a.h b.h c-h]" {
		t.Fatalf("Names = %s，期望升序", got)
	}
}

// 重复注册返回错误且不覆盖原回调。
func TestRegisterHandlerDuplicateKeepsOriginal(t *testing.T) {
	testsandbox.New(t)
	r := NewRegistry()
	first := func(context.Context, RunInfo) error { return errors.New("first") }
	second := func(context.Context, RunInfo) error { return errors.New("second") }
	if err := r.RegisterHandler("h1", first); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterHandler("h1", second); !errors.Is(err, ErrHandlerExists) {
		t.Fatalf("重复注册 = %v，期望 ErrHandlerExists", err)
	}
	fn, _ := r.Handler("h1")
	if err := fn(context.Background(), RunInfo{}); err == nil || err.Error() != "first" {
		t.Fatalf("重复注册覆盖了原回调: %v", err)
	}
	if len(r.Names()) != 1 {
		t.Fatalf("Names = %v", r.Names())
	}
}

func TestRegisterHandlerRejectsInvalid(t *testing.T) {
	testsandbox.New(t)
	r := NewRegistry()
	ok := func(context.Context, RunInfo) error { return nil }
	for _, name := range []string{"", "a b", ".a", "a/b", strings.Repeat("a", 129)} {
		if err := r.RegisterHandler(name, ok); err == nil {
			t.Errorf("RegisterHandler(%q) 应失败", name)
		}
	}
	if err := r.RegisterHandler("h1", nil); err == nil {
		t.Error("nil 回调应被拒绝")
	}
	if got := r.Names(); len(got) != 0 {
		t.Errorf("被拒绝的注册不应留下名字: %v", got)
	}
	// 与 Task.Handler 同一口径：能注册的名字一定能作为 Task.Handler，反之亦然。
	for _, name := range []string{"h1", "a.b-c_d", strings.Repeat("a", 128)} {
		task := tradingTask("XSHG", tod(9, 30, 0))
		task.Handler = name
		if (NewRegistry().RegisterHandler(name, ok) == nil) != (task.Validate() == nil) {
			t.Errorf("%q: 注册表与 Task.Validate 对 handler 名的判定不一致", name)
		}
	}
}

func TestRegistryZeroValueAndConcurrency(t *testing.T) {
	testsandbox.New(t)
	var r Registry // 零值可用
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- r.RegisterHandler("same", func(context.Context, RunInfo) error { return nil })
			r.Handler("same")
			r.Names()
		}()
	}
	wg.Wait()
	close(errs)
	ok, exists := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrHandlerExists):
			exists++
		default:
			t.Errorf("意外错误: %v", err)
		}
	}
	if ok != 1 || exists != 15 {
		t.Fatalf("成功 %d、重复 %d，期望 1 与 15", ok, exists)
	}
}
