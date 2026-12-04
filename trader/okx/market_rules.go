package okx

import (
	"fmt"
	"nofx/trader/types"
)

// MarketRules supplies precision in the same base units as GetPositions.
// This optional reader does not opt OKX into Binance's managed entry protocol.
func (t *OKXTrader) MarketRules(symbol string) (*types.ManagedMarketRules, error) {
	i, err := t.getInstrument(symbol)
	if err != nil {
		return nil, err
	}
	if i.CtVal <= 0 || i.LotSz <= 0 || i.TickSz <= 0 {
		return nil, fmt.Errorf("incomplete market rules for %s", symbol)
	}
	status := ""
	if i.State == "live" {
		status = "TRADING"
	} else if i.State != "" {
		status = "OKX:" + i.State
	}
	step := types.SanitizeBaseQuantity(i.LotSz * i.CtVal)
	minimum := types.SanitizeBaseQuantity(i.MinSz * i.CtVal)
	return &types.ManagedMarketRules{
		Status: status, Symbol: symbol, PriceTick: i.TickSz,
		QuantityStep: step, MarketQuantityStep: step, MinQuantity: minimum, MarketMinQuantity: minimum,
		MarketMaxQuantity: types.SanitizeBaseQuantity(i.MaxMktSz * i.CtVal),
	}, nil
}
