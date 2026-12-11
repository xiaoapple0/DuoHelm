package shellcore

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// EventsFile 是外壳写在 --state-dir 下的事件日志（JSON Lines）。
// 自动化检查靠它判断“外壳做了什么”（拉起的方式、是否复用、第二实例是否被转交），GUI 起不来与脱离失败也能在其中分开。
const EventsFile = "shell-events.jsonl"

// EventLog 是并发安全的事件日志；nil 值是无操作的日志。
type EventLog struct {
	mu   sync.Mutex
	path string
}

// NewEventLog 返回写入 dir/EventsFile 的日志。
func NewEventLog(dir string) *EventLog { return &EventLog{path: filepath.Join(dir, EventsFile)} }

// Emit 追加一行事件；写失败只丢弃，不影响外壳。
func (l *EventLog) Emit(event string, kv map[string]any) {
	if l == nil {
		return
	}
	rec := map[string]any{"ts": time.Now().UTC().Format(time.RFC3339Nano), "pid": os.Getpid(), "event": event}
	for k, v := range kv {
		rec[k] = v
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(raw, '\n'))
	_ = f.Close()
}

// ReadEvents 读回 dir 下事件日志里的全部记录；文件还不存在返回空；出现非 JSON 行返回错误（不静默跳过）。
func ReadEvents(dir string) ([]map[string]any, error) {
	f, err := os.Open(filepath.Join(dir, EventsFile))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, sc.Err()
}
