package supervisor

import (
	"bufio"
	"io"
	"log/slog"
	"strings"
	"unicode/utf8"
)

const (
	redacted       = "[REDACTED]"
	truncatedMark  = "…[已截断]"
	readerBufBytes = 4096
)

// pump 逐行消费 r，直到 EOF 或读取出错，并对每一行调用 emit。它必须一直读到管道关闭：
// 子进程往 stdout / stderr 写满管道缓冲后会阻塞，读取方一旦停止消费（或像 bufio.Scanner 那样在超长行处直接停止），
// 子进程就会卡死在写操作上——所以这里用 bufio.Reader.ReadLine，超长行只保留前 max 字节，余下的读掉丢弃。
//
// secret 是本次会话的 Token：每行先替换为 [REDACTED] 再截断。截断前多保留 len(secret) 字节，
// 保证跨过截断边界的 Token 也被完整识别并替换，而不是留下半截明文。
func pump(r io.Reader, max int, secret string, emit func(line string, truncated bool)) {
	br := bufio.NewReaderSize(r, readerBufBytes)
	keep := max + len(secret) // 超过它的字节只会被丢弃
	var (
		buf  []byte
		over bool // 本行是否有字节被丢弃
	)
	flush := func() {
		line, truncated := finishLine(string(buf), max, secret, over)
		emit(line, truncated || over)
		buf, over = buf[:0], false
	}
	for {
		chunk, isPrefix, err := br.ReadLine()
		if len(chunk) > 0 {
			if room := keep - len(buf); room >= len(chunk) {
				buf = append(buf, chunk...)
			} else {
				if room > 0 {
					buf = append(buf, chunk[:room]...)
				}
				over = true
			}
		}
		if err != nil {
			if len(buf) > 0 || over {
				flush()
			}
			return
		}
		if !isPrefix {
			flush()
		}
	}
}

// finishLine 对一行完整（或已被 keep 截过）的文本做脱敏，再把结果限制在 max 字节内（在 UTF-8 字符边界截断）。
// cut 为 true 表示 s 末尾后面还有被丢弃的字节：此时 s 的结尾可能是 Token 的前半截（无法被整串替换命中），
// 而脱敏会让前面的内容变短、使这半截落进 max 之内，所以要先把结尾处的 Token 前缀去掉。
func finishLine(s string, max int, secret string, cut bool) (string, bool) {
	s = redact(s, secret)
	if cut {
		s = trimPartialSecret(s, secret)
	}
	if len(s) > max {
		end := max
		for end > 0 && !utf8.RuneStart(s[end]) {
			end--
		}
		return s[:end], true
	}
	if cut {
		// keep 上限可能把末尾的多字节字符切成半个，去掉它（与上面按字符边界截断一致）。
		return trimPartialRune(s), true
	}
	return s, false
}

// trimPartialRune 去掉 s 结尾处不完整的 UTF-8 多字节序列。
func trimPartialRune(s string) string {
	for i := len(s) - 1; i >= 0 && i >= len(s)-utf8.UTFMax; i-- {
		if utf8.RuneStart(s[i]) {
			if !utf8.FullRuneInString(s[i:]) {
				return s[:i]
			}
			break
		}
	}
	return s
}

// trimPartialSecret 去掉 s 结尾处作为 secret 真前缀的部分（长度 1 .. len(secret)-1）。
func trimPartialSecret(s, secret string) string {
	for n := min(len(secret)-1, len(s)); n > 0; n-- {
		if strings.HasSuffix(s, secret[:n]) {
			return s[:len(s)-n]
		}
	}
	return s
}

// redact 把 secret 的全部出现替换为 [REDACTED]。secret 为空时不做任何事（空串会匹配每个位置）。
func redact(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, redacted)
}

// maxStatusText 是插件可控的状态 / 错误文本进入日志与 Status.Reason 前的长度上限（字节）。
const maxStatusText = 1024

// sanitizeText 净化插件可控的文本：先整串脱敏 Token，再在 UTF-8 字符边界截到 maxStatusText 字节。
// 先脱敏后截断，保证 Token 不会因为截断位置而残留前半截。
func sanitizeText(s, secret string) string {
	out, truncated := finishLine(s, maxStatusText, secret, false)
	if truncated {
		return out + truncatedMark
	}
	return out
}

// logEmitter 返回把一行输出转发到 logger 的 emit 函数：附 stream，被截断的行附 truncated=true。
// plugin_id 由调用方在 logger 上预先附加。
func logEmitter(logger *slog.Logger, stream string) func(string, bool) {
	return func(line string, truncated bool) {
		if line == "" && !truncated {
			return // 空行没有信息量
		}
		if truncated {
			logger.Info("插件输出", "stream", stream, "line", line+truncatedMark, "truncated", true)
			return
		}
		logger.Info("插件输出", "stream", stream, "line", line)
	}
}
