package remote

import (
	"errors"
	"fmt"
	"unicode/utf8"
)

// 最小 CBOR 子集解码器（Issue #86 R2b-2a）。WebAuthn 只需要解码两处 CBOR：attestation object（map：text 键 → text / map / bytes）
// 与 COSE 公钥（map：整数键 → 整数 / bytes）。所以这里只认整数（major 0 / 1）、byte string（2）、text string（3）与 map（5），
// 其余一律拒绝，包括：
//
//   - 不定长项（additional info 31）与保留的 additional info 28–30；
//   - 数组（4）、tag（6）、浮点 / 布尔 / null / undefined 等 simple value（7）——本包不需要它们，拒绝比“尽力跳过”更能缩小攻击面；
//   - 键不是整数或 text 的 map，以及同一个 map 内的重复键（重复键会让“取哪一个值”变成解码器之间的分歧）；
//   - 不是合法 UTF-8 的 text string；超出 int64 的整数；
//   - 超过 [maxCBORDepth] 层的嵌套、超过 [maxCBORMapEntries] 项的 map、超过 [MaxCBORInputBytes] 字节的输入；
//   - 声明的长度大于剩余输入（先比较再取切片，不按声明长度分配内存）。
//
// 整数不要求最短编码（CTAP2 规范要求认证器输出最短编码，但非最短编码不会让不同解码器读出不同的值，没有拒绝的安全收益）。
// 所有解码错误都满足 errors.Is(err, [ErrWebAuthnMalformed])；错误文案只含位置与类别，不回显输入内容。
const (
	// MaxCBORInputBytes 是单次解码允许的输入字节数上限。
	MaxCBORInputBytes = 16 << 10
	maxCBORDepth      = 4
	maxCBORMapEntries = 32
)

// ErrWebAuthnMalformed 表示 WebAuthn 相关数据（CBOR、COSE、authenticatorData、clientDataJSON、签名编码）不合法、被截断或超出限制。
var ErrWebAuthnMalformed = errors.New("remote: WebAuthn 数据格式不合法")

type cborKind uint8

const (
	cborInt cborKind = iota + 1
	cborBytes
	cborText
	cborMap
)

// cborItem 是解码结果。键与值都用它表示；cborBytes 的 b 指向输入切片（不复制），调用方需要持久化时自行复制。
type cborItem struct {
	kind cborKind
	i    int64
	b    []byte
	s    string
	m    []cborPair
}

type cborPair struct{ key, val cborItem }

// get 在 map 中按键取值；键不存在返回 false。重复键已在解码时拒绝，所以至多一个命中。
func (it cborItem) get(key cborItem) (cborItem, bool) {
	for _, p := range it.m {
		if p.key.kind == key.kind && p.key.i == key.i && p.key.s == key.s {
			return p.val, true
		}
	}
	return cborItem{}, false
}

func intKey(k int64) cborItem   { return cborItem{kind: cborInt, i: k} }
func textKey(s string) cborItem { return cborItem{kind: cborText, s: s} }

type cborDecoder struct {
	data []byte
	pos  int
}

func cborErr(pos int, format string, args ...any) error {
	return fmt.Errorf("%w: 偏移 %d：%s", ErrWebAuthnMalformed, pos, fmt.Sprintf(format, args...))
}

// decodeCBORPrefix 解码 data 开头的一个 CBOR 项，返回该项与它占用的字节数；之后的字节不读取（用于 authenticatorData 里
// 紧跟其他字段的内嵌公钥）。
func decodeCBORPrefix(data []byte) (cborItem, int, error) {
	if len(data) > MaxCBORInputBytes {
		return cborItem{}, 0, fmt.Errorf("%w: 输入 %d 字节超过上限 %d", ErrWebAuthnMalformed, len(data), MaxCBORInputBytes)
	}
	d := &cborDecoder{data: data}
	it, err := d.item(1)
	if err != nil {
		return cborItem{}, 0, err
	}
	return it, d.pos, nil
}

// decodeCBOR 解码恰好占满 data 的一个 CBOR 项；尾部多余字节（含多余的 } 或 ]）一律拒绝。
func decodeCBOR(data []byte) (cborItem, error) {
	it, n, err := decodeCBORPrefix(data)
	if err != nil {
		return cborItem{}, err
	}
	if n != len(data) {
		return cborItem{}, cborErr(n, "尾部有 %d 个多余字节", len(data)-n)
	}
	return it, nil
}

func (d *cborDecoder) item(depth int) (cborItem, error) {
	start := d.pos
	if d.pos >= len(d.data) {
		return cborItem{}, cborErr(start, "输入被截断")
	}
	ib := d.data[d.pos]
	d.pos++
	major, info := ib>>5, ib&0x1f
	switch info {
	case 28, 29, 30:
		return cborItem{}, cborErr(start, "保留的 additional info %d", info)
	case 31:
		return cborItem{}, cborErr(start, "不支持不定长项")
	}
	n, err := d.argument(start, info)
	if err != nil {
		return cborItem{}, err
	}
	switch major {
	case 0:
		if n > 1<<63-1 {
			return cborItem{}, cborErr(start, "整数超出 int64")
		}
		return cborItem{kind: cborInt, i: int64(n)}, nil
	case 1:
		if n > 1<<63-1 {
			return cborItem{}, cborErr(start, "整数超出 int64")
		}
		return cborItem{kind: cborInt, i: -1 - int64(n)}, nil
	case 2, 3:
		if n > uint64(len(d.data)-d.pos) {
			return cborItem{}, cborErr(start, "声明长度 %d 超过剩余输入 %d", n, len(d.data)-d.pos)
		}
		raw := d.data[d.pos : d.pos+int(n)]
		d.pos += int(n)
		if major == 2 {
			return cborItem{kind: cborBytes, b: raw}, nil
		}
		if !utf8.Valid(raw) {
			return cborItem{}, cborErr(start, "text string 不是合法 UTF-8")
		}
		return cborItem{kind: cborText, s: string(raw)}, nil
	case 5:
		return d.mapItem(start, n, depth)
	case 4:
		return cborItem{}, cborErr(start, "不支持数组")
	case 6:
		return cborItem{}, cborErr(start, "不支持 tag")
	default:
		return cborItem{}, cborErr(start, "不支持 simple value 或浮点数")
	}
}

// argument 读出 additional info 对应的参数（0–23 直接是值，24–27 是后续 1 / 2 / 4 / 8 字节大端整数）。
func (d *cborDecoder) argument(start int, info byte) (uint64, error) {
	if info < 24 {
		return uint64(info), nil
	}
	size := 1 << (info - 24)
	if len(d.data)-d.pos < size {
		return 0, cborErr(start, "输入被截断")
	}
	var n uint64
	for _, b := range d.data[d.pos : d.pos+size] {
		n = n<<8 | uint64(b)
	}
	d.pos += size
	return n, nil
}

func (d *cborDecoder) mapItem(start int, n uint64, depth int) (cborItem, error) {
	if depth > maxCBORDepth {
		return cborItem{}, cborErr(start, "嵌套超过 %d 层", maxCBORDepth)
	}
	if n > maxCBORMapEntries {
		return cborItem{}, cborErr(start, "map 有 %d 项，超过上限 %d", n, maxCBORMapEntries)
	}
	// 每一项至少 2 字节（键 + 值），声明项数不可能装进剩余输入时直接拒绝。
	if n*2 > uint64(len(d.data)-d.pos) {
		return cborItem{}, cborErr(start, "map 声明 %d 项但输入被截断", n)
	}
	out := cborItem{kind: cborMap, m: make([]cborPair, 0, int(n))}
	for i := uint64(0); i < n; i++ {
		kpos := d.pos
		k, err := d.item(depth + 1)
		if err != nil {
			return cborItem{}, err
		}
		if k.kind != cborInt && k.kind != cborText {
			return cborItem{}, cborErr(kpos, "map 的键必须是整数或 text")
		}
		if _, dup := out.get(k); dup {
			return cborItem{}, cborErr(kpos, "map 有重复键")
		}
		v, err := d.item(depth + 1)
		if err != nil {
			return cborItem{}, err
		}
		out.m = append(out.m, cborPair{key: k, val: v})
	}
	return out, nil
}
