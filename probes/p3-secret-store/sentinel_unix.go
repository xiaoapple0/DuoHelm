//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// writeSentinels 在锁定之前，经**每个候选自己的** Store 写入哨兵条目（accUnavail，值 sentinelValue），
// 并把成功写入的候选 ID 记入 P3_SENTINEL（逗号分隔）。
// 必须各写各的：不同候选在同一个密钥库里用不同的属性（schema）存条目，
// 例如 99designs/keyring 的 Secret Service 后端用自己的 profile 属性查找，看不到别人写的条目，
// 这时它“读不到”并不是把“被锁定”误报成“不存在”。
// 打不开（UnsupportedError）的候选跳过；某个候选写入失败只记入返回的说明，不终止（它的 locked 读取就不做哨兵判定）。
func writeSentinels(ctx context.Context) (string, error) {
	var written, notes []string
	for _, c := range candidates() {
		st, _, err := c.Open(ctx)
		var un *UnsupportedError
		if errors.As(err, &un) {
			continue
		}
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s 打开失败（%s）", c.ID, shorten(err.Error(), 80)))
			continue
		}
		_, err = withTimeout(defaultOpTimeout, func() error { return st.Set(accUnavail, []byte(sentinelValue)) })
		_ = st.Close()
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s 写哨兵失败（%s）", c.ID, shorten(err.Error(), 80)))
			continue
		}
		written = append(written, c.ID)
	}
	if len(written) == 0 {
		return "", fmt.Errorf("没有任何候选能写入哨兵条目：%s", strings.Join(notes, "；"))
	}
	if err := os.Setenv(envSentinel, strings.Join(written, ",")); err != nil {
		return "", err
	}
	msg := "已分别经各候选自己的接口写入哨兵条目：" + strings.Join(written, "、")
	if len(notes) > 0 {
		msg += "；未写入：" + strings.Join(notes, "；")
	}
	return msg, nil
}
