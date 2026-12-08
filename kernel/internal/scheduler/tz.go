package scheduler

import (
	"fmt"
	"sync"
	"time"
	// 嵌入 IANA 时区数据库：没有系统时区数据的系统（如 Windows）上 Asia/Shanghai 也必须可用。
	// guard_test.go 检查本包保留了这一导入。
	_ "time/tzdata"
)

// ExchangeTimeZone 是交易所时刻与“自然日”所用的时区名。
const ExchangeTimeZone = "Asia/Shanghai"

var (
	locOnce sync.Once
	loc     *time.Location
	locErr  error
)

// Location 返回 Asia/Shanghai 时区。加载结果在进程内缓存（成功或失败均如此）；
// 加载失败返回错误，调用方必须按 fail-closed 处理，不得退回 UTC 或本地时区。
func Location() (*time.Location, error) {
	locOnce.Do(func() {
		l, err := time.LoadLocation(ExchangeTimeZone)
		if err != nil {
			locErr = fmt.Errorf("scheduler: 加载时区 %s: %w", ExchangeTimeZone, err)
			return
		}
		loc = l
	})
	return loc, locErr
}
