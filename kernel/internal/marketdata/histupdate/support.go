package histupdate

import "github.com/xiaoapple0/duohelm/kernel/internal/marketdata"

type unsupportedKey struct {
	exchange marketdata.Exchange
	typ      marketdata.SecurityType
	kind     Kind
}

const (
	reasonETFFactor     = "ETF 的复权因子来源数据的基数不符合契约（159919 首个因子不是从 1 开始），插件未开放"
	reasonSZStockFactor = "深市股票复权因子的基数未核对，插件未开放"
)

// unsupportedTable 是不请求的组合。它与 plugins/baostock/duohelm_baostock/service.py 的 _source_code 必须两边
// 一起改：只改插件会静默不取，只改这张表会每晚失败并扣请求次数。从表中删除一项后，这类证券没有进度，会自动按
// 首次范围取数，不需要迁移。
var unsupportedTable = map[unsupportedKey]string{
	{marketdata.ExchangeSH, marketdata.TypeETF, KindAdjustFactor}:   reasonETFFactor,
	{marketdata.ExchangeSZ, marketdata.TypeETF, KindAdjustFactor}:   reasonETFFactor,
	{marketdata.ExchangeSZ, marketdata.TypeStock, KindAdjustFactor}: reasonSZStockFactor,
}

// Unsupported 报告 sym 的 kind 类数据是否不请求，并给出原因。它不校验参数：无效的证券或类别返回 ("", false)。
func Unsupported(sym marketdata.Symbol, kind Kind) (reason string, unsupported bool) {
	reason, unsupported = unsupportedTable[unsupportedKey{sym.Exchange(), sym.Type(), kind}]
	return reason, unsupported
}
