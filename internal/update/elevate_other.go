//go:build !windows

package update

import "context"

// elevatedFallback 在非 Windows 平台上恒不处理：提权回退只服务 NSIS 安装包。
func elevatedFallback(context.Context, Command, error) ([]byte, bool, error) { return nil, false, nil }
