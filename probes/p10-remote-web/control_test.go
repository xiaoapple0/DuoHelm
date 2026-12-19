package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

const secretURL = "https://127.0.0.1:8443/pair/SECRET-ONE-TIME-TOKEN"

// 失败路径（非零退出码、非法 JSON、命令没能运行）的错误信息不得回显 stdout：stdout 里可能是一次性配对链接。
func TestCLIControlErrorsNeverEchoStdout(t *testing.T) {
	cases := map[string]cmdResult{
		"退出码非零":          {Stdout: `{"pair_url":"` + secretURL + `"}`, Stderr: "boom", Code: 3},
		"stdout 不是 JSON": {Stdout: "oops " + secretURL, Code: 0},
		"命令没能运行":         {Stdout: secretURL, Code: -1, Err: errors.New("exec failed")},
	}
	for name, res := range cases {
		c := cliControl{run: func(...string) cmdResult { return res }}
		_, err := c.Pair("readonly", "n")
		if err == nil {
			t.Errorf("%s：应返回错误", name)
			continue
		}
		if strings.Contains(err.Error(), "SECRET-ONE-TIME-TOKEN") {
			t.Errorf("%s：错误信息泄露了一次性配对链接：%v", name, err)
		}
	}
}

func TestCLIControlPairRequiresURL(t *testing.T) {
	c := cliControl{run: func(...string) cmdResult { return cmdResult{Stdout: `{}`} }}
	if _, err := c.Pair("readonly", "n"); err == nil {
		t.Error("没有 pair_url 应返回错误，而不是空链接")
	}
}

// 命令行参数与 JSON 字段按约定拼装与解析（以记录调用的桩 CLI 验证）。
func TestCLIControlArgsAndParsing(t *testing.T) {
	var calls [][]string
	c := cliControl{run: func(args ...string) cmdResult {
		calls = append(calls, args)
		switch args[0] + " " + args[1] {
		case "remote status", "remote enable":
			return cmdResult{Stdout: `{"status":{"enabled":true,"running":true,"actual_addr":"127.0.0.1:9","non_loopback":false,"ca_cert_pem":"PEM"}}`}
		case "remote pair":
			return cmdResult{Stdout: `{"pair_url":"` + secretURL + `"}`}
		case "remote devices":
			return cmdResult{Stdout: `{"devices":[{"device_id":"d1","name":"a","role":"readonly","revoked_at_ns":"0"},{"device_id":"d2","name":"b","role":"ops","revoked_at_ns":"123"}]}`}
		case "plugin list":
			return cmdResult{Stdout: `{"plugins":[{"name":"p","state":"failed","disabled":false}]}`}
		}
		if args[0] == "status" {
			return cmdResult{Stdout: `{"halt":{"halted":true}}`}
		}
		return cmdResult{}
	}}
	st, err := c.Enable("127.0.0.1:9")
	if err != nil || !st.Running || st.ActualAddr != "127.0.0.1:9" || st.CACertPEM != "PEM" {
		t.Fatalf("Enable = %+v, %v", st, err)
	}
	if want := []string{"remote", "enable", "--addr", "127.0.0.1:9", "--json"}; !slices.Equal(calls[0], want) {
		t.Errorf("Enable 参数 = %v，期望 %v", calls[0], want)
	}
	if u, err := c.Pair("ops", "dev"); err != nil || u != secretURL {
		t.Errorf("Pair = %q, %v", u, err)
	}
	if want := []string{"remote", "pair", "--role", "ops", "--name", "dev", "--json"}; !slices.Equal(calls[1], want) {
		t.Errorf("Pair 参数 = %v，期望 %v", calls[1], want)
	}
	devs, err := c.Devices(true)
	if err != nil || len(devs) != 2 || devs[0].revoked() || !devs[1].revoked() {
		t.Errorf("Devices = %+v, %v（revoked_at_ns \"0\" 不算吊销，非零才算）", devs, err)
	}
	if !slices.Contains(calls[2], "--all") {
		t.Errorf("Devices(true) 应带 --all：%v", calls[2])
	}
	if h, err := c.Halted(); err != nil || !h {
		t.Errorf("Halted = %v, %v", h, err)
	}
	if ps, err := c.Plugins(); err != nil || len(ps) != 1 || ps[0].Name != "p" {
		t.Errorf("Plugins = %+v, %v", ps, err)
	}
}
