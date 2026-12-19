package update

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// checkStrictKeys 在 json.Unmarshal 之前遍历整份文档，补上标准库缺失的三条口径：
// 键名必须与规格逐字节相同（标准库按大小写不敏感匹配）、同一对象内不得出现重复键（标准库取末值）、
// 不得出现规格之外的键（标准库静默忽略）。
//
// allowed 以路径为键：顶层对象的路径是 ""，对象字段 k 的路径是 "k"（顶层为 "k"，嵌套为 "p.k"），数组元素的路径是 "<数组路径>[]"。
// 出现在 allowed 里没有登记的路径上的对象一律拒绝，所以规格里没有的嵌套对象不可能混入。
func checkStrictKeys(raw []byte, allowed map[string]map[string]bool) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := walkValue(dec, "", allowed); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("JSON 值之后还有多余内容")
	}
	return nil
}

func walkValue(dec *json.Decoder, path string, allowed map[string]map[string]bool) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("JSON 语法错误：%w", err)
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch d {
	case '{':
		keys, known := allowed[path]
		if !known {
			return fmt.Errorf("路径 %q 上不允许出现对象", path)
		}
		seen := map[string]bool{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return fmt.Errorf("JSON 语法错误：%w", err)
			}
			k, _ := kt.(string)
			if !keys[k] {
				return fmt.Errorf("路径 %q 上出现规格之外或大小写不符的键 %q", path, k)
			}
			if seen[k] {
				return fmt.Errorf("路径 %q 上的键 %q 重复", path, k)
			}
			seen[k] = true
			child := k
			if path != "" {
				child = path + "." + k
			}
			if err := walkValue(dec, child, allowed); err != nil {
				return err
			}
		}
	case '[':
		for dec.More() {
			if err := walkValue(dec, path+"[]", allowed); err != nil {
				return err
			}
		}
	}
	// 吃掉结束分隔符。
	if _, err := dec.Token(); err != nil {
		return fmt.Errorf("JSON 语法错误：%w", err)
	}
	return nil
}
