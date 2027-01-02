package universe

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const (
	// indexCSI300 是沪深 300 在行情库里的指数代码。
	indexCSI300 = "CSI300"
	// csi300Size 是沪深 300 的成分股只数；不是这个数的名单按不完整处理。
	csi300Size = 300
	// maxUpstreamRequests 是每次取数允许的来源请求次数；正常只需登录和查询两三次，余量留给重新登录。
	maxUpstreamRequests = 10
	// refreshHour 是每天的刷新界线（北京时间）：最近一次成功早于它就再取一次。
	refreshHour = 8
)

// beijing 是固定的 UTC+8。
var beijing = time.FixedZone("CST", 8*60*60)

// beijingDate 返回 t 对应的北京日期。
func beijingDate(t time.Time) civil.Date { return civil.DateOf(t.In(beijing)) }

// errDamaged 表示本地成分股名单内容不合法。它与读取出错不同：它可以从来源恢复，不拒绝启动。
var errDamaged = errors.New("universe: 本地成分股名单不合法")

// ConstituentSource 取指数成分股，由 history.Client 实现。它的调用必须响应 ctx 取消，并自带单次时限。
type ConstituentSource interface {
	ListIndexConstituents(ctx context.Context, req *historyv1.ListIndexConstituentsRequest) (*historyv1.ListIndexConstituentsResponse, error)
}

// indexList 是一份通过校验的成分股名单。
type indexList struct {
	symbols   []marketdata.Symbol // 按代码升序
	date      civil.Date
	fetchedAt time.Time
}

// checkIndex 校验一份名单：正好 300 只、不重复、都是沪深股票，来源日期合法且不晚于 today（北京日期）。
// 取到的数据与启动时读到的本地数据用同一套规则。错误里最多带一只代码，不带整份名单。
func checkIndex(codes []string, date string, today civil.Date) (indexList, error) {
	if len(codes) != csi300Size {
		return indexList{}, fmt.Errorf("成分股是 %d 只，应为 %d 只", len(codes), csi300Size)
	}
	symbols, err := parseSymbols(codes)
	if err != nil {
		return indexList{}, err
	}
	for _, s := range symbols {
		if s.Type() != marketdata.TypeStock {
			return indexList{}, fmt.Errorf("成分股里有非股票 %s", s)
		}
	}
	if symbols = normalize(symbols); len(symbols) != csi300Size {
		return indexList{}, errors.New("成分股有重复")
	}
	t, err := time.Parse(time.DateOnly, date)
	if err != nil || !civil.DateOf(t).IsValid() {
		return indexList{}, fmt.Errorf("名单日期 %q 不合法", date)
	}
	d := civil.DateOf(t)
	if d.Compare(today) > 0 {
		return indexList{}, fmt.Errorf("名单日期 %s 晚于今天 %s", d, today)
	}
	return indexList{symbols: symbols, date: d}, nil
}

// loadIndex 读出并校验本地名单。没有数据返回 (nil, nil)；内容不合法返回包装了 errDamaged 的错误；
// 其他错误是读取出错，内容未知。
func loadIndex(ctx context.Context, db *sql.DB, today civil.Date) (*indexList, error) {
	var date string
	var fetchedNs int64
	headerErr := db.QueryRowContext(ctx, `SELECT source_date, fetched_at_ns FROM index_snapshot WHERE index_code = ?`, indexCSI300).
		Scan(&date, &fetchedNs)
	if headerErr != nil && !errors.Is(headerErr, sql.ErrNoRows) {
		return nil, fmt.Errorf("universe: 读取成分股快照: %w", headerErr)
	}
	rows, err := db.QueryContext(ctx, `SELECT symbol FROM index_constituent WHERE index_code = ?`, indexCSI300)
	if err != nil {
		return nil, fmt.Errorf("universe: 读取成分股: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var codes []string
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, fmt.Errorf("universe: 读取成分股: %w", err)
		}
		codes = append(codes, code)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("universe: 读取成分股: %w", err)
	}
	if headerErr != nil {
		if len(codes) == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("%w：有成分股但没有快照记录", errDamaged)
	}
	list, err := checkIndex(codes, date, today)
	if err != nil {
		return nil, fmt.Errorf("%w：%w", errDamaged, err)
	}
	list.fetchedAt = time.Unix(0, fetchedNs)
	return &list, nil
}

// saveIndex 在一个行情库写事务里整体替换名单。
func saveIndex(ctx context.Context, market *store.Market, list indexList) error {
	return market.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM index_constituent WHERE index_code = ?`, indexCSI300); err != nil {
			return fmt.Errorf("universe: 删除旧成分股: %w", err)
		}
		for _, s := range list.symbols {
			if _, err := tx.ExecContext(ctx, `INSERT INTO index_constituent (index_code, symbol) VALUES (?, ?)`, indexCSI300, s.String()); err != nil {
				return fmt.Errorf("universe: 写入成分股: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO index_snapshot (index_code, source_date, fetched_at_ns) VALUES (?, ?, ?)
			 ON CONFLICT (index_code) DO UPDATE SET source_date = excluded.source_date, fetched_at_ns = excluded.fetched_at_ns`,
			indexCSI300, list.date.String(), list.fetchedAt.UnixNano()); err != nil {
			return fmt.Errorf("universe: 写入成分股快照: %w", err)
		}
		return nil
	})
}

// refreshDue 判断现在是否该取一次：没有可用名单、取得时间晚于当前时间（系统时间被改过），或最近一次成功早于
// 最近的北京时间 08:00。
func refreshDue(now time.Time, ready bool, fetchedAt time.Time) bool {
	if !ready || fetchedAt.After(now) {
		return true
	}
	local := now.In(beijing)
	boundary := time.Date(local.Year(), local.Month(), local.Day(), refreshHour, 0, 0, 0, beijing)
	if local.Before(boundary) {
		boundary = boundary.AddDate(0, 0, -1)
	}
	return fetchedAt.Before(boundary)
}

// run 是刷新协程：启动后立即检查一次，之后每收到一次 Tick 检查一次。
func (s *Service) run() {
	defer close(s.done)
	for s.refresh() {
		select {
		case <-s.closing.Done():
			return
		case _, ok := <-s.tick:
			if !ok {
				return
			}
		}
	}
}

// refresh 在需要时取一次成分股。失败不分类：保留旧名单，等下一次 Tick。返回 false 表示刷新协程应当结束。
func (s *Service) refresh() bool {
	if s.closing.Err() != nil {
		return false
	}
	old, _ := s.Current()
	if !refreshDue(s.now(), old.IndexReady, old.IndexFetchedAt) {
		return true
	}
	resp, err := s.source.ListIndexConstituents(s.closing, &historyv1.ListIndexConstituentsRequest{
		Index: historyv1.Index_INDEX_CSI300, MaxUpstreamRequests: maxUpstreamRequests,
	})
	if s.closing.Err() != nil || errors.Is(err, history.ErrClosed) {
		return false
	}
	if err != nil {
		return s.refreshFailed(old, err)
	}
	now := s.now()
	list, err := checkIndex(resp.GetSymbols(), resp.GetUpdateDate(), beijingDate(now))
	if err != nil {
		return s.refreshFailed(old, fmt.Errorf("来源返回的名单不合法: %w", err))
	}
	// 只与通过校验的本地名单比较日期：本地内容不合法时 IndexReady 为假，不比较，才能从来源恢复。
	if old.IndexReady && list.date.Compare(old.IndexDate) < 0 {
		return s.refreshFailed(old, fmt.Errorf("来源返回的名单日期 %s 早于本地的 %s", list.date, old.IndexDate))
	}
	list.fetchedAt = now
	if err := saveIndex(s.closing, s.market, list); err != nil {
		if s.closing.Err() != nil {
			return false
		}
		return s.refreshFailed(old, err)
	}
	s.publish(func(v *Snapshot) {
		v.IndexReady, v.Index, v.IndexDate, v.IndexFetchedAt = true, list.symbols, list.date, list.fetchedAt
	})
	s.logger.Info("universe: 沪深 300 成分股已取得", "date", list.date.String())
	return true
}

// refreshFailed 记一条警告，写明是否还有旧名单可用。恒返回 true。
func (s *Service) refreshFailed(old Snapshot, err error) bool {
	if old.IndexReady {
		s.logger.Warn("universe: 取沪深 300 成分股失败，继续使用旧名单", "old_date", old.IndexDate.String(), "error", err)
	} else {
		s.logger.Warn("universe: 取沪深 300 成分股失败，没有可用的名单", "error", err)
	}
	return true
}
