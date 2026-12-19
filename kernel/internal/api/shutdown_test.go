package api

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
)

// fakeShutdown 记录 RequestShutdown 的调用，并在调用瞬间记下审计链里已有的 kernel.shutdown 条数（验证“先写审计后停机”）。
type fakeShutdown struct {
	mu          sync.Mutex
	w           *fakeWriter
	reasons     []string
	auditsAtHit []int
}

func (f *fakeShutdown) RequestShutdown(reason string) {
	f.w.mu.Lock()
	n := 0
	for _, a := range f.w.audits {
		if a.action == AuditKernelShutdown {
			n++
		}
	}
	f.w.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reasons = append(f.reasons, reason)
	f.auditsAtHit = append(f.auditsAtHit, n)
}

func (f *fakeShutdown) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reasons)
}

func newShutdownEnv(t *testing.T) (*env, *fakeShutdown) {
	t.Helper()
	fs := &fakeShutdown{}
	e := newEnvOpts(t, nil, func(o *Options) { o.Shutdown = fs })
	fs.w = e.w
	return e, fs
}

func shutdownAudits(e *env) []auditEntry {
	e.w.mu.Lock()
	defer e.w.mu.Unlock()
	var out []auditEntry
	for _, a := range e.w.audits {
		if a.action == AuditKernelShutdown {
			out = append(out, a)
		}
	}
	return out
}

const goodSHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// 审计先于停机：触发停机的瞬间，kernel.shutdown 审计必须已经落入审计链；审计带全部请求字段与客户端类型。
func TestShutdownAuditsBeforeTriggering(t *testing.T) {
	e, fs := newShutdownEnv(t)
	resp, err := e.client().Shutdown(context.Background(), connect.NewRequest(&kernelv1.ShutdownRequest{
		Reason: "升级前停机", UpdateToVersion: "1.2.3", ArtifactSha256: goodSHA,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.GetAlreadyInProgress() {
		t.Error("首次受理不应是 already_in_progress")
	}
	if fs.calls() != 1 || fs.reasons[0] != "升级前停机" {
		t.Fatalf("停机触发 = %v，期望恰好一次且带 reason", fs.reasons)
	}
	if fs.auditsAtHit[0] != 1 {
		t.Errorf("触发停机时审计链里已有 %d 条 kernel.shutdown，期望 1（审计必须先于停机）", fs.auditsAtHit[0])
	}
	au := shutdownAudits(e)
	if len(au) != 1 || au[0].actor != ActorUser {
		t.Fatalf("审计 = %+v", au)
	}
	want := map[string]any{"client": "cli", "reason": "升级前停机", "update_to_version": "1.2.3", "artifact_sha256": goodSHA}
	if !reflect.DeepEqual(au[0].payload, want) {
		t.Errorf("审计 payload = %v，期望 %v", au[0].payload, want)
	}
}

// 非更新停机只记录出现的字段，不写空串字段。
func TestShutdownAuditOmitsUnsetFields(t *testing.T) {
	e, _ := newShutdownEnv(t)
	if _, err := e.client().Shutdown(context.Background(), connect.NewRequest(&kernelv1.ShutdownRequest{})); err != nil {
		t.Fatal(err)
	}
	au := shutdownAudits(e)
	if len(au) != 1 || !reflect.DeepEqual(au[0].payload, map[string]any{"client": "cli"}) {
		t.Errorf("审计 = %+v，期望只有 client", au)
	}
}

// 停机受理后再次调用幂等：不重复写审计、不重复触发。
func TestShutdownIsIdempotent(t *testing.T) {
	e, fs := newShutdownEnv(t)
	c := e.client()
	ctx := context.Background()
	if _, err := c.Shutdown(ctx, connect.NewRequest(&kernelv1.ShutdownRequest{Reason: "第一次"})); err != nil {
		t.Fatal(err)
	}
	resp, err := c.Shutdown(ctx, connect.NewRequest(&kernelv1.ShutdownRequest{Reason: "第二次"}))
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Msg.GetAlreadyInProgress() {
		t.Error("第二次调用应返回 already_in_progress")
	}
	if n := len(shutdownAudits(e)); n != 1 || fs.calls() != 1 {
		t.Errorf("审计 %d 条、触发 %d 次，期望各 1", n, fs.calls())
	}
}

// 并发调用只有一次写审计并触发停机。
func TestShutdownConcurrentCallsAuditOnce(t *testing.T) {
	e, fs := newShutdownEnv(t)
	c := e.client()
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Shutdown(context.Background(), connect.NewRequest(&kernelv1.ShutdownRequest{})); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := len(shutdownAudits(e)); n != 1 || fs.calls() != 1 {
		t.Errorf("审计 %d 条、触发 %d 次，期望各 1", n, fs.calls())
	}
}

// 审计写入失败：返回 Internal、不停机、不泄露底层错误；标记不置位，修复后重试仍能停机。
func TestShutdownAuditFailureDoesNotShutDown(t *testing.T) {
	e, fs := newShutdownEnv(t)
	e.w.auditErr = errors.New("secret/path 审计库坏了")
	c := e.client()
	_, err := c.Shutdown(context.Background(), connect.NewRequest(&kernelv1.ShutdownRequest{}))
	wantErr(t, err, connect.CodeInternal)
	if strings.Contains(err.Error(), "secret/path") {
		t.Errorf("底层错误不得回显给客户端: %v", err)
	}
	if fs.calls() != 0 {
		t.Fatalf("审计失败时不得触发停机，实际触发 %d 次", fs.calls())
	}
	e.w.mu.Lock()
	e.w.auditErr = nil
	e.w.mu.Unlock()
	if _, err := c.Shutdown(context.Background(), connect.NewRequest(&kernelv1.ShutdownRequest{})); err != nil {
		t.Fatalf("审计恢复后重试应成功: %v", err)
	}
	if fs.calls() != 1 || len(shutdownAudits(e)) != 1 {
		t.Errorf("重试后触发 %d 次、审计 %d 条，期望各 1", fs.calls(), len(shutdownAudits(e)))
	}
}

// 参数不合法：InvalidArgument，既不写审计也不停机。
func TestShutdownValidation(t *testing.T) {
	e, fs := newShutdownEnv(t)
	c := e.client()
	bad := map[string]*kernelv1.ShutdownRequest{
		"reason 257 字节": {Reason: strings.Repeat("a", MaxHaltReasonBytes+1)},
		"reason 含换行":    {Reason: "a\nb"},
		"reason 含 ESC":  {Reason: "\x1b[31m"},
		"version 65 字节": {UpdateToVersion: strings.Repeat("1", MaxUpdateVersionBytes+1)},
		"version 含控制字符": {UpdateToVersion: "1.0\n"},
		"version 含 NUL": {UpdateToVersion: "1\x00"},
		"sha 缺 version": {ArtifactSha256: goodSHA},
		"sha 大写":        {UpdateToVersion: "1", ArtifactSha256: strings.ToUpper(goodSHA)},
		"sha 63 位":      {UpdateToVersion: "1", ArtifactSha256: goodSHA[1:]},
		"sha 65 位":      {UpdateToVersion: "1", ArtifactSha256: goodSHA + "0"},
		"sha 带前缀":       {UpdateToVersion: "1", ArtifactSha256: "sha256:" + goodSHA[7:]},
		"sha 末尾换行（正则 $ 的陷阱）": {UpdateToVersion: "1", ArtifactSha256: goodSHA + "\n"},
		"sha 非十六进制":          {UpdateToVersion: "1", ArtifactSha256: strings.Repeat("g", 64)},
	}
	for name, req := range bad {
		t.Run(name, func(t *testing.T) {
			_, err := c.Shutdown(context.Background(), connect.NewRequest(req))
			wantErr(t, err, connect.CodeInvalidArgument)
		})
	}
	if n := len(shutdownAudits(e)); n != 0 || fs.calls() != 0 {
		t.Errorf("参数不合法时审计 %d 条、触发 %d 次，期望都是 0", n, fs.calls())
	}
	// 边界值有效：reason 256 字节、version 64 字节。
	ok := &kernelv1.ShutdownRequest{Reason: strings.Repeat("a", MaxHaltReasonBytes), UpdateToVersion: strings.Repeat("1", MaxUpdateVersionBytes), ArtifactSha256: goodSHA}
	if _, err := c.Shutdown(context.Background(), connect.NewRequest(ok)); err != nil {
		t.Errorf("边界值应有效: %v", err)
	}
}

// 远程端口复用的 NewServiceHandler 没有 ShutdownController：Shutdown 恒返回 PermissionDenied，不写审计、不停机，
// 即使前置层已经放行（纵深防御：角色表之外的第二道门）。
func TestNewServiceHandlerRefusesShutdown(t *testing.T) {
	r := newSvcRig(t)
	base := r.serve(t, nil)
	c := kernelv1connect.NewKernelServiceClient(httpClient(false, nil), base)
	_, err := c.Shutdown(context.Background(), connect.NewRequest(&kernelv1.ShutdownRequest{Reason: "远程"}))
	wantErr(t, err, connect.CodePermissionDenied)
	r.w.mu.Lock()
	defer r.w.mu.Unlock()
	if len(r.w.audits) != 0 {
		t.Errorf("被拒绝的 Shutdown 不得写审计: %+v", r.w.audits)
	}
}

// HandlerOptions（NewServiceHandler 的参数）没有 ShutdownController 字段：远程端口复用的入口无从注入停机能力；Options 有。
func TestHandlerOptionsHasNoShutdownField(t *testing.T) {
	ctlType := reflect.TypeFor[ShutdownController]()
	ht := reflect.TypeFor[HandlerOptions]()
	for i := range ht.NumField() {
		if f := ht.Field(i); f.Type == ctlType || strings.Contains(f.Name, "Shutdown") {
			t.Errorf("HandlerOptions.%s 不应存在", f.Name)
		}
	}
	found := false
	ot := reflect.TypeFor[Options]()
	for i := range ot.NumField() {
		found = found || ot.Field(i).Type == ctlType
	}
	if !found {
		t.Error("Options 应有 ShutdownController 字段")
	}
}

// 本机 Serve 没有注入控制器时也恒拒绝（nil 不是“允许停机但什么都不做”）。
func TestShutdownWithoutControllerIsDenied(t *testing.T) {
	e := newEnv(t, nil)
	_, err := e.client().Shutdown(context.Background(), connect.NewRequest(&kernelv1.ShutdownRequest{}))
	wantErr(t, err, connect.CodePermissionDenied)
	if len(shutdownAudits(e)) != 0 {
		t.Error("没有控制器时不得写审计")
	}
}
