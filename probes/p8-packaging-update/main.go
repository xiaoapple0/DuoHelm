// Command p8-packaging-update 是探针 P8：打包与自动更新实测验证（Issue #87 P8.4a）。
//
// 它回答：真实的发布产物（packaging/build.mjs 产出的无桌面压缩包）在没有预装 Python 的干净环境里，能否做到
//  1. 安装后用随附 uv 与内置 Python 离线（以及常规模式）建出 sim-echo 的 .venv，并由 duohelm daemon 启动到 active，安装目录保持只读；
//  2. 产物里绝对没有 probes/；
//  3. 自研更新器拒绝篡改包体、篡改清单与签名、降级、过期与未受信任的更新源，且旧版本完好无损；
//  4. 在 daemon 运行中应用合法签名的新版本：旧 daemon 经 Shutdown 有序退出并写 kernel.shutdown 审计，二进制被替换，新版本生效，审计链完整；
//  5. 代码签名 / 公证 / GPG 仓库的前置凭证与流程核对清单（没有真实凭证时如实标注 NOT RUN）。
//
// 探针是一个驱动程序：接收两份已构建好的产物压缩包（旧版本与新版本），自己解压安装、自己充当“发布方”签名，
// 只通过命令行与被测的 duohelm 与随附 uv 打交道，不 import 根模块。手动运行，不进入默认 CI 与发布物，不使用任何真实凭证，
// 全程只连本机回环（且只用来证明未受信任的更新源被拒绝），数据目录、环境与镜像目录都在临时工作目录里。
// 运行方法、通过标准与实测结论见 README.md。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func say(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

var semverRe = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// parseVer 解析 X.Y.Z（探针只用不带预发布与构建元数据的版本）。
func parseVer(s string) ([3]int, error) {
	m := semverRe.FindStringSubmatch(s)
	if m == nil {
		return [3]int{}, fmt.Errorf("版本号 %q 必须是 X.Y.Z（无前导零、无预发布与构建元数据）", s)
	}
	var v [3]int
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return v, err
		}
		v[i] = n
	}
	return v, nil
}

func verLess(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// config 是一次运行的全部输入。
type config struct {
	OldPkg, NewPkg string // 两份产物压缩包（.tar.gz 或 .zip）
	OldVer, NewVer string
	UVVersion      string // 期望的随附 uv 版本（空表示只记录不判定）
	WorkDir        string
	Strict         bool // 要求干净环境：在 PATH 上找到系统 Python 即 FAIL（Linux 容器用）
	Out            io.Writer
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("p8-packaging-update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	oldPkg := fs.String("package", "", "旧版本产物压缩包（.tar.gz 或 .zip，packaging/build.mjs --product cli --format archive 的产物，必填）")
	newPkg := fs.String("new-package", "", "新版本产物压缩包（同一产品、同一平台，版本更高，必填）")
	oldVer := fs.String("version", "", "旧版本号 X.Y.Z（必填，必须与产物里 duohelm --version 一致）")
	newVer := fs.String("new-version", "", "新版本号 X.Y.Z（必填，必须高于 -version）")
	uvVer := fs.String("uv-version", "", "期望的随附 uv 版本（如 0.13.9，取自 Taskfile.yml 的 UV_VERSION；空则只记录不判定）")
	workDir := fs.String("work-dir", "", "工作目录（默认新建临时目录，结束后删除；给定时保留，必须不存在或为空）")
	summary := fs.String("summary", "", "把 Markdown 结果追加写到该文件（可选）")
	strict := fs.Bool("strict", false, "要求干净环境：宿主 PATH 或沙箱 PATH 上找到系统 Python 即 FAIL（Linux 容器里使用）")
	timeout := fs.Duration("timeout", 40*time.Minute, "整次运行的总时限")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		say(stderr, "多余的参数：%v\n", fs.Args())
		return 2
	}
	for _, p := range []struct{ flag, val string }{{"-package", *oldPkg}, {"-new-package", *newPkg}, {"-version", *oldVer}, {"-new-version", *newVer}} {
		if p.val == "" {
			say(stderr, "必须指定 %s\n", p.flag)
			return 2
		}
	}
	ov, err := parseVer(*oldVer)
	if err != nil {
		say(stderr, "-version：%v\n", err)
		return 2
	}
	nv, err := parseVer(*newVer)
	if err != nil {
		say(stderr, "-new-version：%v\n", err)
		return 2
	}
	if !verLess(ov, nv) {
		say(stderr, "-new-version %s 必须高于 -version %s\n", *newVer, *oldVer)
		return 2
	}
	var absPkgs [2]string
	for i, p := range []string{*oldPkg, *newPkg} {
		abs, err := filepath.Abs(p)
		if err != nil {
			say(stderr, "%v\n", err)
			return 2
		}
		if st, err := os.Stat(abs); err != nil || !st.Mode().IsRegular() {
			say(stderr, "%q 不是可读取的普通文件：%v\n", abs, err)
			return 2
		}
		if _, err := artifactFormat(abs); err != nil {
			say(stderr, "%v\n", err)
			return 2
		}
		absPkgs[i] = abs
	}
	if absPkgs[0] == absPkgs[1] {
		say(stderr, "-package 与 -new-package 不能是同一个文件\n")
		return 2
	}

	work := *workDir
	if work == "" {
		work, err = os.MkdirTemp("", "p8-probe-")
		if err != nil {
			say(stderr, "创建临时目录失败：%v\n", err)
			return 2
		}
		defer func() { _, _ = setTreeWritable(work, true); _ = os.RemoveAll(work) }()
	} else {
		if ents, err := os.ReadDir(work); err == nil && len(ents) > 0 {
			say(stderr, "-work-dir %q 必须不存在或为空目录\n", work)
			return 2
		}
		if err := os.MkdirAll(work, 0o700); err != nil {
			say(stderr, "创建工作目录失败：%v\n", err)
			return 2
		}
	}
	if work, err = filepath.Abs(work); err != nil {
		say(stderr, "-work-dir：%v\n", err)
		return 2
	}
	// 目录此时已存在：解析符号链接（macOS 的 /var、/tmp 都是链接），因为内置 Python 报告的 sys.base_prefix 是解析后的真实路径。
	if r, rerr := filepath.EvalSymlinks(work); rerr == nil {
		work = r
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	cfg := config{OldPkg: absPkgs[0], NewPkg: absPkgs[1], OldVer: *oldVer, NewVer: *newVer, UVVersion: *uvVer, WorkDir: work, Strict: *strict, Out: stderr}
	rep := &report{progress: stdout}
	runAll(ctx, cfg, rep)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		rep.add("run.timeout", "整次运行在总时限内完成", fail, fmt.Sprintf("超过 %s", *timeout))
	}

	say(stdout, "\n")
	rep.writeTable(stdout)
	if *summary != "" {
		if err := appendSummary(*summary, rep, "探针 P8（打包与更新，"+runtime.GOOS+"/"+runtime.GOARCH+"）"); err != nil {
			say(stderr, "写 -summary 失败：%v\n", err)
			return 1
		}
	}
	if n := len(rep.failed()); n > 0 {
		say(stderr, "探针 P8 不通过：%d 项 FAIL\n", n)
		return 1
	}
	return 0
}

// runAll 依次执行四个阶段。安装失败时后续依赖安装的阶段记为 SKIP（未运行不等于通过，且不会让整个探针静默通过：安装本身的 FAIL 会让退出码为 1）。
func runAll(ctx context.Context, cfg config, rep *report) {
	p := &probe{cfg: cfg, rep: rep}
	rep.addEnv("平台", runtime.GOOS+"/"+runtime.GOARCH)
	rep.addEnv("旧版本产物", filepath.Base(cfg.OldPkg)+" → "+cfg.OldVer)
	rep.addEnv("新版本产物", filepath.Base(cfg.NewPkg)+" → "+cfg.NewVer)
	if runtime.GOOS == "linux" {
		if b, err := os.ReadFile("/etc/os-release"); err == nil {
			for _, ln := range strings.Split(string(b), "\n") {
				if v, ok := strings.CutPrefix(ln, "PRETTY_NAME="); ok {
					rep.addEnv("发行版", strings.Trim(v, `"`))
				}
			}
		}
	}
	if !p.runInstall(ctx) {
		for _, id := range []string{"venv", "update"} {
			rep.add(id+".skipped", "依赖安装的阶段", skip, "安装阶段失败，没有可测的安装")
		}
	} else {
		p.runVenv(ctx)
		p.runUpdate(ctx)
	}
	p.runChecklist(ctx)
	p.cleanup()
}

// appendSummary 把报告以 Markdown 追加到 path（GITHUB_STEP_SUMMARY 也是追加语义）。
func appendSummary(path string, rep *report, title string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	rep.writeMarkdown(f, title)
	return f.Close()
}
