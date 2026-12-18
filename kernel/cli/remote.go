package cli

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// 本文件是 duohelm remote 子命令（Issue #86 R3b）：远程网页管理的本机管理面，全部只是本机控制 API 上 RemoteAdminService 的客户端。
// 只有本机（持有数据目录里状态文件 Token 的进程）能开启 / 关闭远程管理、改监听地址与证书、生成配对链接与确认码、吊销设备；
// 远程 HTTPS 端口不挂载该服务，已配对设备无从提权。
//
// 配对链接与确认码是一次性凭证：只在成功响应里出现并写到 stdout（这正是命令要输出的东西），
// 不会出现在任何错误信息或 stderr 的诊断里（错误文本只来自服务端的固定说明）。风险提示与诊断写 stderr，不混进可被脚本解析的 stdout。

const (
	// remoteOpTimeoutCLI 是启用 / 关闭 / 吊销的超时：内核要停启监听器并等进行中的请求结束（最长约 10 秒），比查询用的 10 秒长。
	remoteOpTimeoutCLI = 60 * time.Second

	defaultRemoteAddr = "127.0.0.1:8443"
)

var deviceTableHeader = []string{"ID", "NAME", "ROLE", "CREATED AT", "LAST SEEN", "REVOKED AT"}

func newRemoteCmd(g *globals, env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remote",
		Short: "管理远程网页管理（enable、disable、status、pair、devices、confirm-code）——仅本机可用",
		Long: "远程网页管理默认关闭，且只能在本机用这些命令开启、关闭、改监听地址、生成配对链接与确认码、吊销设备；\n" +
			"远程 HTTPS 端口不提供任何这类接口。推荐监听回环地址并经 Tailscale / WireGuard / ssh -L 访问；\n" +
			"监听 0.0.0.0 或其他非回环地址会向网络暴露，必须使用 TLS（没有“允许明文 HTTP”的选项）。",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(*cobra.Command, []string) error {
			return Usagef("缺少子命令 enable、disable、status、pair、devices 或 confirm-code（用 duohelm remote --help 查看用法）")
		},
	}
	cmd.AddCommand(newRemoteEnableCmd(g, env), newRemoteDisableCmd(g, env), newRemoteStatusCmd(g, env), newRemotePairCmd(g, env),
		newRemoteDevicesCmd(g, env), newRemoteConfirmCodeCmd(g, env))
	return cmd
}

func newRemoteEnableCmd(g *globals, env *Env) *cobra.Command {
	var addr, cert, key string
	var hosts []string
	cmd := &cobra.Command{
		Use:   "enable [--addr host:port] [--tls-cert 文件 --tls-key 文件] [--allowed-host 主机]...",
		Short: "启用远程网页管理并让监听器立即生效（无需重启 daemon）；已启用时再次执行即修改监听地址或证书",
		Long: "默认监听 " + defaultRemoteAddr + "。不给 --tls-cert / --tls-key 时由内核生成自签 CA 与服务端证书（用 duohelm remote status --ca 导出 CA 公钥证书并在设备上信任）；\n" +
			"给出用户自有证书时两个参数必须同时给，证书文件变更后自动热加载。非回环地址（如 0.0.0.0、局域网 IP）会向网络暴露，命令会打印安全风险提示；\n" +
			"监听 0.0.0.0 或通过域名访问时，必须用 --allowed-host 列出访问用的主机名 / 地址（可重复）。",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireName("--addr", addr); err != nil {
				return err
			}
			// 用 Changed 而不是 == "" 判断是否给出：显式传入空串（如脚本变量未设置）不得静默回退为自签证书（Fail-Closed）。
			certGiven, keyGiven := cmd.Flags().Changed("tls-cert"), cmd.Flags().Changed("tls-key")
			if certGiven != keyGiven {
				return Usagef("--tls-cert 与 --tls-key 必须同时给出（用户自有证书），或都不给（由内核生成自签证书）")
			}
			if certGiven {
				for _, f := range []struct{ flag, v string }{{"--tls-cert", cert}, {"--tls-key", key}} {
					if err := requireName(f.flag, f.v); err != nil {
						return err
					}
				}
			}
			req := &kernelv1.EnableRequest{ListenAddr: addr, AllowedHosts: hosts}
			// 内核进程的工作目录与本命令不同：证书路径必须在这里转成绝对路径，否则会被解释到 daemon 的目录下。
			var err error
			if certGiven {
				if req.TlsCertPath, err = filepath.Abs(cert); err != nil {
					return Usagef("--tls-cert 路径无法转为绝对路径: %v", err)
				}
				if req.TlsKeyPath, err = filepath.Abs(key); err != nil {
					return Usagef("--tls-key 路径无法转为绝对路径: %v", err)
				}
			}
			return g.withClient(cmd, env, remoteOpTimeoutCLI, func(ctx context.Context, c *client.Client) error {
				resp, err := c.RemoteAdmin.Enable(ctx, connect.NewRequest(req))
				if err != nil {
					return fmt.Errorf("启用远程管理: %w", err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				if _, err := fmt.Fprintln(env.Stdout, "远程管理已启用"); err != nil {
					return err
				}
				if err := printRemoteStatus(env.Stdout, resp.Msg.GetStatus()); err != nil {
					return err
				}
				return printRemoteWarnings(env.Stderr, resp.Msg.GetWarnings())
			})
		},
	}
	cmd.Flags().StringVar(&addr, "addr", defaultRemoteAddr, "监听地址 host:port（IP 字面量；非回环地址会向网络暴露）")
	cmd.Flags().StringVar(&cert, "tls-cert", "", "用户自有 TLS 证书文件（PEM），须与 --tls-key 同时给出")
	cmd.Flags().StringVar(&key, "tls-key", "", "用户自有 TLS 私钥文件（PEM），须与 --tls-cert 同时给出")
	cmd.Flags().StringArrayVar(&hosts, "allowed-host", nil, "额外允许的 Host（host 或 host:port，可重复）；监听具体地址时该地址自动允许")
	return cmd
}

func newRemoteDisableCmd(g *globals, env *Env) *cobra.Command {
	return &cobra.Command{
		Use:   "disable",
		Short: "关闭远程网页管理：立即停止监听并断开全部活跃连接（设备记录保留；要让设备失效请 devices revoke）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withClient(cmd, env, remoteOpTimeoutCLI, func(ctx context.Context, c *client.Client) error {
				resp, err := c.RemoteAdmin.Disable(ctx, connect.NewRequest(&kernelv1.DisableRequest{}))
				if err != nil {
					return fmt.Errorf("关闭远程管理: %w", err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				_, err = fmt.Fprintln(env.Stdout, "远程管理已关闭")
				return err
			})
		},
	}
}

func newRemoteStatusCmd(g *globals, env *Env) *cobra.Command {
	var ca bool
	cmd := &cobra.Command{
		Use:   "status [--ca]",
		Short: "显示远程网页管理的配置与运行状态（--json 输出结构化结果；--ca 只输出自签 CA 公钥证书 PEM）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if ca && g.json {
				return Usagef("--ca 只输出 PEM 文本，不能与 --json 同用")
			}
			return g.withClient(cmd, env, rpcTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := c.RemoteAdmin.GetRemoteStatus(ctx, connect.NewRequest(&kernelv1.GetRemoteStatusRequest{}))
				if err != nil {
					return fmt.Errorf("读取远程管理状态: %w", err)
				}
				st := resp.Msg.GetStatus()
				switch {
				case ca:
					if st.GetCaCertPem() == "" {
						return fmt.Errorf("没有可导出的自签 CA 证书：只有 auto_ca 模式且远程服务正在运行时才有（当前 TLS 模式 %s，运行中 %s）",
							remoteTLSModeName(st.GetTlsMode()), yesNo(st.GetRunning()))
					}
					_, err = io.WriteString(env.Stdout, st.GetCaCertPem())
					return err
				case g.json:
					return writeJSON(env.Stdout, resp.Msg)
				}
				if err := printRemoteStatus(env.Stdout, st); err != nil {
					return err
				}
				return printRemoteWarnings(env.Stderr, st.GetWarnings())
			})
		},
	}
	cmd.Flags().BoolVar(&ca, "ca", false, "只输出自签 CA 公钥证书 PEM（auto_ca 模式且运行中），供在设备上信任")
	return cmd
}

func newRemotePairCmd(g *globals, env *Env) *cobra.Command {
	var role, name string
	var ttl time.Duration
	cmd := &cobra.Command{
		Use:   "pair --role readonly|ops|admin --name <设备名> [--ttl 5m]",
		Short: "生成一次性配对链接：在要配对的设备浏览器里打开并确认，即登记为指定角色的设备",
		Long: "链接用一次即作废，默认 5 分钟有效，只存在于运行中的远程服务内存里（重启即失效），回环地址访问同样需要配对。\n" +
			"链接是凭证：只交给要配对的设备，不要发到聊天群或写进日志。\n" +
			"角色：readonly 只读 + 一键急停；ops 另可启停 / 暂停插件；admin 另可执行高危操作（解除急停、解锁密钥库，需二次验证）。",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return Usagef("remote pair 不接受位置参数，请用 --role / --name 给出（用 duohelm remote pair --help 查看用法）")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			for _, f := range []struct{ flag, v string }{{"role", role}, {"name", name}} {
				if !cmd.Flags().Changed(f.flag) {
					return Usagef("缺少 --%s（用 duohelm remote pair --help 查看用法）", f.flag)
				}
			}
			if err := requireName("--name", name); err != nil {
				return err
			}
			r, err := parseRemoteRole(role)
			if err != nil {
				return err
			}
			secs, err := ttlSeconds(cmd, "ttl", ttl, 3600)
			if err != nil {
				return err
			}
			return g.withClient(cmd, env, remoteOpTimeoutCLI, func(ctx context.Context, c *client.Client) error {
				resp, err := c.RemoteAdmin.CreatePairing(ctx, connect.NewRequest(&kernelv1.CreatePairingRequest{Name: name, Role: r, TtlSeconds: secs}))
				if err != nil {
					return fmt.Errorf("生成配对链接: %w", err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				m := resp.Msg
				if _, err := fmt.Fprintf(env.Stdout, "设备: %s  角色: %s\n一次性配对链接（%s 前有效，用一次即作废）:\n%s\n",
					cell(m.GetName()), remoteRoleName(m.GetRole()), formatTimeNs(m.GetExpiresAtNs()), cell(m.GetPairUrl())); err != nil {
					return err
				}
				return printRemoteWarnings(env.Stderr, m.GetWarnings())
			})
		},
	}
	cmd.Flags().StringVar(&role, "role", "", "设备角色：readonly、ops 或 admin（必填）")
	cmd.Flags().StringVar(&name, "name", "", "设备显示名（必填，最长 64 字节）")
	cmd.Flags().DurationVar(&ttl, "ttl", 0, "链接有效期（整秒，1s 到 1h；默认 5m）")
	return cmd
}

func newRemoteDevicesCmd(g *globals, env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "devices",
		Short:         "管理已配对的远程设备（list、revoke）",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(*cobra.Command, []string) error {
			return Usagef("缺少子命令 list 或 revoke（用 duohelm remote devices --help 查看用法）")
		},
	}
	var all bool
	list := &cobra.Command{
		Use:   "list [--all]",
		Short: "列出已配对的设备（按配对时间升序；--all 包含已吊销的）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withClient(cmd, env, rpcTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := c.RemoteAdmin.ListDevices(ctx, connect.NewRequest(&kernelv1.ListDevicesRequest{IncludeRevoked: all}))
				if err != nil {
					return fmt.Errorf("列出设备: %w", err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				return printRemoteDevices(env.Stdout, resp.Msg.GetDevices())
			})
		},
	}
	list.Flags().BoolVar(&all, "all", false, "包含已吊销的设备")
	revoke := &cobra.Command{
		Use:   "revoke <device-id>",
		Short: "立即吊销设备：它的 Cookie 下一次请求即失效，已绑定的 Passkey 一并失效",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			if err := requireName("设备 ID", id); err != nil {
				return err
			}
			return g.withClient(cmd, env, remoteOpTimeoutCLI, func(ctx context.Context, c *client.Client) error {
				resp, err := c.RemoteAdmin.RevokeDevice(ctx, connect.NewRequest(&kernelv1.RevokeDeviceRequest{DeviceId: id}))
				if err != nil {
					return fmt.Errorf("吊销设备 %s: %w", cell(id), err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				d := resp.Msg.GetDevice()
				if !resp.Msg.GetNewlyRevoked() {
					_, err = fmt.Fprintf(env.Stdout, "设备 %s（%s）此前已吊销（%s）\n", cell(d.GetDeviceId()), cell(d.GetName()), formatTimeNs(d.GetRevokedAtNs()))
					return err
				}
				_, err = fmt.Fprintf(env.Stdout, "已吊销设备 %s（%s，%s）：它的会话与 Passkey 已立即失效\n", cell(d.GetDeviceId()), cell(d.GetName()), remoteRoleName(d.GetRole()))
				return err
			})
		},
	}
	cmd.AddCommand(list, revoke)
	return cmd
}

func newRemoteConfirmCodeCmd(g *globals, env *Env) *cobra.Command {
	var ttl time.Duration
	cmd := &cobra.Command{
		Use:   "confirm-code [--ttl 2m]",
		Short: "生成高危操作的本机一次性确认码（没有 Passkey 的远程设备在二次验证弹窗里填入它）",
		Long: "确认码 8 位，默认 2 分钟有效、只能使用一次，失败尝试计入防暴力限速。它是凭证：只在你要执行高危操作的那一刻生成并自己输入，\n" +
			"不要转发给他人。需要远程服务正在运行。",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			secs, err := ttlSeconds(cmd, "ttl", ttl, 600)
			if err != nil {
				return err
			}
			return g.withClient(cmd, env, remoteOpTimeoutCLI, func(ctx context.Context, c *client.Client) error {
				resp, err := c.RemoteAdmin.CreateConfirmCode(ctx, connect.NewRequest(&kernelv1.CreateConfirmCodeRequest{TtlSeconds: secs}))
				if err != nil {
					return fmt.Errorf("生成确认码: %w", err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				_, err = fmt.Fprintf(env.Stdout, "确认码: %s\n%s 前有效，只能使用一次；在远程页面的二次验证弹窗里输入它。\n", cell(resp.Msg.GetCode()), formatTimeNs(resp.Msg.GetExpiresAtNs()))
				return err
			})
		},
	}
	cmd.Flags().DurationVar(&ttl, "ttl", 0, "确认码有效期（整秒，1s 到 10m；默认 2m）")
	return cmd
}

// ttlSeconds 把 --<flag> 的时长转成整秒数：没写 flag 返回 0（服务端取默认值）；写了就必须是 [1s, max 秒] 内的整秒，否则是用法错误，不发请求。
func ttlSeconds(cmd *cobra.Command, flag string, d time.Duration, maxSeconds int32) (int32, error) {
	if !cmd.Flags().Changed(flag) {
		return 0, nil
	}
	if d <= 0 || d%time.Second != 0 || d > time.Duration(maxSeconds)*time.Second {
		return 0, Usagef("--%s 必须是 1s 到 %s 之间的整秒时长", flag, time.Duration(maxSeconds)*time.Second)
	}
	return int32(d / time.Second), nil
}

func parseRemoteRole(s string) (kernelv1.RemoteRole, error) {
	switch s {
	case "readonly":
		return kernelv1.RemoteRole_REMOTE_ROLE_READONLY, nil
	case "ops":
		return kernelv1.RemoteRole_REMOTE_ROLE_OPS, nil
	case "admin":
		return kernelv1.RemoteRole_REMOTE_ROLE_ADMIN, nil
	}
	return 0, Usagef("--role 必须是 readonly、ops 或 admin")
}

// remoteRoleName 把角色枚举转成小写短名；未设置或不认识的取值展示为 unknown，绝不当作任何已知角色。
func remoteRoleName(r kernelv1.RemoteRole) string {
	switch r {
	case kernelv1.RemoteRole_REMOTE_ROLE_READONLY:
		return "readonly"
	case kernelv1.RemoteRole_REMOTE_ROLE_OPS:
		return "ops"
	case kernelv1.RemoteRole_REMOTE_ROLE_ADMIN:
		return "admin"
	}
	return "unknown"
}

func remoteTLSModeName(m kernelv1.RemoteTlsMode) string {
	switch m {
	case kernelv1.RemoteTlsMode_REMOTE_TLS_MODE_AUTO_CA:
		return "auto_ca"
	case kernelv1.RemoteTlsMode_REMOTE_TLS_MODE_FILES:
		return "files"
	}
	return "-"
}

// printRemoteStatus 输出远程管理状态（stdout，键值行）。
func printRemoteStatus(w io.Writer, st *kernelv1.RemoteStatus) error {
	state := "未启用"
	switch {
	case st.GetRunning():
		state = "运行中（正在监听）"
	case st.GetEnabled():
		state = "已启用但未监听"
	}
	lines := [][2]string{
		{"状态", state},
		{"监听地址", cell(st.GetListenAddr())},
		{"实际监听", cell(st.GetActualAddr())},
		{"TLS", remoteTLSModeName(st.GetTlsMode())},
	}
	if st.GetTlsMode() == kernelv1.RemoteTlsMode_REMOTE_TLS_MODE_FILES {
		lines = append(lines, [2]string{"证书文件", cell(st.GetTlsCertPath())}, [2]string{"私钥文件", cell(st.GetTlsKeyPath())})
	}
	hosts := "-"
	if len(st.GetAllowedHosts()) > 0 {
		cells := make([]string, 0, len(st.GetAllowedHosts()))
		for _, h := range st.GetAllowedHosts() {
			cells = append(cells, cell(h))
		}
		hosts = strings.Join(cells, ", ")
	}
	lines = append(lines,
		[2]string{"允许的主机", hosts},
		[2]string{"非回环监听", yesNo(st.GetNonLoopback())},
		[2]string{"已配对设备", fmt.Sprint(st.GetDeviceCount())},
	)
	if st.GetUpdatedAtNs() != 0 {
		lines = append(lines, [2]string{"配置变更于", formatTimeNs(st.GetUpdatedAtNs())})
	}
	if st.GetLastError() != "" {
		lines = append(lines, [2]string{"最近错误", cell(st.GetLastError())})
	}
	for _, l := range lines {
		if _, err := fmt.Fprintf(w, "%-12s %s\n", l[0]+":", l[1]); err != nil {
			return err
		}
	}
	return nil
}

// printRemoteWarnings 把风险提示逐条写到 w（stderr），不混进可被脚本解析的 stdout。
func printRemoteWarnings(w io.Writer, warnings []string) error {
	for _, m := range warnings {
		if _, err := fmt.Fprintf(w, "警告: %s\n", cell(m)); err != nil {
			return err
		}
	}
	return nil
}

// printRemoteDevices 输出设备表；没有设备时输出一行说明而不是只有表头。
func printRemoteDevices(w io.Writer, devices []*kernelv1.RemoteDevice) error {
	if len(devices) == 0 {
		_, err := io.WriteString(w, "没有已配对的设备\n")
		return err
	}
	rows := make([][]string, 0, len(devices))
	for _, d := range devices {
		revoked := "-"
		if d.GetRevokedAtNs() != 0 {
			revoked = formatTimeNs(d.GetRevokedAtNs())
		}
		rows = append(rows, []string{
			cell(d.GetDeviceId()), cell(d.GetName()), remoteRoleName(d.GetRole()),
			formatTimeNs(d.GetCreatedAtNs()), formatTimeNs(d.GetLastSeenNs()), revoked,
		})
	}
	return writeTable(w, deviceTableHeader, rows)
}
