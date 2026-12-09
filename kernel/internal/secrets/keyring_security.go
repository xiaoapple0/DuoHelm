package secrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// macOS 后端：调用 /usr/bin/security（纯 Go，无 CGO）。
//
// 本文件没有构建标签，以便在任意平台用“假 security 可执行文件”做离线测试；生产上只有 keyring_darwin.go 使用它。
//
//   - Set 用 `security -i`：整条 add-generic-password 命令经**标准输入**送入，值（带固定前缀的 base64）
//     不出现在任何进程的命令行里，进程命令行只有 `security -i`；
//   - Get / Delete 的命令行只含服务名与 id（都不是机密），直接用参数；Get 的值从标准输出读取；
//   - id 已限定为小写 ^[a-z0-9_][a-z0-9_.-]*$，值的 base64 字母表是 [A-Za-z0-9+/=]，都不含需要转义的字符，
//     所以不需要任何 shell / security 引号转义（也就绕开了 go-keyring 在 `\` 与 `'` 上的问题）；
//   - **Set 之后读回校验**：`security -i` 的退出码不反映命令是否成功（实测写入不存在的钥匙串也返回 0），
//     所以 Set 在 -i 成功退出后再读一次并比对，不一致就报错；
//   - 每次调用都用 exec.CommandContext：超时或取消时杀掉 security 子进程并等待回收，不残留；
//   - 值以前缀 "duohelm-b64:" + 标准 base64 保存：保证非空（空值也能存），并避开 security 对非 ASCII 输出十六进制的行为。
//
// 已知的 `security -i` 限制：一行命令约 4096 字节上限；统一值上限 2560 字节经 base64 约 3416 字符，
// 加上 128 字节的 id 与固定部分仍在上限内。

const (
	securityBin       = "/usr/bin/security"
	securityValuePref = "duohelm-b64:"

	// securityExitNotFound 是 security 在条目不存在时的退出码（errSecItemNotFound）。
	securityExitNotFound = 44

	// securityWaitDelay 是杀掉子进程后等待管道关闭的上限，防止孙进程持有管道而让 Wait 一直不返回。
	securityWaitDelay = 500 * time.Millisecond

	// securityMaxOutput 限制读取 security 输出的字节数（值最多约 3.4 KB，留足余量）。
	securityMaxOutput = 16 << 10
)

type securityKeyring struct {
	bin string
	// keychain 非空时，命令的最后一个参数指定该钥匙串文件（只给手动测试与临时钥匙串用）；
	// 为空使用用户的默认钥匙串。取值只允许 [A-Za-z0-9/._-]，不需要转义。
	keychain string
	// onStart 在子进程启动后被调用（测试钩子：记录命令行与 pid）；生产为 nil。
	onStart func(args []string, pid int)
	// onLine 在 set 的 stdin 命令行缓冲区写完、交给子进程之前被调用，参数与缓冲区共用底层数组（测试钩子：
	// 用来断言函数返回后这段含 base64 值的内存已被清零）；生产为 nil。
	onLine func(line []byte)
}

func (k *securityKeyring) probe(context.Context) error {
	st, err := os.Stat(k.bin)
	if err != nil {
		return fmt.Errorf("找不到 %s：%w", k.bin, err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s 不是普通文件", k.bin)
	}
	if k.keychain != "" {
		if err := checkKeychainArg(k.keychain); err != nil {
			return err
		}
	}
	return nil
}

func checkKeychainArg(p string) error {
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '/', c == '.', c == '_', c == '-':
		default:
			return errors.New("钥匙串路径含不支持的字符（只允许 [A-Za-z0-9/._-]）")
		}
	}
	return nil
}

func (k *securityKeyring) set(ctx context.Context, id string, value []byte) error {
	enc := make([]byte, base64.StdEncoding.EncodedLen(len(value)))
	base64.StdEncoding.Encode(enc, value)
	defer zero(enc)

	var line bytes.Buffer
	// 预留足够容量，写入过程中不重新分配（重新分配会把含 base64 值的旧缓冲区留在堆上而清不掉）。
	line.Grow(len(enc) + len(id) + len(k.keychain) + 256)
	// 必须用闭包：defer 在语句执行时就求值参数，此时 line 还是空的，直接写 defer zero(line.Bytes()) 清零的是 0 字节。
	defer func() { zero(line.Bytes()) }()
	line.WriteString("add-generic-password -U -s " + KeyringService + " -a " + id + " -w " + securityValuePref)
	line.Write(enc)
	if k.keychain != "" {
		line.WriteString(" " + k.keychain)
	}
	line.WriteByte('\n')
	if k.onLine != nil {
		k.onLine(line.Bytes())
	}

	if _, err := k.run(ctx, bytes.NewReader(line.Bytes()), "-i"); err != nil {
		return err
	}
	// `security -i` 在命令失败时进程退出码仍为 0（macOS 26 的 CI 实测：写入不存在的钥匙串也返回 0，且什么都没写入），
	// 所以退出码不能证明写入成功：必须读回校验。读回的值与写入的值不一致（含没写进去、旧值没被覆盖）一律报错。
	// 这里不能返回 ErrNotFound：对 Set 来说“读回不到”是写入失败，不是“条目不存在”。
	got, err := k.get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return errors.New("security -i 没有报错，但读回不到刚写入的条目（写入未生效）")
		}
		return fmt.Errorf("写入后读回校验失败：%v", err) // 不用 %w：读回的 ErrCorrupted 等对 Set 都只是“写入失败”
	}
	defer zero(got)
	if !bytes.Equal(got, value) {
		return errors.New("写入后读回的值与写入的值不一致（写入未生效）")
	}
	return nil
}

func (k *securityKeyring) get(ctx context.Context, id string) ([]byte, error) {
	args := []string{"find-generic-password", "-s", KeyringService, "-a", id, "-w"}
	if k.keychain != "" {
		args = append(args, k.keychain)
	}
	out, err := k.run(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	defer zero(out)
	s := bytes.TrimSuffix(out, []byte("\n"))
	if !bytes.HasPrefix(s, []byte(securityValuePref)) {
		return nil, fmt.Errorf("%w: 条目不是本包写入的格式", ErrCorrupted)
	}
	b64 := s[len(securityValuePref):]
	v := make([]byte, base64.StdEncoding.DecodedLen(len(b64)))
	n, err := base64.StdEncoding.Decode(v, b64)
	if err != nil {
		zero(v)
		return nil, fmt.Errorf("%w: 条目不是合法的 base64", ErrCorrupted)
	}
	return v[:n], nil
}

func (k *securityKeyring) delete(ctx context.Context, id string) error {
	args := []string{"delete-generic-password", "-s", KeyringService, "-a", id}
	if k.keychain != "" {
		args = append(args, k.keychain)
	}
	_, err := k.run(ctx, nil, args...)
	return err
}

// run 运行 security：退出码 44 映射为 ErrNotFound，其余失败返回普通错误（只含退出码，不含 stderr 与命令内容）。
// 成功时返回标准输出（调用方负责清零）。
func (k *securityKeyring) run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, k.bin, args...)
	cmd.Stdin = stdin
	cmd.WaitDelay = securityWaitDelay
	out := &limitedBuffer{max: securityMaxOutput}
	cmd.Stdout = out
	cmd.Stderr = io.Discard // 不读取 stderr：错误文本可能含条目信息，我们只看退出码
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 %s 失败：%w", k.bin, err)
	}
	if k.onStart != nil {
		k.onStart(append([]string(nil), cmd.Args[1:]...), cmd.Process.Pid)
	}
	err := cmd.Wait()
	if err == nil {
		return out.buf.Bytes(), nil
	}
	zero(out.buf.Bytes())
	if cerr := ctx.Err(); cerr != nil {
		return nil, cerr // 被杀是因为 ctx 到期或取消，由上层分类
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ee.ExitCode() == securityExitNotFound {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("security 退出码 %d", ee.ExitCode())
	}
	return nil, fmt.Errorf("运行 security 失败：%w", err)
}

// limitedBuffer 最多保留 max 字节，超出部分丢弃（不报错，避免写端阻塞）。
type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		l.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}
