package copytrader

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"nofx/store"
	"nofx/trader/types"
)

type provisionalFixture struct {
	Name        string          `json:"name"`
	Content     string          `json:"content"`
	Route       string          `json:"route"`
	Model       json.RawMessage `json:"model"`
	Pct0Reject  string          `json:"pct0_reject"`
	Pct3Reject  string          `json:"pct3_reject"`
	Provisional []string        `json:"provisional"`
	Stopped     []string        `json:"stopped"`
}

func loadProvisionalFixtures(t *testing.T) []provisionalFixture {
	t.Helper()
	data, err := os.ReadFile("../testdata/copytrading/alwayswin_provisional_regressions.json")
	require.NoError(t, err)
	var rows []provisionalFixture
	require.NoError(t, json.Unmarshal(data, &rows))
	require.NotEmpty(t, rows)
	return rows
}

// 1. The interpretation gate: pct 0 is the unchanged hard-stop rule; pct 3
// lets only a fully evidenced stop-less OPEN through, flagged ProvisionalStop.
func TestAlwayswinProvisionalInterpretation(t *testing.T) {
	for _, pct := range []float64{0, 3} {
		for i, f := range loadProvisionalFixtures(t) {
			e, llm, st := alwayswinAIEngine(t, true)
			e.cfg.AlwayswinProvisionalSLPct = pct
			msg := &store.DiscordMessage{ChannelID: "chan-1", AuthorID: "alwayswin", MessageID: fmt.Sprintf("p%d", i), Content: f.Content, MessageTimestamp: time.Date(2026, 12, 9, 1, i, 0, 0, time.UTC)}
			_, err := st.DiscordMessage().Upsert(msg)
			require.NoError(t, err)
			llm.response = string(f.Model)
			got, _, _, err := e.interpret("test", "", msg, false, true)
			require.NoError(t, err, f.Name)
			if f.Route == "spot" {
				require.Zero(t, llm.calls, f.Name)
			} else {
				require.Equal(t, 1, llm.calls, f.Name)
			}
			// The stored reading is what execution consumes after a restart.
			b, _ := json.Marshal(got)
			restored, err := ParseInterpretation(string(b))
			require.NoError(t, err)
			var provisional, stopped, reasons []string
			for _, ins := range restored.Flatten() {
				if !ins.IsActionable() {
					reasons = append(reasons, ins.Reasoning)
					continue
				}
				if ins.ProvisionalStop {
					require.Empty(t, ins.StopLossLevels, f.Name)
					provisional = append(provisional, ins.Symbol)
				} else {
					require.Len(t, ins.StopLossLevels, 1, f.Name)
					stopped = append(stopped, ins.Symbol)
				}
			}
			reject := f.Pct3Reject
			want := f.Provisional
			if pct == 0 {
				reject, want = f.Pct0Reject, nil
			}
			if reject != "" {
				require.Empty(t, provisional, f.Name)
				require.Empty(t, stopped, f.Name)
				require.Contains(t, strings.Join(reasons, " | "), reject, f.Name)
				continue
			}
			require.Equal(t, want, provisional, "%s pct=%g", f.Name, pct)
			require.Equal(t, f.Stopped, stopped, f.Name)
		}
	}
}

func TestAlwayswinProvisionalConfig(t *testing.T) {
	cfg := DefaultCopyTradingConfig()
	cfg.PrimaryChannelID = "123"
	cfg.InterpretationProfile = alwayswinProfile
	require.NotContains(t, cfg.MessageRules().Snapshot(), "provisional", "unset keeps old snapshots byte-identical")
	cfg.AlwayswinProvisionalSLPct = 3
	require.ErrorContains(t, cfg.Validate(), "Alwayswin AI")
	cfg.AlwayswinAI = true
	require.NoError(t, cfg.Validate())
	require.Contains(t, cfg.MessageRules().Snapshot(), `"alwayswin_provisional_sl_pct":3`)
	for _, bad := range []float64{-1, 10.5, math.NaN(), math.Inf(1)} {
		cfg.AlwayswinProvisionalSLPct = bad
		require.Error(t, cfg.Validate(), bad)
	}
	cfg.AlwayswinProvisionalSLPct = 10
	require.NoError(t, cfg.Validate())
	for minutes, ok := range map[int]bool{0: true, 1: true, 240: true, -1: false, 241: false} {
		cfg.AlwayswinProvisionalAlertMinutes = minutes
		require.Equal(t, ok, cfg.Validate() == nil, minutes)
	}
	// A frozen snapshot outside the range is refused.
	e, _, st := alwayswinAIEngine(t, true)
	sig := &store.CopyTradeSignal{ID: "sig-bad", TraderID: e.traderID, ChannelID: "chan-1", MessageID: "m", RulesSnapshotJSON: `{"version":4,"interpretation_profile":"alwayswin_v1","default_reduce_ratio":50,"alwayswin_provisional_sl_pct":12}`}
	require.NoError(t, st.CopyTrade().CreateSignal(sig))
	_, err := e.rulesForSignal("sig-bad")
	require.Error(t, err)
}

// seqVenue records the order of stop and order submissions.
type seqVenue struct {
	*preciseStopVenue
	log        []string
	failReduce bool
}

func (v *seqVenue) SetManagedStopLoss(symbol, side string, qty, price float64, id string) error {
	v.log = append(v.log, fmt.Sprintf("stop %.8g x %.8g", price, qty))
	return v.preciseStopVenue.SetManagedStopLoss(symbol, side, qty, price, id)
}

func (v *seqVenue) SubmitManagedOrder(r *types.ManagedOrderRequest) (*types.ManagedOrderResult, error) {
	if r.ReduceOnly {
		v.log = append(v.log, fmt.Sprintf("reduce %.8g", r.Quantity))
		if v.failReduce {
			v.calls = append(v.calls, *r)
			return nil, types.ErrManagedOrderRejected
		}
	} else {
		v.log = append(v.log, fmt.Sprintf("%s %s %.8g", r.Type, r.PositionSide, r.Quantity))
	}
	return v.preciseStopVenue.SubmitManagedOrder(r)
}

type sentMail struct{ subject, body string }

// stubProvisionalMail replaces the SMTP hooks for one test.
func stubProvisionalMail(t *testing.T, enabled bool, fail *bool) *[]sentMail {
	t.Helper()
	var sent []sentMail
	oldSend, oldEnabled := sendProvisionalAlert, provisionalEmailEnabled
	t.Cleanup(func() { sendProvisionalAlert, provisionalEmailEnabled = oldSend, oldEnabled })
	provisionalEmailEnabled = func(*store.Store) (bool, error) { return enabled, nil }
	sendProvisionalAlert = func(_ *store.Store, subject, body string) error {
		if fail != nil && *fail {
			return errors.New("smtp down")
		}
		sent = append(sent, sentMail{subject, body})
		return nil
	}
	return &sent
}

func provisionalEngine(t *testing.T, market float64) (*Engine, *seqVenue, *fixtureLLM, *store.Store) {
	t.Helper()
	return provisionalEngineOn(t, newTestStore(t), market)
}

func provisionalEngineOn(t *testing.T, st *store.Store, market float64) (*Engine, *seqVenue, *fixtureLLM, *store.Store) {
	t.Helper()
	v := &seqVenue{preciseStopVenue: &preciseStopVenue{managedVenue: newManagedVenue()}}
	v.market = market
	cfg := DefaultCopyTradingConfig()
	cfg.PrimaryChannelID = "chan-1"
	cfg.InterpretationProfile = alwayswinProfile
	cfg.ParseImages, cfg.SendPositionSnapshot, cfg.SignalContextEnabled = false, false, false
	cfg.AlwayswinAI = true
	cfg.AlwayswinProvisionalSLPct = 3
	cfg.RiskAmountUSD = 150
	valid := cfg
	valid.PrimaryChannelID = "123"
	require.NoError(t, valid.Validate())
	llm := &fixtureLLM{}
	e := NewEngine(EngineParams{TraderID: "trader-1", TraderName: "AW", Store: st, Exchange: v, Config: &cfg, LLM: llm})
	return e, v, llm, st
}

var provisionalSeq int

func postAlwayswin(t *testing.T, e *Engine, st *store.Store, llm *fixtureLLM, body, model string) *store.CopyTradeSignal {
	t.Helper()
	provisionalSeq++
	msg := &store.DiscordMessage{ChannelID: "chan-1", AuthorID: "alwayswin", MessageID: fmt.Sprintf("aw-%d", provisionalSeq), Content: body, MessageTimestamp: time.Now().UTC()}
	_, err := st.DiscordMessage().Upsert(msg)
	require.NoError(t, err)
	llm.response = model
	require.NoError(t, e.HandleMessage(msg, false))
	sig, err := st.CopyTrade().LatestSignal(e.traderID, msg.MessageID, msg.Revision)
	require.NoError(t, err)
	return sig
}

func openText(direction string) string {
	if direction == "SHORT" {
		return "Short $BTC"
	}
	return "Long $BTC"
}

func openModel(direction, entry string) string {
	return `{"classification":"SIGNAL","action":"OPEN","symbol":"BTC","direction":"` + direction + `","entry_orders":[` + entry + `],"action_evidence":{"source_id":"body","text":"` + openText(direction) + `"},"reasoning":"Enter now."}`
}

const marketEntry = `{"order_type":"MARKET","price":{"type":"MARKET"}}`

func slModel(price float64) string {
	return fmt.Sprintf(`{"classification":"SIGNAL","action":"UPDATE_SL","symbol":"BTC","stop_loss_levels":[{"price":{"type":"FIXED","price":%g}}],"action_evidence":{"source_id":"body","text":"Sl $BTC %g"},"price_evidence":[{"role":"sl","price":%g,"source_id":"body","detail":"Sl $BTC %g"}],"reasoning":"Stop."}`, price, price, price, price)
}

func onlyContext(t *testing.T, st *store.Store, e *Engine) *store.CopyTradeContext {
	t.Helper()
	ctxs, err := st.CopyTrade().GetActiveContexts(e.traderID)
	require.NoError(t, err)
	require.Len(t, ctxs, 1)
	return ctxs[0]
}

func stopOrders(v *seqVenue) []types.OpenOrder {
	var out []types.OpenOrder
	for _, o := range v.openOrders {
		if isStopOrder(o) {
			out = append(out, o)
		}
	}
	return out
}

func eventMessages(t *testing.T, st *store.Store, level string) string {
	t.Helper()
	evs, err := st.CopyTrade().GetEventsByTrader("trader-1", time.Time{}, time.Time{}, 1000, 0)
	require.NoError(t, err)
	var out []string
	for _, ev := range evs {
		if level == "" || ev.Level == level {
			out = append(out, ev.Message)
		}
	}
	return strings.Join(out, "\n")
}

// 2. Market long at 50000, pct 3: stop 48500, quantity risk/1500, stop at the venue.
func TestAlwayswinProvisionalMarketOpen(t *testing.T) {
	for _, tc := range []struct {
		direction string
		stop      float64
	}{{"LONG", 48500}, {"SHORT", 51500}} {
		t.Run(tc.direction, func(t *testing.T) {
			stubProvisionalMail(t, true, nil)
			e, v, llm, st := provisionalEngine(t, 50000)
			sig := postAlwayswin(t, e, st, llm, openText(tc.direction), openModel(tc.direction, marketEntry))
			require.Equal(t, store.SignalStatusExecuted, sig.Status, sig.SkipReason+" "+sig.ErrorMessage)
			ctx := onlyContext(t, st, e)
			require.True(t, ctx.ProvisionalStop)
			require.Nil(t, ctx.ProvisionalAlertedAt)
			require.Equal(t, tc.stop, ctx.StopLossPrice)
			require.InDelta(t, 0.1, ctx.Quantity, 1e-12) // 150 / 1500
			stops := stopOrders(v)
			require.Len(t, stops, 1)
			require.Equal(t, tc.stop, stops[0].StopPrice)
			require.Equal(t, tc.direction, stops[0].PositionSide)
			require.Contains(t, eventMessages(t, st, ""), fmt.Sprintf("临时止损 %g（3%%", tc.stop))
			require.Contains(t, eventMessages(t, st, ""), "等待作者补充止损")
		})
	}
}

// 2. A limit entry takes its limit price as the reference; the pending entry
// then receives the author's stop without being touched.
func TestAlwayswinProvisionalLimitEntry(t *testing.T) {
	sent := stubProvisionalMail(t, true, nil)
	e, v, llm, st := provisionalEngine(t, 50000)
	model := `{"classification":"SIGNAL","action":"OPEN","symbol":"BTC","direction":"LONG","entry_orders":[{"order_type":"LIMIT","price":{"type":"FIXED","price":49000}}],"action_evidence":{"source_id":"body","text":"$BTC long at 49000"},"price_evidence":[{"role":"entry","price":49000,"source_id":"body","detail":"at 49000"}],"reasoning":"Limit."}`
	sig := postAlwayswin(t, e, st, llm, "$BTC long at 49000", model)
	require.Equal(t, store.SignalStatusExecuted, sig.Status, sig.SkipReason+" "+sig.ErrorMessage)
	ctx := onlyContext(t, st, e)
	require.Equal(t, string(StateEntryPending), ctx.State)
	require.True(t, ctx.ProvisionalStop)
	require.Equal(t, 47530.0, ctx.StopLossPrice) // 49000 * 0.97
	entries := entryCalls(v.managedVenue)
	require.Len(t, entries, 1)
	require.Equal(t, "LIMIT", entries[0].Type)
	require.Equal(t, 0.102, entries[0].Quantity) // 150 / 1470, floored

	// Author stop further away while nothing is filled: stop recorded, flag
	// cleared, the working entry untouched, user warned (risk > 1.5x).
	sig = postAlwayswin(t, e, st, llm, "Sl $BTC 45000", slModel(45000))
	require.Equal(t, store.SignalStatusExecuted, sig.Status, sig.SkipReason+" "+sig.ErrorMessage)
	ctx = onlyContext(t, st, e)
	require.False(t, ctx.ProvisionalStop)
	require.Equal(t, 45000.0, ctx.StopLossPrice)
	require.Equal(t, string(StateEntryPending), ctx.State)
	require.True(t, ctx.EntryWorking)
	require.False(t, ctx.EntryDisabled)
	for _, o := range v.orders {
		if o.Type == "LIMIT" {
			require.Equal(t, "NEW", o.Status, "pending entry never cancelled")
		}
	}
	require.Len(t, entryCalls(v.managedVenue), 1)
	require.Len(t, *sent, 1)
	require.Equal(t, "[跟单] AW BTCUSDT 作者止损更远，风险超出，请手动处理", (*sent)[0].subject)
	require.Contains(t, eventMessages(t, st, "warn"), "作者止损更远")
}

// 3. A closer author stop replaces the provisional one; no reduction.
func TestAlwayswinProvisionalCloserStop(t *testing.T) {
	sent := stubProvisionalMail(t, true, nil)
	e, v, llm, st := provisionalEngine(t, 50000)
	postAlwayswin(t, e, st, llm, "Long $BTC", openModel("LONG", marketEntry))
	sig := postAlwayswin(t, e, st, llm, "Sl $BTC 49000", slModel(49000))
	require.Equal(t, store.SignalStatusExecuted, sig.Status, sig.SkipReason+" "+sig.ErrorMessage)
	ctx := onlyContext(t, st, e)
	require.False(t, ctx.ProvisionalStop)
	require.Equal(t, 49000.0, ctx.StopLossPrice)
	stops := stopOrders(v)
	require.Len(t, stops, 1)
	require.Equal(t, 49000.0, stops[0].StopPrice)
	require.InDelta(t, 0.1, v.qty, 1e-12, "no reduction and no addition")
	for _, l := range v.log {
		require.False(t, strings.HasPrefix(l, "reduce"), v.log)
	}
	require.Empty(t, *sent)
	require.Contains(t, eventMessages(t, st, ""), "仓位不调整")
}

// 3. A further author stop is applied first, then the position is trimmed
// back to the risk budget.
func TestAlwayswinProvisionalFurtherStopRebalances(t *testing.T) {
	sent := stubProvisionalMail(t, true, nil)
	e, v, llm, st := provisionalEngine(t, 50000)
	postAlwayswin(t, e, st, llm, "Long $BTC", openModel("LONG", marketEntry))
	sig := postAlwayswin(t, e, st, llm, "Sl $BTC 46000", slModel(46000))
	require.Equal(t, store.SignalStatusExecuted, sig.Status, sig.SkipReason+" "+sig.ErrorMessage)
	ctx, err := st.CopyTrade().GetContext(onlyContext(t, st, e).ID)
	require.NoError(t, err)
	require.False(t, ctx.ProvisionalStop)
	require.Equal(t, 46000.0, ctx.StopLossPrice)
	// risk 0.1 * 4000 = 400 = 2.67x of 150: reduce 0.1 * (1 - 150/400) = 0.0625 -> 0.062.
	require.InDelta(t, 0.038, v.qty, 1e-9)
	require.InDelta(t, 0.038*4000, v.qty*(50000-46000), 1e-6)
	stopAt, reduceAt := -1, -1
	for i, l := range v.log {
		if strings.HasPrefix(l, "stop 46000") && stopAt < 0 {
			stopAt = i
		}
		if l == "reduce 0.062" {
			reduceAt = i
		}
	}
	require.True(t, stopAt >= 0 && reduceAt > stopAt, "stop before reduction: %v", v.log)
	stops := stopOrders(v)
	require.Len(t, stops, 1)
	require.Equal(t, 46000.0, stops[0].StopPrice)
	require.Empty(t, *sent)
	require.Contains(t, eventMessages(t, st, "success"), "减仓 0.062 / 0.1")

	// The same author message again never reduces twice.
	before := len(v.log)
	_, _, err = e.processInstruction("again", sig.ID, &store.DiscordMessage{ChannelID: "chan-1", MessageID: sig.MessageID, Content: "Sl $BTC 46000", MessageTimestamp: time.Now().UTC()}, mustParse(t, slModel(46000)))
	require.NoError(t, err)
	for _, l := range v.log[before:] {
		require.False(t, strings.HasPrefix(l, "reduce"), v.log)
	}
}

func mustParse(t *testing.T, raw string) *SourceInterpretation {
	t.Helper()
	ins, err := ParseInterpretation(raw)
	require.NoError(t, err)
	return ins
}

// 3. A failed reduction keeps the author's stop, logs an error and emails.
func TestAlwayswinProvisionalReductionFailureKeepsStop(t *testing.T) {
	sent := stubProvisionalMail(t, true, nil)
	e, v, llm, st := provisionalEngine(t, 50000)
	postAlwayswin(t, e, st, llm, "Long $BTC", openModel("LONG", marketEntry))
	v.failReduce = true
	postAlwayswin(t, e, st, llm, "Sl $BTC 46000", slModel(46000))
	ctx, err := st.CopyTrade().GetContext(onlyContext(t, st, e).ID)
	require.NoError(t, err)
	require.False(t, ctx.ProvisionalStop)
	require.Equal(t, 46000.0, ctx.StopLossPrice)
	stops := stopOrders(v)
	require.Len(t, stops, 1)
	require.Equal(t, 46000.0, stops[0].StopPrice, "stop is not rolled back")
	require.InDelta(t, 0.1, v.qty, 1e-12)
	require.Contains(t, eventMessages(t, st, "error"), "风险再平衡减仓失败")
	require.Len(t, *sent, 1)
	require.Equal(t, "[跟单] AW BTCUSDT 作者止损更远，减仓失败，请手动处理", (*sent)[0].subject)
}

// legacyStopExchange shows the stop it was last given as its open stop order.
type legacyStopExchange struct{ *recordedEntryExchange }

func (x *legacyStopExchange) SetStopLoss(symbol, side string, qty, price float64) error {
	if err := x.recordedEntryExchange.SetStopLoss(symbol, side, qty, price); err != nil {
		return err
	}
	x.openOrders = []types.OpenOrder{{OrderID: fmt.Sprint("stop-", len(x.setStopLossLog)), Symbol: symbol, PositionSide: side, Type: "STOP_MARKET", StopPrice: price, ClosePosition: true}}
	return nil
}

func (x *legacyStopExchange) CancelStopLossOrders(symbol string) error {
	x.openOrders = nil
	return x.recordedEntryExchange.CancelStopLossOrders(symbol)
}

// Legacy venues (no stable stop identity) also replace with a looser stop.
func TestAlwayswinProvisionalLegacyVenue(t *testing.T) {
	stubProvisionalMail(t, true, nil)
	st := newTestStore(t)
	x := &legacyStopExchange{&recordedEntryExchange{mockExchange: &mockExchange{orderStatus: map[string]interface{}{"status": "FILLED", "avgPrice": 50000.0, "executedQty": 0.1}}, price: 50000}}
	cfg := DefaultCopyTradingConfig()
	cfg.PrimaryChannelID, cfg.InterpretationProfile = "chan-1", alwayswinProfile
	cfg.ParseImages, cfg.SendPositionSnapshot, cfg.SignalContextEnabled = false, false, false
	cfg.AlwayswinAI, cfg.AlwayswinProvisionalSLPct, cfg.RiskAmountUSD = true, 3, 150
	llm := &fixtureLLM{}
	e := NewEngine(EngineParams{TraderID: "trader-1", Store: st, Exchange: x, Config: &cfg, LLM: llm})
	sig := postAlwayswin(t, e, st, llm, "Long $BTC", openModel("LONG", marketEntry))
	require.Equal(t, store.SignalStatusExecuted, sig.Status, sig.SkipReason+" "+sig.ErrorMessage)
	require.Equal(t, []float64{48500}, x.setStopLossLog)
	x.positions = []map[string]interface{}{{"symbol": "BTCUSDT", "side": "long", "positionAmt": 0.1, "entryPrice": 50000.0}}
	sig = postAlwayswin(t, e, st, llm, "Sl $BTC 46000", slModel(46000))
	require.Equal(t, store.SignalStatusExecuted, sig.Status, sig.SkipReason+" "+sig.ErrorMessage)
	require.Equal(t, []float64{48500, 46000}, x.setStopLossLog)
	require.Equal(t, 1, x.closeCalled, "risk reduction sent once")
	ctx := onlyContext(t, st, e)
	require.False(t, ctx.ProvisionalStop)
	require.Equal(t, 46000.0, ctx.StopLossPrice)
}

// Other trades and normal UPDATE_SL keep the never-loosen rule.
func TestAlwayswinProvisionalNeverLoosensOtherStops(t *testing.T) {
	stubProvisionalMail(t, true, nil)
	e, v, llm, st := provisionalEngine(t, 50000)
	e.cfg.AlwayswinProvisionalSLPct = 0
	model := `{"classification":"SIGNAL","action":"OPEN","symbol":"BTC","direction":"LONG","entry_orders":[{"order_type":"MARKET","price":{"type":"MARKET"}}],"stop_loss_levels":[{"price":{"type":"FIXED","price":48500}}],"action_evidence":{"source_id":"body","text":"Long $BTC"},"price_evidence":[{"role":"sl","price":48500,"source_id":"body","detail":"Sl 48500"}],"reasoning":"x"}`
	sig := postAlwayswin(t, e, st, llm, "Long $BTC\nSl 48500", model)
	require.Equal(t, store.SignalStatusExecuted, sig.Status, sig.SkipReason+" "+sig.ErrorMessage)
	require.False(t, onlyContext(t, st, e).ProvisionalStop)
	postAlwayswin(t, e, st, llm, "Sl $BTC 46000", slModel(46000))
	stops := stopOrders(v)
	require.Len(t, stops, 1)
	require.Equal(t, 48500.0, stops[0].StopPrice)
	require.Equal(t, 48500.0, onlyContext(t, st, e).StopLossPrice)
	require.InDelta(t, 0.1, v.qty, 1e-12)
}

func provisionalAlertContext(t *testing.T, st *store.Store, id, state string, opened time.Time) *store.CopyTradeContext {
	t.Helper()
	_, err := st.DiscordMessage().Upsert(&store.DiscordMessage{ChannelID: "chan-1", AuthorID: "alwayswin", MessageID: "root-" + id, Content: "LONG $BTC and $ETH", MessageTimestamp: opened})
	require.NoError(t, err)
	ctx := &store.CopyTradeContext{ID: id, TraderID: "trader-1", ChannelID: "chan-1", RootMessageID: "root-" + id, Symbol: "BTCUSDT", Direction: "LONG", State: state, Quantity: 0.1, AvgFillPrice: 50000, StopLossPrice: 48500, ProvisionalStop: true, OpenedAt: &opened}
	require.NoError(t, st.CopyTrade().CreateContext(ctx))
	return ctx
}

// 4. One email per trade after the delay, retried after failures with a
// backoff, recorded when email is off, and never repeated after a restart.
func TestAlwayswinProvisionalTimeoutAlert(t *testing.T) {
	fail := false
	sent := stubProvisionalMail(t, true, &fail)
	e, _, _, st := provisionalEngine(t, 50000)
	opened := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
	now := opened
	e.now = func() time.Time { return now }
	provisionalAlertContext(t, st, "ctx-open", string(StateOpen), opened)
	provisionalAlertContext(t, st, "ctx-pending", string(StateEntryPending), opened)
	plain := provisionalAlertContext(t, st, "ctx-plain", string(StateOpen), opened)
	require.NoError(t, st.CopyTrade().UpdateContextVersioned(plain.ID, plain.Version, map[string]interface{}{"provisional_stop": false}))

	now = opened.Add(14 * time.Minute)
	e.checkProvisionalAlerts()
	require.Empty(t, *sent)

	now = opened.Add(15 * time.Minute)
	e.checkProvisionalAlerts()
	require.Len(t, *sent, 1)
	require.Equal(t, "[跟单] AW BTCUSDT 仍为临时止损，请手动设置", (*sent)[0].subject)
	for _, part := range []string{"交易员：AW", "标的：BTCUSDT", "方向：做多", "数量：0.1", "均价：50000", "临时止损价：48500", "开仓时间：2026-12-09 02:00:00 UTC", "LONG $BTC and $ETH"} {
		require.Contains(t, (*sent)[0].body, part)
	}
	saved, err := st.CopyTrade().GetContext("ctx-open")
	require.NoError(t, err)
	require.NotNil(t, saved.ProvisionalAlertedAt)
	require.True(t, saved.ProvisionalStop, "provisional stop stays")

	now = now.Add(time.Hour)
	e.checkProvisionalAlerts()
	require.Len(t, *sent, 1, "only once")

	// Restart on the same store: nothing is sent again.
	e2, _, _, _ := provisionalEngineOn(t, st, 50000)
	e2.now = func() time.Time { return now }
	e2.checkProvisionalAlerts()
	require.Len(t, *sent, 1)

	// A failed send is retried no sooner than five minutes later.
	retry := provisionalAlertContext(t, st, "ctx-retry", string(StateOpen), opened)
	fail = true
	e.checkProvisionalAlerts()
	require.Contains(t, eventMessages(t, st, "error"), "临时止损提醒邮件发送失败")
	saved, _ = st.CopyTrade().GetContext(retry.ID)
	require.Nil(t, saved.ProvisionalAlertedAt)
	fail = false
	now = now.Add(4 * time.Minute)
	e.checkProvisionalAlerts()
	require.Len(t, *sent, 1, "backoff")
	now = now.Add(time.Minute)
	e.checkProvisionalAlerts()
	require.Len(t, *sent, 2)
	saved, _ = st.CopyTrade().GetContext(retry.ID)
	require.NotNil(t, saved.ProvisionalAlertedAt)
}

func TestAlwayswinProvisionalAlertEmailDisabled(t *testing.T) {
	sent := stubProvisionalMail(t, false, nil)
	e, _, _, st := provisionalEngine(t, 50000)
	e.cfg.AlwayswinProvisionalAlertMinutes = 30
	opened := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
	now := opened.Add(20 * time.Minute)
	e.now = func() time.Time { return now }
	provisionalAlertContext(t, st, "ctx-off", string(StateOpen), opened)
	e.checkProvisionalAlerts()
	saved, _ := st.CopyTrade().GetContext("ctx-off")
	require.Nil(t, saved.ProvisionalAlertedAt, "configured 30 minutes")
	now = opened.Add(30 * time.Minute)
	e.checkProvisionalAlerts()
	e.checkProvisionalAlerts()
	require.Empty(t, *sent)
	saved, _ = st.CopyTrade().GetContext("ctx-off")
	require.NotNil(t, saved.ProvisionalAlertedAt)
	require.Equal(t, 1, strings.Count(eventMessages(t, st, "warn"), "邮件通知未启用"))
}

// 5. Replay shows the provisional stop computed at the current price.
func TestAlwayswinProvisionalReplay(t *testing.T) {
	e, _, _, _ := provisionalEngine(t, 50000)
	msg := &store.DiscordMessage{ChannelID: "chan-1", AuthorID: "alwayswin", MessageID: "r1", Content: "Long $BTC", MessageTimestamp: time.Now().UTC()}
	ins := &SourceInterpretation{Classification: ClassificationSignal, Action: ActionOpen, Symbol: "BTC", Direction: DirectionLong, ProvisionalStop: true, EntryOrders: []EntryOrder{{OrderType: EntryMarket, Price: PriceSpec{Type: PriceMarket}}}, ActionEvidence: &ActionEvidence{SourceID: "body", Text: "Long $BTC"}}
	ev, verdict, detail := e.replayEvaluateSourceChecks(ins, msg)
	require.Equal(t, VerdictExecute, verdict, detail)
	require.Equal(t, 48500.0, ev.ProvisionalStopLoss)
	require.Contains(t, detail, "provisional stop 48500")
	require.Empty(t, ins.StopLossLevels, "the stored reading is not modified")

	e.cfg.AlwayswinProvisionalSLPct = 0
	_, verdict, _ = e.replayEvaluateSourceChecks(ins, msg)
	require.Equal(t, VerdictInvalid, verdict)
}

// After a target filled the author's looser stop never widens the stop.
func TestAlwayswinProvisionalNoLooserAfterTP(t *testing.T) {
	stubProvisionalMail(t, true, nil)
	e, v, llm, st := provisionalEngine(t, 50000)
	postAlwayswin(t, e, st, llm, "Long $BTC", openModel("LONG", marketEntry))
	ctx := onlyContext(t, st, e)
	require.NoError(t, st.CopyTrade().UpdateContextVersioned(ctx.ID, ctx.Version, map[string]interface{}{"tp_hit_count": 1}))
	sig := postAlwayswin(t, e, st, llm, "Sl $BTC 46000", slModel(46000))
	require.Equal(t, store.SignalStatusExecuted, sig.Status, sig.SkipReason+" "+sig.ErrorMessage)
	ctx = onlyContext(t, st, e)
	require.False(t, ctx.ProvisionalStop)
	require.Equal(t, 48500.0, ctx.StopLossPrice)
	stops := stopOrders(v)
	require.Len(t, stops, 1)
	require.Equal(t, 48500.0, stops[0].StopPrice)
	require.InDelta(t, 0.1, v.qty, 1e-12)
	require.Contains(t, eventMessages(t, st, ""), "保留更紧的止损 48500")
}
