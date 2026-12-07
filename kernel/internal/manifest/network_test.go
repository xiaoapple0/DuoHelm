package manifest

import (
	"strings"
	"testing"
)

func TestParseNetworkEndpointValid(t *testing.T) {
	cases := []struct {
		in     string
		scheme string
		host   string
		port   uint16
	}{
		{"tcp://example.com:443", "tcp", "example.com", 443},
		{"http://localhost:8080", "http", "localhost", 8080},
		{"https://api.example.com:443", "https", "api.example.com", 443},
		{"ws://a-b.c:1", "ws", "a-b.c", 1},
		{"wss://EXAMPLE.com:65535", "wss", "example.com", 65535},
		{"tcp://127.0.0.1:5000", "tcp", "127.0.0.1", 5000},
		{"tcp://10.1.2.3:22", "tcp", "10.1.2.3", 22},
		{"tcp://[::1]:9000", "tcp", "::1", 9000},
		{"https://[2001:db8::1]:443", "https", "2001:db8::1", 443},
		{"tcp://[2001:DB8::A]:80", "tcp", "2001:db8::a", 80},
		{"tcp://1.example.com:80", "tcp", "1.example.com", 80},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			s, h, p, err := ParseNetworkEndpoint(c.in)
			if err != nil {
				t.Fatalf("期望合法，实际错误：%v", err)
			}
			if s != c.scheme || h != c.host || p != c.port {
				t.Errorf("得到 %s %s %d，期望 %s %s %d", s, h, p, c.scheme, c.host, c.port)
			}
		})
	}
}

func TestParseNetworkEndpointInvalid(t *testing.T) {
	cases := []struct{ name, in string }{
		{"空串", ""},
		{"无 scheme", "example.com:443"},
		{"scheme 不在白名单 ftp", "ftp://example.com:21"},
		{"scheme 不在白名单 udp", "udp://example.com:53"},
		{"scheme 不在白名单 file", "file://example.com:1"},
		{"scheme 大写", "HTTPS://example.com:443"},
		{"空 scheme", "://example.com:443"},
		{"缺端口", "https://example.com"},
		{"空端口", "https://example.com:"},
		{"端口 0", "tcp://example.com:0"},
		{"端口 65536", "tcp://example.com:65536"},
		{"端口超大", "tcp://example.com:99999999999999999999"},
		{"端口负数", "tcp://example.com:-1"},
		{"端口带加号", "tcp://example.com:+80"},
		{"端口前导零", "tcp://example.com:080"},
		{"端口十六进制", "tcp://example.com:0x50"},
		{"端口非数字", "tcp://example.com:http"},
		{"userinfo", "https://user@example.com:443"},
		{"userinfo 带密码", "https://user:pw@example.com:443"},
		{"空 userinfo", "https://@example.com:443"},
		{"path", "https://example.com:443/api"},
		{"仅根 path", "https://example.com:443/"},
		{"query", "https://example.com:443?x=1"},
		{"fragment", "https://example.com:443#f"},
		{"通配符子域", "https://*.example.com:443"},
		{"通配符主机", "https://*:443"},
		{"通配符端口", "https://example.com:*"},
		{"CIDR", "tcp://10.0.0.0/8:80"},
		{"CIDR 后缀", "tcp://10.0.0.0:80/8"},
		{"空主机", "tcp://:443"},
		{"0.0.0.0", "tcp://0.0.0.0:80"},
		{"::", "tcp://[::]:80"},
		{"展开形式的 ::", "tcp://[0:0:0:0:0:0:0:0]:80"},
		{"IPv4 映射的 0.0.0.0", "tcp://[::ffff:0.0.0.0]:80"},
		{"IPv6 未加方括号", "tcp://::1:80"},
		{"IPv6 未加方括号带端口", "tcp://2001:db8::1:443"},
		{"IPv6 缺端口", "tcp://[::1]"},
		{"IPv6 空端口", "tcp://[::1]:"},
		{"IPv6 缺右括号", "tcp://[::1:80"},
		{"IPv6 非法地址", "tcp://[:::1]:80"},
		{"IPv6 非法字符", "tcp://[g::1]:80"},
		{"IPv6 zone 编码写法", "tcp://[fe80::1%25eth0]:80"},
		{"IPv6 zone 原样写法", "tcp://[fe80::1%eth0]:80"},
		{"方括号里是 IPv4", "tcp://[1.2.3.4]:80"},
		{"方括号里是主机名", "tcp://[example.com]:80"},
		{"空方括号", "tcp://[]:80"},
		{"IPv6 后多余内容", "tcp://[::1]x:80"},
		{"方括号后多个端口", "tcp://[::1]:80:90"},
		{"主机多个冒号", "tcp://a:b:80"},
		{"IPv4 三段", "tcp://1.2.3:80"},
		{"IPv4 五段", "tcp://1.2.3.4.5:80"},
		{"IPv4 超范围", "tcp://256.1.1.1:80"},
		{"IPv4 前导零", "tcp://010.0.0.1:80"},
		{"十六进制 IPv4", "tcp://0x7f.0.0.1:80"},
		{"纯数字主机", "tcp://2130706433:80"},
		{"末标签以数字开头", "tcp://example.123:80"},
		{"末标签是十六进制数字", "tcp://a.0x1:80"},
		{"主机尾点", "tcp://example.com.:80"},
		{"主机首点", "tcp://.example.com:80"},
		{"主机空标签", "tcp://a..b:80"},
		{"主机下划线", "tcp://a_b.com:80"},
		{"主机首连字符", "tcp://-a.com:80"},
		{"主机尾连字符", "tcp://a-.com:80"},
		{"超长标签", "tcp://" + strings.Repeat("a", 64) + ".com:80"},
		{"超长主机", "tcp://" + strings.Repeat("a.", 130) + "com:80"},
		{"主机含空格", "tcp://exa mple.com:80"},
		{"前导空格", " tcp://example.com:80"},
		{"尾随空格", "tcp://example.com:80 "},
		{"尾随换行", "tcp://example.com:80\n"},
		{"主机含 NUL", "tcp://exa\x00mple.com:80"},
		{"非 ASCII 主机", "tcp://例子.com:80"},
		{"全角冒号", "tcp://example.com：80"},
		{"反斜杠", "tcp://example.com\\x:80"},
		{"百分号编码", "tcp://exa%6dple.com:80"},
		{"重复的 scheme 前缀", "tcp://tcp://example.com:80"},
		{"scheme 后多斜杠", "tcp:///example.com:80"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if s, h, p, err := ParseNetworkEndpoint(c.in); err == nil {
				t.Fatalf("%q 应被拒绝，却得到 %s %s %d", c.in, s, h, p)
			}
		})
	}
}

// 校验入口：Tier 1 与 Tier 2 的每条声明都必须格式合法，且重复按规范化结果判定。
func TestPermissionsNetworkInManifest(t *testing.T) {
	set := func(items string) string { return mutate(t, "network = []", "network = "+items) }
	mustParse(t, set(`["https://api.example.com:443", "wss://stream.example.com:443"]`))
	mustParse(t, strings.Replace(set(`["tcp://10.0.0.1:22"]`), "tier = 2", "tier = 1", 1))

	for _, tier := range []string{"1", "2"} {
		bad := strings.Replace(set(`["https://ok.example.com:443", "https://*.example.com:443"]`), "tier = 2", "tier = "+tier, 1)
		t.Run("tier "+tier+" 的每条都校验", func(t *testing.T) { mustReject(t, bad, "permissions.network") })
	}
	t.Run("空串项", func(t *testing.T) { mustReject(t, set(`[""]`), "permissions.network") })
	t.Run("完全重复", func(t *testing.T) {
		mustReject(t, set(`["https://a.example.com:443", "https://a.example.com:443"]`), "重复项")
	})
	t.Run("大小写不同的主机视为重复", func(t *testing.T) {
		mustReject(t, set(`["https://a.example.com:443", "https://A.Example.com:443"]`), "重复项")
	})
	t.Run("不同端口不算重复", func(t *testing.T) {
		mustParse(t, set(`["https://a.example.com:443", "https://a.example.com:8443"]`))
	})
}
