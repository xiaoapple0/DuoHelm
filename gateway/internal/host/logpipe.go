package host

import (
	"bufio"
	"io"
	"log/slog"
	"strings"
	"unicode/utf8"
)

const (
	redacted      = "[REDACTED]"
	truncatedMark = "…[已截断]"
	readerBufSize = 4096
	// maxLogLine 是单行插件输出转发到日志的字节上限；超出部分被丢弃（仍会读完，不让插件卡在写管道上）。
	maxLogLine = 8 << 10
	// maxStatusText 是插件可控的状态 / 错误文本进入日志与返回给调用方的错误前的长度上限。
	maxStatusText = 1024
)

// pump 逐行消费 r 直到 EOF，并对每行调用 emit。它必须一直读到管道关闭：子进程写满管道缓冲后会阻塞，
// 读取方一旦停止消费，子进程就会卡死在写操作上，所以超长行只保留前 max 字节，余下的读掉丢弃。
// 每行先把整串 secret（会话 Token）替换为 [REDACTED] 再截断；截断前多保留 len(secret) 字节，
// 保证跨过截断边界的 Token 也被完整识别并替换，而不是留下半截明文。
func pump(r io.Reader, max int, secret string, emit func(line string, truncated bool)) {
	br := bufio.NewReaderSize(r, readerBufSize)
	keep := max + len(secret)
	var (
		buf  []byte
		over bool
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

// finishLine 对一行文本脱敏并限制在 max 字节内（在 UTF-8 字符边界截断）。cut 为 true 表示 s 之后还有被丢弃的字节，
// 此时 s 的结尾可能是 Token 的前半截（无法被整串替换命中），先把结尾处的 Token 前缀去掉再截断。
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
		return trimPartialRune(s), true
	}
	return s, false
}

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

// sanitizeText 净化插件可控的文本：先整串脱敏 Token，再在 UTF-8 字符边界截到 maxStatusText 字节。
func sanitizeText(s, secret string) string {
	out, truncated := finishLine(s, maxStatusText, secret, false)
	if truncated {
		return out + truncatedMark
	}
	return out
}

// logEmitter 返回把一行输出转发到 logger 的 emit 函数；空行没有信息量，丢弃。
func logEmitter(logger *slog.Logger, stream string) func(string, bool) {
	return func(line string, truncated bool) {
		if line == "" && !truncated {
			return
		}
		if truncated {
			logger.Info("插件输出", "stream", stream, "line", line+truncatedMark, "truncated", true)
			return
		}
		logger.Info("插件输出", "stream", stream, "line", line)
	}
}
