//go:build darwin

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"
)

// prepareLocked 锁住工作流准备的临时钥匙串（环境变量 P3_KEYCHAIN 给出路径，且需 P3_ALLOW_LOCK=1），
// 绝不锁用户真实的登录钥匙串。
func prepareLocked() (string, error) {
	kc := os.Getenv("P3_KEYCHAIN")
	if os.Getenv("P3_ALLOW_LOCK") != "1" || kc == "" {
		return "", errLockRefused
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// 先经各候选自己的接口写入哨兵条目（值只是固定的测试串，不是凭据）：锁定后读它，才能分辨“报告被锁定”与“把已存在的条目误报成不存在”。
	note, err := writeSentinels(ctx)
	if err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, "/usr/bin/security", "lock-keychain", kc).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("security lock-keychain 失败：%v：%s", err, out)
	}
	return note + "；并用 security lock-keychain 锁定临时钥匙串", nil
}
