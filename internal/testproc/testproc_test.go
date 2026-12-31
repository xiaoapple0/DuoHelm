package testproc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 辅助进程：测试二进制按环境变量重入，扮演父进程与子进程。
const (
	envRole = "TESTPROC_HELPER_ROLE" // parent | sleeper | fail

	// secretArg 只出现在子进程的命令行里：用来当识别标记，同时断言它不出现在任何输出里。
	secretArg = "testproc-secret-argument-7f3a"

	// helperLife 是辅助进程的自毁时限：测试异常中断时也不会长期遗留。
	helperLife = time.Minute
)

func helperCmd(role string, args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestHelperProcess$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), envRole+"="+role)
	return cmd
}

// TestHelperProcess 不是真正的测试：环境变量里没有角色时立即返回。
func TestHelperProcess(t *testing.T) {
	switch os.Getenv(envRole) {
	case "fail": // 模拟失败的查询命令：stdout 带命令行，原因写在 stderr
		fmt.Println(secretArg)
		fmt.Fprintln(os.Stderr, "query failed: access denied"+strings.Repeat("x", 3*stderrLimit))
		os.Exit(1)
	case "sleeper":
		time.Sleep(helperLife)
		os.Exit(0)
	case "parent": // 拉起子进程、报告它的 PID，stdin 关闭后退出，把子进程留下
		child := helperCmd("sleeper", secretArg)
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(child.Process.Pid)
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
}

func at(sec int) time.Time { return time.Unix(int64(1000+sec), 0) }

func proc(pid, ppid, start int) Info { return Info{PID: pid, PPID: ppid, Start: at(start)} }

func TestDescendants(t *testing.T) {
	noStart := func(pid, ppid int) Info { return Info{PID: pid, PPID: ppid} }
	cases := []struct {
		name       string
		table      []Info
		checkStart bool
		want       []int // 按 PID 排序
		wantErr    bool
	}{
		{name: "多级进程树", checkStart: true,
			table: []Info{proc(1, 0, 0), proc(10, 1, 10), proc(11, 10, 11), proc(12, 10, 12), proc(13, 11, 13), proc(20, 1, 20)},
			want:  []int{11, 12, 13}},
		// 30 早于根进程启动：它记录的父 PID 10 属于一个已退出的旧进程
		{name: "父 PID 被复用", checkStart: true,
			table: []Info{proc(10, 1, 10), proc(11, 10, 11), proc(30, 10, 5), proc(31, 30, 6), proc(32, 30, 40)},
			want:  []int{11}},
		{name: "复用发生在中间层", checkStart: true,
			table: []Info{proc(10, 1, 10), proc(11, 10, 20), proc(12, 11, 15), proc(13, 12, 25), proc(14, 11, 21)},
			want:  []int{11, 14}},
		{name: "启动时间相同算后代", checkStart: true,
			table: []Info{proc(10, 1, 10), proc(11, 10, 10), proc(12, 11, 10)},
			want:  []int{11, 12}},
		{name: "根进程缺少启动时间", checkStart: true, table: []Info{noStart(10, 1), proc(11, 10, 11)}, wantErr: true},
		{name: "候选后代缺少启动时间", checkStart: true, table: []Info{proc(10, 1, 10), proc(11, 10, 11), noStart(12, 11)}, wantErr: true},
		{name: "树外进程缺少启动时间不影响", checkStart: true,
			table: []Info{noStart(1, 0), proc(10, 1, 10), proc(11, 10, 11), noStart(20, 1)},
			want:  []int{11}},
		{name: "根进程不在表中", checkStart: true, table: []Info{proc(11, 10, 11)}, wantErr: true},
		{name: "父子关系成环", checkStart: false,
			table: []Info{noStart(10, 12), noStart(11, 10), noStart(12, 11), noStart(13, 13)},
			want:  []int{11, 12}},
		{name: "不按时间过滤", checkStart: false,
			table: []Info{noStart(10, 1), proc(30, 10, 5), noStart(31, 30)},
			want:  []int{30, 31}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Descendants(c.table, 10, c.checkStart)
			if c.wantErr {
				if err == nil {
					t.Fatalf("应返回错误，实际 %v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var pids []int
			for _, p := range got {
				pids = append(pids, p.PID)
			}
			slices.Sort(pids)
			if !slices.Equal(pids, c.want) {
				t.Errorf("后代 = %v，期望 %v", pids, c.want)
			}
		})
	}
}

// 查询命令失败时错误里要有 stderr（截断后），不能有 stdout。
func TestQueryErrorCarriesStderr(t *testing.T) {
	_, cmdErr := helperCmd("fail").Output()
	err := queryError(context.DeadlineExceeded, cmdErr)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应保留原始错误：%v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "query failed: access denied") {
		t.Errorf("缺少 stderr：%s", msg)
	}
	if strings.Contains(msg, secretArg) {
		t.Errorf("带出了 stdout：%s", msg)
	}
	if len(msg) > stderrLimit+200 {
		t.Errorf("stderr 没有截断：%d 字节", len(msg))
	}
}

func TestParseWindowsTable(t *testing.T) {
	out := "\uFEFF0 0 0 0 System Idle Process\r\n\r\n  42 7 116444736010000000 1 My  Tool.exe  \r\n\n"
	got, err := parseWindowsTable(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []Info{
		{Name: "System Idle Process"},
		{PID: 42, PPID: 7, Name: "My  Tool.exe", Start: time.Unix(1, 0).UTC(), Marked: true},
	}
	if !slices.Equal(got, want) {
		t.Errorf("解析结果 = %+v，期望 %+v", got, want)
	}
	for name, bad := range map[string]string{
		"缺列":      "1 0 0 0 a\n42 7 0 0\n",
		"非数字 PID": "abc 7 0 0 a.exe\n",
		"非法启动时间":  "42 7 x 0 a.exe\n",
		"非法标记":    "42 7 0 yes a.exe\n",
		"空输出":     " \r\n\n",
	} {
		if _, err := parseWindowsTable(bad); err == nil {
			t.Errorf("%s：应返回错误", name)
		}
	}
}

func TestParsePosixTable(t *testing.T) {
	out := "    1     0 Ss   Thu Dec  3 01:02:03 2026 /sbin/init\n\n" +
		"   42     1 S    Thu Dec 31 12:00:00 2026 /Applications/My App.app/Contents/MacOS/My Tool --key " + secretArg + "\n" +
		"   43    42 Z+   Thu Dec 31 12:00:01 2026 [defunct] <defunct>\n" +
		"   44    42 S    Thu Dec 31 12:00:02 2026\n"
	got, err := parsePosixTable(out, secretArg)
	if err != nil {
		t.Fatal(err)
	}
	start := func(month time.Month, day, hour, min, sec int) time.Time {
		return time.Date(2026, month, day, hour, min, sec, 0, time.Local)
	}
	want := []Info{
		{PID: 1, Start: start(time.December, 3, 1, 2, 3)},
		{PID: 42, PPID: 1, Start: start(time.December, 31, 12, 0, 0), Marked: true},
		{PID: 44, PPID: 42, Start: start(time.December, 31, 12, 0, 2)},
	}
	if !slices.Equal(got, want) {
		t.Errorf("解析结果 = %+v，期望 %+v", got, want)
	}
	if unmarked, err := parsePosixTable(out, ""); err != nil || slices.ContainsFunc(unmarked, func(i Info) bool { return i.Marked }) {
		t.Errorf("没有标记时不应命中任何进程：%+v %v", unmarked, err)
	}
	for name, bad := range map[string]string{
		"缺列":      "42 1 S Thu Dec 31 12:00:00\n",
		"非数字 PID": "x 1 S Thu Dec 31 12:00:00 2026 a\n",
		"非法启动时间":  "42 1 S a b c d e " + secretArg + "\n",
		"空输出":     "\n",
	} {
		_, err := parsePosixTable(bad, "")
		if err == nil {
			t.Errorf("%s：应返回错误", name)
		} else if strings.Contains(err.Error(), secretArg) {
			t.Errorf("%s：错误信息不得带进程表原文（可能含命令行）：%v", name, err)
		}
	}
}

func TestParsePosixNames(t *testing.T) {
	got, err := parsePosixNames("    1 systemd\n\n   42 My Tool Helper\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1] != "systemd" || got[42] != "My Tool Helper" {
		t.Errorf("进程名 = %v", got)
	}
	for name, bad := range map[string]string{"缺列": "42\n", "非数字 PID": "x sh\n", "空输出": ""} {
		if _, err := parsePosixNames(bad); err == nil {
			t.Errorf("%s：应返回错误", name)
		}
	}
}

func TestCaptureRereadsStaleSnapshots(t *testing.T) {
	table := []Info{proc(10, 1, 10), proc(11, 10, 11), proc(12, 10, 12)}
	reads := 0
	read := func() ([]Info, error) { reads++; return table, nil }
	// failing 让 PID 12 的登记在前 times 次失败，并记下成功打开过的引用。
	var opened []*Ref
	failing := func(times int, err error) func(Info) (*Ref, error) {
		reads, opened = 0, nil
		return func(i Info) (*Ref, error) {
			if i.PID == 12 && times > 0 {
				times--
				return nil, err
			}
			r := &Ref{info: i}
			opened = append(opened, r)
			return r, nil
		}
	}

	for _, stale := range []error{ErrGone, errStale} {
		refs, err := capture(10, true, read, failing(1, stale))
		if err != nil || len(refs) != 2 || reads != 2 {
			t.Fatalf("%v 一次：refs=%v err=%v 读取 %d 次，期望重读后登记两个", stale, refs, err, reads)
		}
		if !opened[0].closed || refs[0].closed || refs[1].closed {
			t.Errorf("%v：作废那一轮的引用应关闭，返回的引用应保持打开", stale)
		}
	}

	refs, err := capture(10, true, read, failing(captureRounds, errStale))
	if !errors.Is(err, errStale) || refs != nil || reads != captureRounds {
		t.Fatalf("一直对不上：refs=%v err=%v 读取 %d 次", refs, err, reads)
	}
	if slices.ContainsFunc(opened, func(r *Ref) bool { return !r.closed }) {
		t.Error("一直对不上时不得泄漏引用")
	}

	denied := errors.New("拒绝访问")
	refs, err = capture(10, true, read, failing(1, denied))
	if !errors.Is(err, denied) || refs != nil || reads != 1 || !opened[0].closed {
		t.Fatalf("其他错误应直接返回并关闭引用：refs=%v err=%v 读取 %d 次", refs, err, reads)
	}
}

func TestRefLifecycle(t *testing.T) {
	testsandbox.New(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := helperCmd("sleeper")
	before := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	pid := cmd.Process.Pid

	ref, err := Open(pid)
	if err != nil {
		t.Fatalf("Open(%d): %v", pid, err)
	}
	t.Cleanup(ref.Close)
	info := ref.Info()
	// Linux 的进程名最长 15 字符，所以按前缀比较
	if info.PID != pid || info.PPID != os.Getpid() || info.Name == "" || !strings.HasPrefix(filepath.Base(exe), info.Name) {
		t.Errorf("Open 得到 %s，期望 pid=%d ppid=%d 进程名 %s", info, pid, os.Getpid(), filepath.Base(exe))
	}
	if d := info.Start.Sub(before); d < -time.Minute || d > time.Minute {
		t.Errorf("启动时间 %v 与实际 %v 相差过大", info.Start, before)
	}
	for _, part := range []string{
		"pid=" + strconv.Itoa(pid) + " ", "ppid=" + strconv.Itoa(os.Getpid()) + " ",
		"name=" + strconv.Quote(info.Name), "start=" + info.Start.UTC().Format(time.RFC3339Nano),
	} {
		if !strings.Contains(ref.String(), part) {
			t.Errorf("String() = %q，缺少 %q", ref, part)
		}
	}
	if !ref.Alive() {
		t.Fatal("进程运行中，Alive 应为真")
	}

	ref.Kill()
	if left := WaitGone([]*Ref{ref}, 10*time.Second); len(left) != 0 {
		t.Fatalf("Kill 后进程仍存活：%v", left)
	}
	ref.Kill() // 无副作用
	if ref.Alive() {
		t.Error("进程已退出，Alive 应为假")
	}
	// 还没 Wait：Windows 上 os/exec 与 ref 都持有句柄，POSIX 上它是僵尸；都应视为已退出
	if _, err := Open(pid); !errors.Is(err, ErrGone) {
		t.Errorf("回收前 Open 已退出的进程：err = %v，期望 ErrGone", err)
	}
	_ = cmd.Wait()
	waited = true
	if _, err := Open(pid); !errors.Is(err, ErrGone) {
		t.Errorf("回收后 Open 已退出的进程：err = %v，期望 ErrGone", err)
	}
	ref.Kill()
	if ref.Alive() {
		t.Error("回收后 Alive 应为假")
	}

	if _, err := Open(0); err == nil || errors.Is(err, ErrGone) {
		t.Errorf("Open(0) 应被拒绝且不当作已退出：%v", err)
	}
}

// fakeTB 记录 Errorf，用来验证“残留会被报出来”。
type fakeTB struct{ errors []string }

func (f *fakeTB) Helper() {}
func (f *fakeTB) Errorf(format string, args ...any) {
	f.errors = append(f.errors, fmt.Sprintf(format, args...))
}

func TestRequireGoneReportsRealSurvivor(t *testing.T) {
	testsandbox.New(t)
	parent := helperCmd("parent")
	stdin, err := parent.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		_ = stdin.Close()
		if !waited {
			_ = parent.Process.Kill()
			_ = parent.Wait()
		}
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("读取子进程 PID: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("子进程 PID %q: %v", line, err)
	}
	guard, err := Open(childPID) // 下面任何一步失败时也能收掉子进程
	if err != nil {
		t.Fatalf("Open 子进程: %v", err)
	}
	t.Cleanup(func() {
		guard.Kill()
		if left := WaitGone([]*Ref{guard}, 10*time.Second); len(left) != 0 {
			t.Errorf("子进程没有退出：%v", left)
		}
		guard.Close()
	})

	refs, err := Capture(parent.Process.Pid, secretArg)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	t.Cleanup(func() {
		for _, r := range refs {
			r.Kill()
			r.Close()
		}
	})
	i := slices.IndexFunc(refs, func(r *Ref) bool { return r.Info().PID == childPID })
	if i < 0 {
		t.Fatalf("后代里没有子进程 %d：%v", childPID, refs)
	}
	child := refs[i]
	if !child.Info().Marked {
		t.Errorf("子进程命令行含标记，应命中：%s", child)
	}

	_ = stdin.Close()
	if err := parent.Wait(); err != nil {
		t.Fatalf("父进程: %v", err)
	}
	waited = true

	fake := &fakeTB{}
	RequireGone(fake, []*Ref{child}, 200*time.Millisecond, func() string { return "现场日志" })
	out := strings.Join(fake.errors, "\n")
	if len(fake.errors) == 0 {
		t.Fatal("子进程仍在运行，RequireGone 应报错")
	}
	for _, part := range []string{
		"pid=" + strconv.Itoa(childPID) + " ", "ppid=" + strconv.Itoa(parent.Process.Pid) + " ",
		"name=" + strconv.Quote(child.Info().Name), "start=" + child.Info().Start.UTC().Format(time.RFC3339Nano), "现场日志",
	} {
		if !strings.Contains(out, part) {
			t.Errorf("报告缺少 %q：\n%s", part, out)
		}
	}
	if child.Info().Name == "" || strings.Contains(out, secretArg) {
		t.Errorf("报告应含进程名且不含命令行：\n%s", out)
	}

	child.Kill()
	if left := WaitGone([]*Ref{child}, 10*time.Second); len(left) != 0 {
		t.Fatalf("经引用终止后仍存活：%v", left)
	}
	quiet := &fakeTB{}
	RequireGone(quiet, []*Ref{child}, time.Second, func() string { return "现场日志" })
	if len(quiet.errors) != 0 {
		t.Errorf("没有残留时不应报任何内容：%v", quiet.errors)
	}
}
