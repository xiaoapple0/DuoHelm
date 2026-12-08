//go:build linux

package main

import (
	"context"
	"os"
	"time"
)

// prepareLocked 把当前会话的默认 Secret Service 集合锁住，返回对此的说明。
// 只允许在一次性 runner 会话里运行（P3_ALLOW_LOCK=1）：锁住后没有 UI 就无法解锁，绝不能对开发者的真实登录钥匙串做这件事。
func prepareLocked() (string, error) {
	if os.Getenv("P3_ALLOW_LOCK") != "1" {
		return "", errLockRefused
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// 先经各候选自己的接口写入哨兵条目：锁定后读它，才能分辨“报告被锁定”与“把已存在的条目误报成不存在”。
	note, err := writeSentinels(ctx)
	if err != nil {
		return "", err
	}
	if err := lockDefaultCollection(ctx); err != nil {
		return "", err
	}
	return note + "；并经 Secret Service Lock 锁定默认集合（会话内无法解锁）", nil
}
