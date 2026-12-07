package manifest

import (
	"reflect"
	"testing"
)

// toml 标签带 omitempty 等选项时，键名只取逗号之前的部分；否则后续里程碑给字段加选项会让合法键被误判为未知键。
func TestCheckKeysStripsTagOptions(t *testing.T) {
	type withOptions struct {
		Name string `toml:"name,omitempty"`
		Port int    `toml:"port"`
	}
	typ := reflect.TypeOf(withOptions{})

	if errs := checkKeys(map[string]any{"name": "x", "port": int64(1)}, typ); len(errs) != 0 {
		t.Errorf("带选项的标签对应的合法键不应报错：%v", errs)
	}
	if errs := checkKeys(map[string]any{"name,omitempty": "x"}, typ); len(errs) == 0 {
		t.Error("把整个标签当作键名写出来必须报未知键")
	}
	if errs := checkKeys(map[string]any{"NAME": "x"}, typ); len(errs) == 0 {
		t.Error("大小写写错的键必须报错")
	}
}
