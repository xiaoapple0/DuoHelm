package audit

import (
	"crypto/sha256"
	"encoding/binary"
)

// HashSize 是 prev_hash 与 hash 的字节数（SHA-256）。
const HashSize = sha256.Size

// hashDomain 是哈希输入的域分隔前缀；格式升级时换新的版本号，旧链仍按旧版本校验。
const hashDomain = "duohelm.audit.v1"

// computeHash 逐字节实现 duohelm.audit.v1 哈希定义：
//
//	SHA-256( "duohelm.audit.v1" ‖ 0x00 ‖ u64be(seq) ‖ i64be(ts_ns)
//	         ‖ u32be(len(actor)) ‖ actor ‖ u32be(len(action)) ‖ action
//	         ‖ u32be(len(payload)) ‖ payload ‖ prev_hash )
//
// 其中 ‖ 是字节拼接，整数为大端定长，字符串按 UTF-8 字节。payload 用数据库里存储的原始字节，不重新序列化。
// 调用方保证 actor / action / payload 的长度不超过 u32（写入路径上已被更小的上限约束）。
func computeHash(seq int64, tsNs int64, actor, action string, payload, prevHash []byte) [HashSize]byte {
	h := sha256.New()
	var b8 [8]byte
	var b4 [4]byte
	h.Write([]byte(hashDomain))
	h.Write([]byte{0x00})
	binary.BigEndian.PutUint64(b8[:], uint64(seq))
	h.Write(b8[:])
	binary.BigEndian.PutUint64(b8[:], uint64(tsNs))
	h.Write(b8[:])
	binary.BigEndian.PutUint32(b4[:], uint32(len(actor)))
	h.Write(b4[:])
	h.Write([]byte(actor))
	binary.BigEndian.PutUint32(b4[:], uint32(len(action)))
	h.Write(b4[:])
	h.Write([]byte(action))
	binary.BigEndian.PutUint32(b4[:], uint32(len(payload)))
	h.Write(b4[:])
	h.Write(payload)
	h.Write(prevHash)
	var out [HashSize]byte
	copy(out[:], h.Sum(nil))
	return out
}
