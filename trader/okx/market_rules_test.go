package okx

import "testing"

func TestMarketRulesUsesExchangeState(t *testing.T) {
	for _, tc := range []struct{ state, want string }{{"live", "TRADING"}, {"suspend", "OKX:suspend"}, {"preopen", "OKX:preopen"}, {"", ""}, {"TRADING", "OKX:TRADING"}} {
		t.Run(tc.state, func(t *testing.T) {
			exchange := newTestOKXTrader(&recordingTransport{instrumentState: tc.state}, true)
			got, err := exchange.MarketRules("BTCUSDT")
			if err != nil || got.Status != tc.want || got.PriceTick != 0.1 || got.QuantityStep != 0.01 {
				t.Fatalf("rules=%+v error=%v", got, err)
			}
		})
	}
}
