package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// daemonHost 是 [host] 的真实实现：在同一个数据目录上反复拉起 / 停掉真实的 duohelm daemon，模拟“重启”。
type daemonHost struct {
	ctx      context.Context
	bin      string
	dir      string // 本次第二阶段的工作目录；数据目录、口令文件与各次启动的日志都在其下
	env      []string
	dataDir  string
	passFile string

	cur     *daemon
	boots   int
	logPath string // 最近一次启动的日志（停机之后仍可读，泄露扫描用）
}

func newDaemonHost(ctx context.Context, bin, dir string, env []string) (*daemonHost, error) {
	for _, d := range []string{dir, filepath.Join(dir, "secrets")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	return &daemonHost{
		ctx: ctx, bin: bin, dir: dir, env: env,
		dataDir:  filepath.Join(dir, "data"),
		passFile: filepath.Join(dir, "secrets", "passphrase"),
	}, nil
}

// restrictToOwner 让口令文件只有当前用户（与 SYSTEM）可访问。POSIX 上 0600 已经足够；Windows 上新文件继承父目录的 ACL，
// 内核（secrets.checkPrivateFile）会因 ACL 过宽拒绝读取，所以要先去掉继承并只授予当前用户。这是内核对口令文件的要求，不是探针放宽。
func restrictToOwner(ctx context.Context, path string) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	user := os.Getenv("USERNAME")
	if user == "" {
		return errors.New("无法确定当前用户（USERNAME 为空），不能收紧口令文件的 ACL")
	}
	r := runCmd(ctx, 20*time.Second, nil, nil, "icacls", path, "/inheritance:r", "/grant:r", user+":F", "/grant:r", "*S-1-5-18:F")
	if r.Err != nil || r.Code != 0 {
		return fmt.Errorf("收紧口令文件 ACL 失败（退出码 %d，%v）：%s", r.Code, r.Err, tail(r.Stdout+r.Stderr, 200))
	}
	return nil
}

func (h *daemonHost) secretsArgs(mode bootMode, passFile string) []string {
	args := []string{"--secrets-backend", "file"}
	if mode == modeDeferred {
		return append(args, "--secrets-deferred-unlock")
	}
	return append(args, "--secrets-passphrase-file", passFile)
}

func (h *daemonHost) Boot(mode bootMode, pass string) (control, time.Duration, error) {
	if h.cur != nil {
		return nil, 0, errors.New("上一次启动的 daemon 还没有停掉")
	}
	if mode == modeCredential {
		// 口令文件只放在探针的沙箱目录：0600（POSIX）。systemd 的 $CREDENTIALS_DIRECTORY 文件同样只有服务用户可读。
		if err := os.WriteFile(h.passFile, []byte(pass), 0o600); err != nil {
			return nil, 0, fmt.Errorf("写口令文件：%w", err)
		}
		if err := restrictToOwner(h.ctx, h.passFile); err != nil {
			return nil, 0, err
		}
	}
	h.boots++
	t0 := time.Now()
	d, dataDir, err := startDaemonWith(h.bin, h.dir, h.env, h.secretsArgs(mode, h.passFile), fmt.Sprintf("daemon-%d-%s.log", h.boots, mode))
	if err != nil {
		return nil, 0, err
	}
	h.cur, h.logPath = d, d.logPath
	cli := cliRunner(h.ctx, h.bin, dataDir, h.env, cmdTimeout)
	if err := d.waitReady(h.ctx, daemonReadyWait, func() bool {
		r := cli("status")
		return r.Err == nil && r.Code == 0
	}); err != nil {
		d.kill()
		h.cur = nil
		return nil, 0, err
	}
	return cliControl{run: cli}, time.Since(t0), nil
}

func (h *daemonHost) Stop() error {
	d := h.cur
	if d == nil {
		return nil
	}
	h.cur = nil
	code, err := d.stop(daemonStopWait)
	switch {
	case errors.Is(err, errNoSigterm): // Windows：只能强杀，已知限制
		return nil
	case err != nil:
		return err
	case code != 0:
		return fmt.Errorf("SIGTERM 后退出码 %d；日志：%s", code, d.logTail(400))
	}
	return nil
}

func (h *daemonHost) SecretsFileExists() bool {
	st, err := os.Stat(filepath.Join(h.dataDir, "secrets.enc"))
	return err == nil && st.Mode().IsRegular()
}

func (h *daemonHost) Log() string {
	b, err := os.ReadFile(h.logPath)
	if err != nil {
		return ""
	}
	return string(b)
}

// runDaemonOnce 带给定的密钥库参数运行一次 daemon：期望它在校验阶段就退出。超时说明它竟然启动成功了，此时按“启动成功”报告。
func (h *daemonHost) runDaemonOnce(secretsArgs ...string) (int, string, error) {
	args := append([]string{"daemon", "--plugins-dir", filepath.Join(h.dir, "plugins"), "--runtime-dir", filepath.Join(h.dir, "run"), "--data-dir", h.dataDir}, secretsArgs...)
	r := runCmd(h.ctx, 15*time.Second, h.env, nil, h.bin, args...)
	if r.Err != nil {
		return 0, "", fmt.Errorf("daemon 没有在 15 秒内因参数 / 凭据错误退出（%v）", r.Err)
	}
	return r.Code, r.Stdout + r.Stderr, nil
}

func (h *daemonHost) BothFlags() (int, string, error) {
	return h.runDaemonOnce("--secrets-backend", "file", "--secrets-deferred-unlock", "--secrets-passphrase-file", h.passFile)
}

func (h *daemonHost) MissingCredential() (int, string, error) {
	return h.runDaemonOnce("--secrets-backend", "file", "--secrets-passphrase-file", filepath.Join(h.dir, "secrets", "no-such-credential"))
}
