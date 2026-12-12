package shellcore

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// 探针专用的同源接口（由外壳自己处理，不转发给内核）。页面用它读取运行参数，并把自己观察到的结果交给外壳落盘，
// 供自动化检查读取——页面里的状态（收到事件的时刻、缺口、新实例次数、Token 是否可见）只有页面自己看得到。
const (
	ProbeInfoPath   = "/probe/info"
	ProbeReportPath = "/probe/report"
	maxReportBytes  = 512 << 10
)

// ProbeAPI 提供 /probe/info 与 /probe/report。
type ProbeAPI struct {
	Mode        string // "wails"（Wails 自定义协议）或 "loopback"（回环 HTTP 服务）
	Proxy       *Proxy
	Log         *EventLog
	ReportEvery time.Duration // 页面上报间隔；0 表示不上报
}

func (a *ProbeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case ProbeInfoPath:
		if r.Method != http.MethodGet {
			http.Error(w, "只接受 GET", http.StatusMethodNotAllowed)
			return
		}
		// 窗口与内核的拉起并发进行：页面先于内核就绪来取地址时，跨源检查会拿到空地址。这里先确保内核已就绪再回答；
		// 拉起失败就如实返回空地址，由页面一侧判“没有测成”，不能让它拿着空地址去测。
		st := a.Proxy.Target()
		if st.Addr == "" {
			if _, err := a.Proxy.Ensure(r.Context()); err == nil {
				st = a.Proxy.Target()
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"mode": a.Mode, "kernelAddr": st.Addr, "reportMs": a.ReportEvery.Milliseconds()})
	case ProbeReportPath:
		a.report(w, r)
	default:
		http.NotFound(w, r)
	}
}

// report 接收页面上报：{"kind":…, "stats":{…}, "dump":"页面 JS 能读到的全部字符串"}。
// 外壳用 dump 判断页面是否读到过任何 Token，并把 stats 连同判定写进事件日志；dump 本身不落盘。
func (a *ProbeAPI) report(w http.ResponseWriter, r *http.Request) {
	if a.ReportEvery <= 0 || r.Method != http.MethodPost {
		http.Error(w, "未启用或方法不对", http.StatusNotFound)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxReportBytes))
	var rep struct {
		Kind  string          `json:"kind"`
		Stats json.RawMessage `json:"stats"`
		Dump  string          `json:"dump"`
	}
	if err != nil || json.Unmarshal(raw, &rep) != nil || rep.Kind == "" || len(rep.Stats) == 0 {
		http.Error(w, "上报格式不对", http.StatusBadRequest)
		return
	}
	visible := false
	for _, t := range a.Proxy.Tokens() {
		if strings.Contains(rep.Dump, t) {
			visible = true
		}
	}
	a.Log.Emit("page-report", map[string]any{"kind": rep.Kind, "stats": rep.Stats, "token_visible": visible, "dump_bytes": len(rep.Dump)})
	w.WriteHeader(http.StatusNoContent)
}

// NewMux 组装外壳对页面提供的全部同源路径：/api/ 反向代理到内核，/probe/ 是探针接口，其余是静态页面。
func NewMux(static http.Handler, proxy *Proxy, probe *ProbeAPI) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(APIPrefix, proxy)
	mux.Handle("/probe/", probe)
	mux.Handle("/", static)
	return mux
}
