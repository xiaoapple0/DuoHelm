package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/99designs/keyring"
)

// 子进程（P3_ROLE=child）：只负责对一个候选、一种模式运行检查项，把每个结果作为一行 JSON 写到 stdout。
// 之所以用子进程：密钥库“挂起”必须能被量化（父进程设超时并强杀），而且命令行采样需要一个独立的被测进程。

const (
	envRole      = "P3_ROLE"
	envCandidate = "P3_CANDIDATE"
	envMode      = "P3_MODE"
	envMarker    = "P3_MARKER"
	envOpTimeout = "P3_OP_TIMEOUT"
	// envSentinel 是逗号分隔的候选 ID：locked 模式的准备阶段已经分别经这些候选自己的接口写入了哨兵条目（accUnavail，值 sentinelValue）。
	envSentinel   = "P3_SENTINEL"
	sentinelValue = "p3-sentinel-value"
)

// wire 是子进程到父进程的一行输出。
type wire struct {
	Event    string `json:"event"` // "start" | "result"
	UnixNano int64  `json:"unix_nano,omitempty"`
	Result
}

func runChild() int {
	cid, mode, marker := os.Getenv(envCandidate), os.Getenv(envMode), os.Getenv(envMarker)
	enc := json.NewEncoder(os.Stdout)
	_ = enc.Encode(wire{Event: "start", UnixNano: time.Now().UnixNano()})
	emit := func(r Result) {
		r.Candidate, r.Mode = cid, mode
		_ = enc.Encode(wire{Event: "result", Result: r})
	}
	cand, ok := findCandidate(cid)
	if !ok || marker == "" {
		fmt.Fprintf(os.Stderr, "子进程参数错误：candidate=%q marker 长度=%d\n", cid, len(marker))
		return 2
	}
	opTimeout := defaultOpTimeout
	if v := os.Getenv(envOpTimeout); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			opTimeout = d
		} else if n, err := strconv.Atoi(v); err == nil && n > 0 {
			opTimeout = time.Duration(n) * time.Second
		}
	}
	// 捕获标准库 log 与 99designs/keyring 的调试日志：它们不得出现密钥值（同时仍写到 stderr，由父进程再扫一遍）。
	logs := &syncBuffer{}
	log.SetOutput(io.MultiWriter(logs, os.Stderr))
	keyring.Debug = true

	s := &suite{cand: cand, mode: mode, marker: marker, opTimeout: opTimeout, emit: emit}
	switch mode {
	case "normal":
		s.checkCGO()
		if st, _, ok := s.open(); ok {
			s.runNormal(st)
			_ = st.Close()
		}
		s.checkLogLeak(logs)
	case "sweep":
		if st, _, ok := s.openQuiet(); ok {
			s.runSweep(st)
			_ = st.Close()
		}
	case "nobus", "locked":
		s.runUnavailable(opTimeout)
	default:
		fmt.Fprintf(os.Stderr, "未知模式 %q\n", mode)
		return 2
	}
	return 0
}

func (s *suite) checkLogLeak(logs *syncBuffer) {
	if n, ok := containsLeak(logs.String(), s.marker); ok {
		s.res("leak-log", StatusFail, "日志输出里含有密钥值（匹配 %q）", shorten(n, 20))
		return
	}
	s.res("leak-log", StatusPass, "标准库 log 与 keyring 调试日志（共 %d 字节）里没有密钥值", logs.Len())
}

// openQuiet 与 open 相同，但打不开（例如该平台没有可用后端）时按 SKIP 处理：sweep 对不可用的候选无事可做。
func (s *suite) openQuiet() (Store, string, bool) {
	st, info, err := s.cand.Open(context.Background())
	if err != nil {
		s.res("sweep", StatusSkip, "候选无法打开，没有可清理的存储：%s", shorten(err.Error(), 160))
		return nil, "", false
	}
	return st, info, true
}
