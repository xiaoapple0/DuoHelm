//go:build !linux && !darwin

package main

// 其他平台（Windows）没有可从外部锁定的密钥库：凭据管理器的数据由登录会话的 DPAPI 保护，没有“锁定”状态。
func prepareLocked() (string, error) { return "", errLockNotApplicable }
