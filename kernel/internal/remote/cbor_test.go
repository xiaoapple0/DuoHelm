package remote

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestDecodeCBORAcceptsSupportedSubset(t *testing.T) {
	cases := map[string]struct {
		in   []byte
		kind cborKind
		i    int64
	}{
		"0":          {[]byte{0x00}, cborInt, 0},
		"23":         {[]byte{0x17}, cborInt, 23},
		"24":         {[]byte{0x18, 0x18}, cborInt, 24},
		"256":        {[]byte{0x19, 0x01, 0x00}, cborInt, 256},
		"-1":         {[]byte{0x20}, cborInt, -1},
		"-7":         {[]byte{0x26}, cborInt, -7},
		"-257":       {[]byte{0x39, 0x01, 0x00}, cborInt, -257},
		"int64 最大值":  {[]byte{0x1b, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, cborInt, 1<<63 - 1},
		"int64 最小值":  {[]byte{0x3b, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, cborInt, -1 << 63},
		"非最短编码的 5":   {[]byte{0x18, 0x05}, cborInt, 5},
		"空 bytes":    {[]byte{0x40}, cborBytes, 0},
		"空 text":     {[]byte{0x60}, cborText, 0},
		"空 map":      {[]byte{0xa0}, cborMap, 0},
		"text 中文":    {encText("远程"), cborText, 0},
		"bytes 300B": {encBytes(make([]byte, 300)), cborBytes, 0},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			it, err := decodeCBOR(c.in)
			if err != nil {
				t.Fatalf("decodeCBOR: %v", err)
			}
			if it.kind != c.kind || (c.kind == cborInt && it.i != c.i) {
				t.Fatalf("kind=%d i=%d，期望 kind=%d i=%d", it.kind, it.i, c.kind, c.i)
			}
		})
	}
}

func TestDecodeCBORMapLookup(t *testing.T) {
	in := encMap(encText("fmt"), encText("none"), encInt(-2), encBytes([]byte{1, 2, 3}), encInt(7), encMap(encText("k"), encInt(9)))
	it, err := decodeCBOR(in)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := it.get(textKey("fmt")); !ok || v.s != "none" {
		t.Fatalf("fmt = %+v %v", v, ok)
	}
	if v, ok := it.get(intKey(-2)); !ok || !bytes.Equal(v.b, []byte{1, 2, 3}) {
		t.Fatalf("-2 = %+v %v", v, ok)
	}
	// 整数键 7 与 text 键 "7" 不得互相命中。
	if _, ok := it.get(textKey("7")); ok {
		t.Fatal("text 键 \"7\" 不应命中整数键 7")
	}
	if v, ok := it.get(intKey(7)); !ok || v.kind != cborMap {
		t.Fatalf("7 = %+v %v", v, ok)
	}
	if _, ok := it.get(intKey(1)); ok {
		t.Fatal("不存在的键不应命中")
	}
}

func TestDecodeCBORRejectsMalformed(t *testing.T) {
	nest := func(depth int) []byte { // depth 层嵌套 map：{"a": {"a": ... {} }}
		out := []byte{0xa0}
		for i := 1; i < depth; i++ {
			out = cat(encMap(encText("a"), out))
		}
		return out
	}
	manyEntries := func(n int) []byte {
		var kv [][]byte
		for i := 0; i < n; i++ {
			kv = append(kv, encInt(int64(i)), encInt(0))
		}
		return encMap(kv...)
	}
	cases := map[string][]byte{
		"空输入":                   {},
		"不定长 bytes":             {0x5f, 0x41, 0x01, 0xff},
		"不定长 text":              {0x7f, 0x61, 0x61, 0xff},
		"不定长 map":               {0xbf, 0x01, 0x02, 0xff},
		"不定长 array":             {0x9f, 0xff},
		"裸 break":               {0xff},
		"保留 additional info 28": {0x1c},
		"保留 additional info 29": {0x3d},
		"保留 additional info 30": {0x5e},
		"数组":                    {0x81, 0x01},
		"tag":                   {0xc1, 0x01},
		"布尔 false":              {0xf4},
		"null":                  {0xf6},
		"undefined":             {0xf7},
		"半精度浮点":                 {0xf9, 0x3c, 0x00},
		"双精度浮点":                 {0xfb, 0x3f, 0xf0, 0, 0, 0, 0, 0, 0},
		"uint 超出 int64":         {0x1b, 0x80, 0, 0, 0, 0, 0, 0, 0},
		"negint 超出 int64":       {0x3b, 0x80, 0, 0, 0, 0, 0, 0, 0},
		"uint64 全 ff":           {0x1b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		"整数参数被截断":               {0x19, 0x01},
		"bytes 声明长度超过剩余输入":      {0x44, 0x01, 0x02},
		"bytes 声明 2^64-1 长度":    {0x5b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		"bytes 声明 4GiB 长度":      {0x5a, 0xff, 0xff, 0xff, 0xff},
		"text 非法 UTF-8":         {0x62, 0xc3, 0x28},
		"text 含截断的多字节序列":        {0x61, 0xe4},
		"map 声明项数超过剩余输入":        {0xa5, 0x01, 0x02},
		"map 声明 2^32 项":         {0xba, 0xff, 0xff, 0xff, 0xff},
		"map 缺少最后一个值":           {0xa1, 0x01},
		"map 键是 bytes":          encMap(encBytes([]byte{1}), encInt(1)),
		"map 键是 map":            encMap(encMap(), encInt(1)),
		"map 重复整数键":             encMap(encInt(1), encInt(2), encInt(1), encInt(3)),
		"map 重复 text 键":         encMap(encText("fmt"), encText("none"), encText("fmt"), encText("packed")),
		"尾部多余字节":                {0x01, 0x00},
		"尾部多余的 }":               append(encMap(encInt(1), encInt(2)), '}'),
		"嵌套 5 层 map":            nest(5),
		"map 33 项":              manyEntries(33),
		"超长输入":                  encBytes(make([]byte, MaxCBORInputBytes)),
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeCBOR(in); !errors.Is(err, ErrWebAuthnMalformed) {
				t.Fatalf("decodeCBOR(%x) err = %v，期望 ErrWebAuthnMalformed", clip(in), err)
			}
		})
	}
	// 边界内的同类输入必须通过，证明上面的拒绝来自限制本身而不是夹具写坏了。
	if _, err := decodeCBOR(nest(4)); err != nil {
		t.Errorf("嵌套 4 层应通过: %v", err)
	}
	if _, err := decodeCBOR(manyEntries(32)); err != nil {
		t.Errorf("map 32 项应通过: %v", err)
	}
	if _, err := decodeCBOR(encBytes(make([]byte, MaxCBORInputBytes-3))); err != nil {
		t.Errorf("恰在输入上限内应通过: %v", err)
	}
}

func clip(b []byte) []byte {
	if len(b) > 16 {
		return b[:16]
	}
	return b
}

// 任何合法输入的每一个真前缀都必须被拒绝：截断绝不能被解成一个更短的合法值。
func TestDecodeCBORRejectsEveryTruncation(t *testing.T) {
	f := newWAFixture(t)
	for name, full := range map[string][]byte{
		"COSE 公钥":            f.cose,
		"attestation object": f.registration(flagsUPUV, 0).AttestationObject,
		"嵌套 map":             encMap(encText("a"), encMap(encText("b"), encBytes([]byte("hello")), encInt(-300), encText("远程"))),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeCBOR(full); err != nil {
				t.Fatalf("完整输入应通过: %v", err)
			}
			for n := 0; n < len(full); n++ {
				if _, err := decodeCBOR(full[:n]); !errors.Is(err, ErrWebAuthnMalformed) {
					t.Fatalf("截断到 %d/%d 字节 err = %v，期望 ErrWebAuthnMalformed", n, len(full), err)
				}
			}
		})
	}
}

func TestDecodeCBORPrefixReportsConsumedBytes(t *testing.T) {
	first := encMap(encInt(1), encInt(2))
	it, n, err := decodeCBORPrefix(cat(first, []byte("tail")))
	if err != nil || n != len(first) || it.kind != cborMap {
		t.Fatalf("n=%d err=%v kind=%d，期望 n=%d", n, err, it.kind, len(first))
	}
	// 前缀解码对超长输入同样设上限，防止对大缓冲区做无界工作。
	if _, _, err := decodeCBORPrefix(bytes.Repeat([]byte{0x00}, MaxCBORInputBytes+1)); !errors.Is(err, ErrWebAuthnMalformed) {
		t.Fatalf("超长输入 err = %v", err)
	}
}

func TestDecodeCBORErrorsDoNotEchoInput(t *testing.T) {
	secret := "SECRET-MARKER-xyz"
	for _, in := range [][]byte{
		encMap(encText(secret), encText(secret), encText(secret), encText(secret)),
		cat(encText(secret), []byte{0x00}),
		{0x62, 0xc3, 0x28},
	} {
		if _, err := decodeCBOR(in); err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("err = %v：应报错且不回显输入", err)
		}
	}
}
