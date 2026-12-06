package main

// 本文件是探针的纯判定逻辑（不碰网络与子进程），便于单元测试证明“判定函数在坏输入上真的报错”。

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxSocketPath 是 UDS 路径长度的安全上限：macOS 的 sun_path 上限 104 字节、Linux 108 字节，预留余量。
const maxSocketPath = 96

// wantCode 判定 err 的 gRPC 状态码恰好是 want。err 为 nil 或状态码不同都算失败：
// “调用出错了”不等于“被正确拒绝了”。
func wantCode(err error, want codes.Code) error {
	if err == nil {
		return fmt.Errorf("期望 %s，实际调用成功（未被拒绝）", want)
	}
	if got := status.Code(err); got != want {
		return fmt.Errorf("期望 %s，实际 %s（%v）", want, got, err)
	}
	return nil
}

// checkEchoes 判定双向流回显：数量、顺序与内容必须与发送完全一致（无丢帧、无重复、无乱序）。
func checkEchoes(sent, got []string) error {
	if len(got) != len(sent) {
		return fmt.Errorf("发送 %d 条，收到 %d 条", len(sent), len(got))
	}
	for i := range sent {
		if want := "echo:" + sent[i]; got[i] != want {
			return fmt.Errorf("第 %d 条不一致：期望 %q，实际 %q", i, want, got[i])
		}
	}
	return nil
}

// validateTCPEndpoint 要求就绪文件里的 TCP 端点严格是 127.0.0.1:<1..65535>。
// 主机名、IPv6、0.0.0.0 与端口 0 一律拒绝（与 M1.6 规格一致）。
func validateTCPEndpoint(ep string) error {
	host, port, err := net.SplitHostPort(ep)
	if err != nil {
		return fmt.Errorf("端点 %q 不是 host:port：%w", ep, err)
	}
	if host != "127.0.0.1" {
		return fmt.Errorf("端点 %q 的主机必须严格是 127.0.0.1", ep)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return fmt.Errorf("端点 %q 的端口必须是 1..65535 的十进制整数", ep)
	}
	return nil
}

// validateUDSEndpoint 要求就绪文件里的 UDS 端点严格等于 Go 侧分配的路径。
func validateUDSEndpoint(got, allocated string) error {
	if got != allocated {
		return fmt.Errorf("端点 %q 与内核分配的路径 %q 不一致", got, allocated)
	}
	return nil
}

// checkSocketPathLen 在绑定前显式检查 UDS 路径长度。
func checkSocketPathLen(p string) error {
	if len(p) > maxSocketPath {
		return fmt.Errorf("socket 路径 %d 字节，超过安全上限 %d：%s", len(p), maxSocketPath, p)
	}
	return nil
}

// checkNoResidue 判定退出后没有残留：socket 文件不存在（statErr 必须是“不存在”，其他错误是未知而不是通过）、
// 目录里除调用方已知允许的条目外没有别的东西。
func checkNoResidue(statErr error, leftovers []string) error {
	if statErr == nil {
		return errors.New("socket 文件在服务端退出后仍然存在")
	}
	if !isNotExist(statErr) {
		return fmt.Errorf("无法确认 socket 是否残留：%w", statErr)
	}
	if len(leftovers) > 0 {
		return fmt.Errorf("私有目录里残留 %v", leftovers)
	}
	return nil
}

// checkRefused 判定退出后再拨号必须失败（监听确已关闭）。
func checkRefused(dialErr error) error {
	if dialErr == nil {
		return errors.New("服务端退出后仍可连接")
	}
	return nil
}

// isEOF 判断流是否正常结束。
func isEOF(err error) bool { return errors.Is(err, io.EOF) }
