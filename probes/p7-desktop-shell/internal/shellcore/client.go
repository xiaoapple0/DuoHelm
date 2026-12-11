// Package shellcore 是外壳里与 GUI 无关的部分：探测 / 拉起模拟内核、事件日志。
// 它不依赖 Wails 与 CGO，所以能在任何平台上用普通 go test 测试。
package shellcore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/mockdaemon"
)

// ErrRefused 表示回环端口上没有任何进程在监听（连接被拒）——这是“内核已不存在”的唯一确定证据。
// 超时、非 200 响应、响应内容不对都是“状态未知”，不得当作内核已死。
var ErrRefused = errors.New("连接被拒")

// probeTimeout 要大于 Windows 向已关闭回环端口发起连接时 SYN 重试的耗时（实测约 2 秒），
// 否则“连接被拒”会被误判成“超时 = 状态未知”，残留的状态文件永远不会被识别。
const probeTimeout = 5 * time.Second

// probeClient 显式禁用环境代理：回环请求不得经过 HTTP_PROXY。
var probeClient = &http.Client{
	Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
	Timeout:   probeTimeout,
}

// Probe 用状态文件里的地址与 Token 调一次 GetStatus，返回对端报告的 epoch。
// 对端 epoch 与状态文件不一致视为错误（状态文件指向的不是同一个实例）。
func Probe(ctx context.Context, st apistate.State) (uint64, error) {
	// 纵深防御：Probe 会把 Token 发往 st.Addr，调用方即使绕过 apistate.Read 也不能把 Token 发往非回环地址。
	if err := st.Validate(); err != nil {
		return 0, fmt.Errorf("状态不合规，拒绝发送 Token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+st.Addr+mockdaemon.GetStatusPath, bytes.NewReader([]byte("{}")))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+st.Token)
	resp, err := probeClient.Do(req)
	if err != nil {
		if isConnRefused(err) {
			return 0, fmt.Errorf("%w: %v", ErrRefused, err)
		}
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("GetStatus 返回 HTTP %d: %.200s", resp.StatusCode, body)
	}
	var out struct {
		Version string `json:"version"`
		Epoch   uint64 `json:"epoch"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Version != "probe" || out.Epoch == 0 {
		return 0, fmt.Errorf("GetStatus 响应不合规: %.200s", body)
	}
	if out.Epoch != st.Epoch {
		return out.Epoch, fmt.Errorf("epoch 不一致：状态文件 %d，实际 %d", st.Epoch, out.Epoch)
	}
	return out.Epoch, nil
}
