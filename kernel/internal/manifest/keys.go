package manifest

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// checkKeys 把 TOML 解出的通用树与 Manifest 的结构（toml 标签）逐层对照，要求每个键都与 schema 中的键
// 逐字节相等。这是必要的第二道关：go-toml 在把键映射到结构体字段时不区分大小写（实测 [PLUGIN] 的 ID=... 会被
// 填入 plugin.id），仅靠 DisallowUnknownFields 会让大小写写错的键被静默接受，两个只差大小写的键还会互相覆盖。
func checkKeys(tree map[string]any, t reflect.Type) []error {
	var errs []error
	walkKeys("", tree, t, &errs)
	return errs
}

func walkKeys(prefix string, tree map[string]any, t reflect.Type, errs *[]error) {
	fields := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		if tag, ok := t.Field(i).Tag.Lookup("toml"); ok {
			name, _, _ := strings.Cut(tag, ",") // 剥离 omitempty 等选项
			fields[name] = t.Field(i).Type
		}
	}
	keys := make([]string, 0, len(tree))
	for k := range tree {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ft, ok := fields[k]
		if !ok {
			hint := ""
			for name := range fields {
				if strings.EqualFold(name, k) {
					hint = fmt.Sprintf("（键名区分大小写，应为 %q）", name)
				}
			}
			*errs = append(*errs, fmt.Errorf("manifest: 未知键 %q%s", prefix+k, hint))
			continue
		}
		if ft.Kind() == reflect.Struct {
			if sub, ok := tree[k].(map[string]any); ok {
				walkKeys(prefix+k+".", sub, ft, errs)
			}
		}
	}
}
