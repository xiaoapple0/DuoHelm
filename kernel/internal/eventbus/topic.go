package eventbus

import "fmt"

// validTopic 报告 s 是否是合法 Topic：用 '.' 分隔的一个或多个段，每段以小写 ASCII 字母开头，
// 其后只含小写字母、数字与下划线；不允许空段（即不允许首尾的 '.' 或连续的 '..'）。
func validTopic(s string) bool {
	if s == "" {
		return false
	}
	segStart := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '.':
			if segStart { // 空段：开头、连续或结尾的 '.'
				return false
			}
			segStart = true
		case c >= 'a' && c <= 'z':
			segStart = false
		case (c >= '0' && c <= '9') || c == '_':
			if segStart { // 段首必须是字母
				return false
			}
		default:
			return false
		}
	}
	return !segStart
}

// matches 报告订阅前缀 prefix 是否匹配 topic：prefix 为空匹配全部；否则 topic 必须等于 prefix，
// 或以 prefix + "." 开头（即只在 '.' 边界上匹配，"scheduler" 不匹配 "schedulerx.a"）。
// 两个参数都必须已通过校验。
func matches(prefix, topic string) bool {
	if prefix == "" {
		return true
	}
	if len(topic) < len(prefix) || topic[:len(prefix)] != prefix {
		return false
	}
	return len(topic) == len(prefix) || topic[len(prefix)] == '.'
}

func mustTopic(topic string) {
	if !validTopic(topic) {
		panic(fmt.Sprintf("eventbus: 非法 Topic %q（须为用 '.' 分隔的小写标识，如 scheduler.run.finished）", topic))
	}
}

func mustPrefix(prefix string) {
	if prefix != "" && !validTopic(prefix) {
		panic(fmt.Sprintf("eventbus: 非法订阅前缀 %q（须为空串，或合法 Topic 的 '.' 段前缀，且不以 '.' 结尾）", prefix))
	}
}
