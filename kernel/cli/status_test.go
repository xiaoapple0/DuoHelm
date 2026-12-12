package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

func TestStatusHuman(t *testing.T) {
	dir, fk := stateDir(t)
	r := exec(t, Env{}, "--data-dir", dir, "status")
	if r.err != nil || r.code != 0 || r.stderr != "" {
		t.Fatalf("status = %+v", r)
	}
	want := "内核版本：1.2.3\n" +
		"API 版本：1\n" +
		"已运行：1 天 2 小时 3 分 4 秒\n" +
		"急停：未急停\n" +
		"插件：共 3（active 2，off 1）\n" +
		"任务：3\n"
	if r.stdout != want {
		t.Errorf("status 输出:\n%s\n期望:\n%s", r.stdout, want)
	}
	fk.mu.Lock()
	defer fk.mu.Unlock()
	if len(fk.clients) != 1 || fk.clients[0] != "cli" {
		t.Errorf("客户端类型 = %q，期望固定为 cli", fk.clients)
	}
	if len(fk.auths) != 1 || fk.auths[0] != "Bearer "+testToken {
		t.Errorf("请求没有带状态文件里的 Token")
	}
}

func TestStatusHaltedIsConspicuous(t *testing.T) {
	dir, fk := stateDir(t)
	since := testNow.Add(-time.Hour)
	fk.status.Halt = &kernelv1.HaltState{Halted: true, SinceNs: since.UnixNano(), Reason: "市场异常", ByClient: "tui"}
	r := exec(t, Env{}, "status", "--data-dir", dir)
	if r.code != 0 {
		t.Fatalf("status = %+v", r)
	}
	for _, want := range []string{"!!! 已急停 !!!", "原因：市场异常", "发起方：tui", "自：" + since.Local().Format("2006-01-02 15:04:05 -07:00")} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("输出缺少 %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "未急停") {
		t.Errorf("已急停时不应出现“未急停”:\n%s", r.stdout)
	}
}

// --json：一个 protojson 文档（原字段名、零值也输出），可无损还原；--json 放在子命令前后都可以。
func TestStatusJSON(t *testing.T) {
	dir, fk := stateDir(t)
	fk.status.TaskCount = 0 // 零值字段也必须输出（EmitUnpopulated）
	for _, args := range [][]string{{"--data-dir", dir, "--json", "status"}, {"status", "--json", "--data-dir", dir}} {
		r := exec(t, Env{}, args...)
		if r.err != nil || r.stderr != "" {
			t.Fatalf("%q = %+v", args, r)
		}
		var raw map[string]any
		if err := json.Unmarshal([]byte(r.stdout), &raw); err != nil {
			t.Fatalf("输出不是单个 JSON 文档: %v\n%s", err, r.stdout)
		}
		for _, k := range []string{"kernel_version", "api_version", "started_at_ns", "halt", "plugins", "task_count"} {
			if _, ok := raw[k]; !ok {
				t.Errorf("JSON 缺少 proto 字段名 %q（UseProtoNames + EmitUnpopulated）:\n%s", k, r.stdout)
			}
		}
		var got kernelv1.GetStatusResponse
		if err := protojson.Unmarshal([]byte(r.stdout), &got); err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(&got, fk.status) {
			t.Errorf("还原的消息 = %v，期望 %v", &got, fk.status)
		}
		if !strings.HasSuffix(r.stdout, "}\n") || strings.Count(r.stdout, "\n{") != 0 {
			t.Errorf("应恰有一个以换行结尾的 JSON 文档:\n%q", r.stdout)
		}
	}
	// 输出是确定的（规整了 protojson 故意随机化的空白）。
	a := exec(t, Env{}, "--data-dir", dir, "--json", "status").stdout
	b := exec(t, Env{}, "--data-dir", dir, "--json", "status").stdout
	if a != b {
		t.Errorf("两次 --json 输出不一致:\n%s\n%s", a, b)
	}
}

// 无法连接内核：退出码 3，stdout 为空（--json 同样），一行可读原因，且不含 Token。
func TestStatusCannotConnect(t *testing.T) {
	type tc struct {
		name  string
		setup func(t *testing.T) string
		want  string
	}
	cases := []tc{
		{"内核未运行", func(t *testing.T) string { return t.TempDir() }, "内核未运行"},
		{"状态文件非法", func(t *testing.T) string {
			d := t.TempDir()
			if err := os.WriteFile(filepath.Join(d, apistate.FileName), []byte("not json"), 0o600); err != nil {
				t.Fatal(err)
			}
			return d
		}, "无效"},
		{"鉴权失败", func(t *testing.T) string {
			d, fk := stateDir(t)
			fk.statusErr = connect.NewError(connect.CodeUnauthenticated, errors.New("nope"))
			return d
		}, "Token 与运行中的内核不一致"},
		{"连接被拒绝（状态文件残留）", func(t *testing.T) string {
			d, fk := stateDir(t)
			fk.srv.Close()
			return d
		}, "残留"},
	}
	for _, c := range cases {
		for _, extra := range [][]string{nil, {"--json"}} {
			t.Run(c.name+strings.Join(extra, ""), func(t *testing.T) {
				dir := c.setup(t)
				r := exec(t, Env{}, append([]string{"--data-dir", dir, "status"}, extra...)...)
				if r.code != 3 {
					t.Fatalf("退出码 = %d，期望 3（%v）", r.code, r.err)
				}
				if r.stdout != "" {
					t.Errorf("stdout 应为空，实际 %q", r.stdout)
				}
				if !strings.Contains(r.err.Error(), c.want) {
					t.Errorf("错误信息 %q 应包含 %q", r.err, c.want)
				}
				if strings.Contains(r.err.Error(), "\n") {
					t.Errorf("原因应是一行: %q", r.err)
				}
			})
		}
	}
}

// 其他 RPC 错误是运行期错误（退出码 1），不是“无法连接”。
func TestStatusOtherRPCErrorIsRuntime(t *testing.T) {
	dir, fk := stateDir(t)
	fk.statusErr = connect.NewError(connect.CodeInternal, errors.New("磁盘坏了"))
	r := exec(t, Env{}, "--data-dir", dir, "status")
	if r.code != 1 || r.stdout != "" || !strings.Contains(r.err.Error(), "磁盘坏了") {
		t.Errorf("status = %+v", r)
	}
}

// 省略 --data-dir 时用与 daemon 相同的默认数据目录。
func TestStatusDefaultDataDir(t *testing.T) {
	testsandbox.New(t)
	def, err := apistate.DefaultDataDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(def, 0o700); err != nil {
		t.Fatal(err)
	}
	fk := startFakeKernel(t)
	writeState(t, def, fk.srv.Listener.Addr().String())
	if r := exec(t, Env{}, "status"); r.code != 0 {
		t.Fatalf("status = %+v", r)
	}
	// 默认目录里没有状态文件时是“未运行”。
	if err := os.Remove(apistate.Path(def)); err != nil {
		t.Fatal(err)
	}
	if r := exec(t, Env{}, "status"); r.code != 3 {
		t.Errorf("无状态文件时退出码 = %d，期望 3", r.code)
	}
}

func TestFormatUptime(t *testing.T) {
	cases := map[time.Duration]string{
		-time.Hour:                   "0 秒",
		0:                            "0 秒",
		59 * time.Second:             "59 秒",
		61 * time.Second:             "1 分 1 秒",
		time.Hour:                    "1 小时 0 分 0 秒",
		48*time.Hour + 5*time.Second: "2 天 0 小时 0 分 5 秒",
		26*time.Hour + 3*time.Minute + 4*time.Second: "1 天 2 小时 3 分 4 秒",
	}
	for d, want := range cases {
		if got := formatUptime(d); got != want {
			t.Errorf("formatUptime(%v) = %q，期望 %q", d, got, want)
		}
	}
}

func TestFormatPluginCounts(t *testing.T) {
	if got := formatPluginCounts(nil); got != "共 0" {
		t.Errorf("nil = %q", got)
	}
	got := formatPluginCounts(&kernelv1.PluginCounts{Off: 1, Active: 2, Failed: 3, Incompatible: 4, Starting: 5, Paused: 6})
	want := "共 21（active 2，starting 5，paused 6，off 1，failed 3，incompatible 4）"
	if got != want {
		t.Errorf("= %q，期望 %q", got, want)
	}
}
