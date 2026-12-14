package state

import (
	"errors"
	"slices"
	"strings"
	"testing"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
)

func TestDefaultConfigMatchesGeneratedMethodNames(t *testing.T) {
	want := []string{
		strings.TrimPrefix(echov1.EchoService_Echo_FullMethodName, "/"),
		strings.TrimPrefix(echov1.EchoService_EchoStream_FullMethodName, "/"),
		strings.TrimPrefix(pluginv1.PluginLifecycle_Health_FullMethodName, "/"),
	}
	cfg := DefaultConfig()
	if !slices.Equal(cfg.AllowedMethods, want) {
		t.Errorf("默认白名单 = %v，生成常量 = %v", cfg.AllowedMethods, want)
	}
	if cfg.MaxCallsPerMinute != 60 || cfg.ExecutionDisabled {
		t.Errorf("默认值: %+v", cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("默认配置自身必须合法: %v", err)
	}
}

func TestConfigDefaultsWhenMissingWithoutWriting(t *testing.T) {
	s, dir := newStore(t)
	if got := s.Config(); !slices.Equal(got.AllowedMethods, DefaultConfig().AllowedMethods) || got.MaxCallsPerMinute != 60 {
		t.Errorf("缺失时应为默认配置: %+v", got)
	}
	if _, err := readPrivateFile(dir, configFile, 1<<10); err == nil {
		t.Error("Open 不应写出 guard.json")
	}
}

func TestConfigPersistsExecutionDisabledAndLimits(t *testing.T) {
	s, dir := newStore(t)
	cfg := Config{AllowedMethods: []string{"duohelm.echo.v1.EchoService/Echo"}, MaxCallsPerMinute: 7, ExecutionDisabled: true}
	if err := s.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	re, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := re.Config()
	if !got.ExecutionDisabled || got.MaxCallsPerMinute != 7 || !slices.Equal(got.AllowedMethods, cfg.AllowedMethods) {
		t.Errorf("重启后配置必须保持（含禁止执行开关）: %+v", got)
	}
	// 空白名单合法（不允许转发任何方法），并且往返后仍是空，而不是回落到默认。
	if err := re.SaveConfig(Config{AllowedMethods: nil, MaxCallsPerMinute: 1}); err != nil {
		t.Fatal(err)
	}
	re2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := re2.Config(); len(got.AllowedMethods) != 0 || got.MaxCallsPerMinute != 1 {
		t.Errorf("空白名单应保持为空: %+v", got)
	}
}

func TestConfigReturnsCopy(t *testing.T) {
	s, _ := newStore(t)
	c := s.Config()
	c.AllowedMethods[0] = "evil.X/Y"
	c.MaxCallsPerMinute = 9999
	if got := s.Config(); got.AllowedMethods[0] == "evil.X/Y" || got.MaxCallsPerMinute != 60 {
		t.Error("修改返回值不得影响内部快照")
	}
}

func TestSaveConfigValidation(t *testing.T) {
	s, _ := newStore(t)
	many := make([]string, MaxAllowedMethods+1)
	for i := range many {
		many[i] = "a.B/M" + strings.Repeat("x", i%5) + string(rune('a'+i%26)) + strings.Repeat("y", i/26)
	}
	bad := map[string]Config{
		"零上限":     {AllowedMethods: nil, MaxCallsPerMinute: 0},
		"前导斜杠":    {AllowedMethods: []string{"/a.B/C"}, MaxCallsPerMinute: 1},
		"没有包名":    {AllowedMethods: []string{"B/C"}, MaxCallsPerMinute: 1},
		"没有方法":    {AllowedMethods: []string{"a.B"}, MaxCallsPerMinute: 1},
		"含空白":     {AllowedMethods: []string{"a.B/C "}, MaxCallsPerMinute: 1},
		"含换行":     {AllowedMethods: []string{"a.B/C\n"}, MaxCallsPerMinute: 1},
		"重复":      {AllowedMethods: []string{"a.B/C", "a.B/C"}, MaxCallsPerMinute: 1},
		"通配":      {AllowedMethods: []string{"a.B/*"}, MaxCallsPerMinute: 1},
		"超过条目数上限": {AllowedMethods: many, MaxCallsPerMinute: 1},
	}
	for name, c := range bad {
		if err := s.SaveConfig(c); err == nil {
			t.Errorf("%s 应被拒绝", name)
		}
	}
	if got := s.Config(); got.MaxCallsPerMinute != 60 {
		t.Errorf("被拒绝的配置不得生效: %+v", got)
	}
}

func TestSaveConfigPersistFailureKeepsOldConfig(t *testing.T) {
	s, dir := newStore(t)
	blockWrites(t, dir, configFile)
	cfg := DefaultConfig()
	cfg.ExecutionDisabled = true
	if err := s.SaveConfig(cfg); err == nil {
		t.Fatal("落盘失败必须返回错误")
	}
	if s.Config().ExecutionDisabled {
		t.Error("落盘失败时内存里的禁止执行开关不得变化：调用方要据此如实报告失败")
	}
	noTempFiles(t, dir)
}

func TestOpenFailsClosedOnCorruptConfig(t *testing.T) {
	cases := map[string]string{
		"乱码":       "garbage",
		"空文件":      "",
		"版本不认识":    `{"version":9,"allowed_methods":[],"max_calls_per_minute":1,"execution_disabled":false}`,
		"缺开关":      `{"version":1,"allowed_methods":[],"max_calls_per_minute":1}`,
		"零上限":      `{"version":1,"allowed_methods":[],"max_calls_per_minute":0,"execution_disabled":false}`,
		"白名单为null": `{"version":1,"allowed_methods":null,"max_calls_per_minute":1,"execution_disabled":false}`,
		"非法方法":     `{"version":1,"allowed_methods":["bad"],"max_calls_per_minute":1,"execution_disabled":false}`,
		"开关类型不符":   `{"version":1,"allowed_methods":[],"max_calls_per_minute":1,"execution_disabled":"false"}`,
		"重复键":      `{"version":1,"allowed_methods":[],"max_calls_per_minute":1,"execution_disabled":true,"execution_disabled":false}`,
		"大小写变体":    `{"version":1,"allowed_methods":[],"max_calls_per_minute":1,"Execution_Disabled":false}`,
		"负上限":      `{"version":1,"allowed_methods":[],"max_calls_per_minute":-1,"execution_disabled":false}`,
		"开关为null":  `{"version":1,"allowed_methods":[],"max_calls_per_minute":1,"execution_disabled":null}`,
		"上限为null":  `{"version":1,"allowed_methods":[],"max_calls_per_minute":null,"execution_disabled":false}`,
		"版本为null":  `{"version":null,"allowed_methods":[],"max_calls_per_minute":1,"execution_disabled":false}`,
	}
	for name, content := range cases {
		_, dir := newStore(t)
		writeRaw(t, dir, configFile, content)
		if _, err := Open(dir); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: 损坏的本地配置必须让 Open 失败（不得退回默认限额或放开禁止执行），得到 %v", name, err)
		}
		if got := readRaw(t, dir, configFile); got != content {
			t.Errorf("%s: 损坏的文件不得被覆盖", name)
		}
	}
}
