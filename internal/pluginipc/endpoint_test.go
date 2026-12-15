package pluginipc

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestValidateTCPEndpointRejectsMalicious(t *testing.T) {
	bad := []string{
		"", "127.0.0.1", "127.0.0.1:", ":8080", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:-1", "127.0.0.1:+80",
		"127.0.0.1:080", "127.0.0.1:8o", "127.0.0.1:８０", "127.0.0.1:80 ", " 127.0.0.1:80", "127.0.0.1:80\n", "127.0.0.1:80\x00",
		"localhost:8080", "LOCALHOST:8080", "[::1]:8080", "::1:8080", "0.0.0.0:8080", "[::]:8080", "127.0.0.2:8080",
		"127.1:8080", "0x7f.0.0.1:8080", "2130706433:8080", "[::ffff:127.0.0.1]:8080", "192.0.2.1:8080", "10.0.0.1:8080",
		"example.com:80", "127.0.0.1.example.com:80", "user@127.0.0.1:80", "127.0.0.1:80/path", "http://127.0.0.1:80",
		"dns:///127.0.0.1:80", "passthrough:///127.0.0.1:80", "127.0.0.1:80,127.0.0.1:81", "127.0.0.1:80:81",
		"unix:///tmp/x.sock", "/tmp/x.sock", "[127.0.0.1]:8080", "[127.0.0.1]:1",
	}
	for _, ep := range bad {
		err := ValidateEndpoint(TransportTCP, ep, "")
		if !errors.Is(err, ErrInvalidEndpoint) {
			t.Errorf("TCP 端点 %q 应以 ErrInvalidEndpoint 被拒绝，得到 %v", ep, err)
		}
	}
	for _, ep := range []string{"127.0.0.1:1", "127.0.0.1:8080", "127.0.0.1:65535"} {
		if err := ValidateEndpoint(TransportTCP, ep, ""); err != nil {
			t.Errorf("TCP 端点 %q 应通过: %v", ep, err)
		}
	}
}

func TestValidateUDSEndpoint(t *testing.T) {
	root := t.TempDir()
	alloc := filepath.Join(root, "s.sock")
	if len(alloc) > MaxUDSPathLen {
		alloc = absShort(t)
	}
	if err := ValidateEndpoint(TransportUDS, alloc, alloc); err != nil {
		t.Fatalf("严格等于分配路径应通过: %v", err)
	}
	for name, ep := range map[string]string{
		"空":           "",
		"另一路径":        alloc + "2",
		"路径穿越":        filepath.Join(filepath.Dir(alloc), "..", filepath.Base(filepath.Dir(alloc)), filepath.Base(alloc)),
		"末尾空白":        alloc + " ",
		"末尾换行":        alloc + "\n",
		"大小写不同（逐字比较）": strings.ToUpper(alloc),
		"TCP 地址":      "127.0.0.1:80",
	} {
		if ep == alloc {
			continue
		}
		if err := ValidateEndpoint(TransportUDS, ep, alloc); !errors.Is(err, ErrInvalidEndpoint) {
			t.Errorf("UDS 端点（%s）%q 应以 ErrInvalidEndpoint 被拒绝，得到 %v", name, ep, err)
		}
	}
	// 分配路径自身不合规（空、相对、含 NUL、超长）同样拒绝，端点与之相等也不放行。
	long := filepath.Join(root, strings.Repeat("a", MaxUDSPathLen))
	for name, a := range map[string]string{"空": "", "相对路径": "s.sock", "含 NUL": alloc + "\x00", "超长": long} {
		if err := ValidateEndpoint(TransportUDS, a, a); err == nil {
			t.Errorf("分配路径（%s）不合规时应拒绝", name)
		}
	}
	if err := ValidateEndpoint(TransportUDS, long, long); !errors.Is(err, ErrSocketPathTooLong) {
		t.Errorf("超长 UDS 路径应返回 ErrSocketPathTooLong，得到 %v", err)
	}
	if err := ValidateEndpoint("quic", "x", "x"); !errors.Is(err, ErrInvalidEndpoint) {
		t.Errorf("未知传输应拒绝: %v", err)
	}
}

// absShort 返回一个不超长的绝对路径（t.TempDir 在 macOS 上可能本身就超长）。
func absShort(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return `C:\x\s.sock`
	}
	return "/tmp/x/s.sock"
}

func TestListenOnlyBindsLoopback(t *testing.T) {
	testsandboxEnv(t)
	for _, ep := range []string{"0.0.0.0:0", "[::]:0", "localhost:0", "192.0.2.1:0", ":0", "127.0.0.1:65536", "127.0.0.1:00"} {
		if l, err := Listen(TransportTCP, ep); err == nil {
			_ = l.Close()
			t.Errorf("Listen(tcp, %q) 应被拒绝", ep)
		} else if !errors.Is(err, ErrInvalidEndpoint) {
			t.Errorf("Listen(tcp, %q) 应返回 ErrInvalidEndpoint: %v", ep, err)
		}
	}
	l, err := Listen(TransportTCP, TCPListenEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if err := ValidateEndpoint(TransportTCP, l.Addr().String(), ""); err != nil {
		t.Errorf("实际监听地址应是合规端点: %v", err)
	}
	if _, err := Listen(TransportUDS, "relative.sock"); err == nil {
		t.Error("UDS 相对路径应被拒绝")
	}
	if _, err := Listen(TransportUDS, filepath.Join(t.TempDir(), strings.Repeat("a", MaxUDSPathLen))); !errors.Is(err, ErrSocketPathTooLong) {
		t.Errorf("UDS 超长路径应被拒绝: %v", err)
	}
	if _, err := Listen("quic", "x"); err == nil {
		t.Error("未知传输应被拒绝")
	}
}

func TestParseTransport(t *testing.T) {
	for _, s := range []string{"uds", "tcp"} {
		if tr, err := ParseTransport(s); err != nil || string(tr) != s {
			t.Errorf("ParseTransport(%q) = %v, %v", s, tr, err)
		}
	}
	for _, s := range []string{"", "UDS", "TCP", "stdio", "tcp "} {
		if _, err := ParseTransport(s); err == nil {
			t.Errorf("ParseTransport(%q) 应失败", s)
		}
	}
}

// 路径过长同时是 ErrSocketPathTooLong 与 ErrInvalidEndpoint：ValidateEndpoint 的文档承诺“所有失败都包装 ErrInvalidEndpoint”。
func TestValidateEndpointTooLongWrapsBothSentinels(t *testing.T) {
	p := absShort(t)
	long := filepath.Join(filepath.Dir(p), strings.Repeat("x", MaxUDSPathLen))
	err := ValidateEndpoint(TransportUDS, long, long)
	if !errors.Is(err, ErrSocketPathTooLong) || !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("应同时包装 ErrSocketPathTooLong 与 ErrInvalidEndpoint: %v", err)
	}
}
