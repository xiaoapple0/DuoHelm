package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// cmdResult 是一次外部命令调用的结果。Err 非 nil 表示没能得到退出码（无法启动或超时），此时 Code 为 -1。
type cmdResult struct {
	Stdout, Stderr string
	Code           int
	Dur            time.Duration
	Err            error
}

// ok 报告命令是否正常运行并以 0 退出。
func (r cmdResult) ok() bool { return r.Err == nil && r.Code == 0 }

// text 返回 stdout 与 stderr 的拼接，诊断用。
func (r cmdResult) text() string {
	return tail(strings.TrimSpace(r.Stdout)+"\n"+strings.TrimSpace(r.Stderr), 600)
}

const waitDelay = 2 * time.Second

// runCmd 运行 name（超时 timeout，stdin 为 nil 时是空设备），env 为 nil 时继承当前环境。dir 非空时作为工作目录。
// 超时会杀掉直接子进程并返回 Err；非零退出码不是 Err，由调用方按 Code 判断。
func runCmd(ctx context.Context, timeout time.Duration, env []string, dir string, stdin io.Reader, name string, args ...string) cmdResult {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.Dir = dir
	cmd.Stdin = stdin
	cmd.WaitDelay = waitDelay
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	start := time.Now()
	err := cmd.Run()
	res := cmdResult{Stdout: so.String(), Stderr: se.String(), Dur: time.Since(start)}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee) && ctx.Err() == nil:
		res.Code = ee.ExitCode()
	case ctx.Err() != nil:
		res.Code, res.Err = -1, fmt.Errorf("%s 超过 %s 未结束，已终止: %w", filepath.Base(name), timeout, ctx.Err())
	default:
		res.Code, res.Err = -1, err
	}
	return res
}

// tail 返回 s 的最后 n 个字节（丢弃被截断的残缺 UTF-8 前缀），用于把过长的输出截短写进报告。
func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + strings.ToValidUTF8(s[len(s)-n:], "")
}

// sandbox 是被测进程共用的隔离环境：HOME、临时目录与 XDG 目录都指向工作目录，PATH 只含系统目录，
// 剔除宿主机上的 UV_* / PIP_* / PYTHON* / VIRTUAL_ENV（宿主机的 Python 与 uv 配置不得影响结果）。
type sandbox struct {
	home string
	tmp  string
}

func newSandbox(work string) (*sandbox, error) {
	s := &sandbox{home: filepath.Join(work, "home"), tmp: filepath.Join(work, "tmp")}
	for _, d := range []string{s.home, s.tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// systemPath 返回沙箱 PATH：只含操作系统自带的最小目录，不含任何用户安装的 Python。
func systemPath() []string {
	if runtime.GOOS == "windows" {
		root := os.Getenv("SystemRoot")
		if root == "" {
			root = `C:\Windows`
		}
		return []string{filepath.Join(root, "System32"), root}
	}
	return []string{"/usr/bin", "/bin"}
}

// env 返回沙箱环境变量。extra 追加在最后（同名覆盖）。
func (s *sandbox) env(extra ...string) []string {
	drop := func(k string) bool {
		u := strings.ToUpper(k)
		switch {
		case strings.HasPrefix(u, "UV_"), strings.HasPrefix(u, "PIP_"), strings.HasPrefix(u, "PYTHON"), strings.HasPrefix(u, "DUOHELM_"), strings.HasPrefix(u, "XDG_"):
			return true
		}
		switch u {
		case "VIRTUAL_ENV", "CONDA_PREFIX", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "TMP", "TEMP", "TMPDIR", "PATH", "HOMEDRIVE", "HOMEPATH":
			return true
		}
		return false
	}
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "" || drop(k) {
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"PATH="+strings.Join(systemPath(), string(os.PathListSeparator)),
		"HOME="+s.home, "USERPROFILE="+s.home, "APPDATA="+filepath.Join(s.home, "AppData", "Roaming"), "LOCALAPPDATA="+filepath.Join(s.home, "AppData", "Local"),
		"TMPDIR="+s.tmp, "TMP="+s.tmp, "TEMP="+s.tmp,
		"XDG_CONFIG_HOME="+filepath.Join(s.home, ".config"), "XDG_DATA_HOME="+filepath.Join(s.home, ".local", "share"), "XDG_CACHE_HOME="+filepath.Join(s.home, ".cache"),
	)
	return append(out, extra...)
}

// noNetwork 是追加在环境末尾的“断网”设置：所有代理变量指向本机一个没有服务的端口，回环地址直连。
// 任何走代理的出站请求（uv 访问 PyPI、下载 Python 等）都会立刻失败，而被测进程之间的回环通信不受影响。
// 它不是网络隔离（直连的出站不受影响），只是让“其实偷偷联网了”的行为在这里暴露为失败。
var noNetwork = []string{
	"HTTP_PROXY=http://127.0.0.1:9", "HTTPS_PROXY=http://127.0.0.1:9", "ALL_PROXY=http://127.0.0.1:9",
	"http_proxy=http://127.0.0.1:9", "https_proxy=http://127.0.0.1:9", "all_proxy=http://127.0.0.1:9",
	"NO_PROXY=127.0.0.1,localhost,::1", "no_proxy=127.0.0.1,localhost,::1",
}

// pythonOnPath 在 PATH 目录里查找系统 Python（python3、python，Windows 另含 py 启动器），返回找到的全部路径。
func pythonOnPath(dirs []string) []string {
	names := []string{"python3", "python", "py"}
	var found []string
	for _, d := range dirs {
		for _, n := range names {
			cands := []string{filepath.Join(d, n)}
			if runtime.GOOS == "windows" {
				cands = []string{filepath.Join(d, n+".exe")}
			}
			for _, c := range cands {
				if st, err := os.Stat(c); err == nil && st.Mode().IsRegular() {
					found = append(found, c)
				}
			}
		}
	}
	return found
}

// makePrivateDir 新建仅当前用户可访问的目录。POSIX 上 0700 足够；Windows 上新目录继承父目录的 ACL，内核会因 ACL 过宽拒绝使用
// （数据目录与会话目录），所以去掉继承并只授予当前用户与 SYSTEM——这是内核对数据目录的要求，不是探针放宽。
func makePrivateDir(ctx context.Context, p string) error {
	if err := os.MkdirAll(p, 0o700); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		return os.Chmod(p, 0o700)
	}
	user := os.Getenv("USERNAME")
	if user == "" {
		return errors.New("无法确定当前用户（USERNAME 为空），不能收紧目录 ACL")
	}
	r := runCmd(ctx, 20*time.Second, nil, "", nil, "icacls", p, "/inheritance:r", "/grant:r", user+":(OI)(CI)F", "/grant:r", "*S-1-5-18:(OI)(CI)F")
	if !r.ok() {
		return fmt.Errorf("收紧目录 ACL 失败（退出码 %d，%v）：%s", r.Code, r.Err, r.text())
	}
	return nil
}

// setTreeWritable 递归设置目录树是否可写（只在 POSIX 上有意义；Windows 返回 false 表示没有做）。
// 把安装目录里的插件、wheels 与 Python 设成只读，用来证明环境准备不往安装目录写东西。
func setTreeWritable(root string, writable bool) (bool, error) {
	if runtime.GOOS == "windows" {
		return false, nil
	}
	return true, filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		m := st.Mode().Perm()
		if writable {
			m |= 0o200
		} else {
			m &^= 0o222
		}
		return os.Chmod(p, m)
	})
}
