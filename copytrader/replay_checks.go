package copytrader

import (
	"fmt"
	"nofx/trader/types"
	"time"
)

// These are recognition diagnostics, never execution authorization. Market and
// contract checks describe the replay time, not the historical message time.
type ReplayCheck struct {
	Status string `json:"status"`
	Code   string `json:"code,omitempty"`
	Detail string `json:"detail,omitempty"`
}
type ReplayEvaluation struct {
	Action      Action      `json:"action"`
	Symbol      string      `json:"symbol"`
	Canonical   string      `json:"canonical,omitempty"`
	Source      ReplayCheck `json:"source"`
	Parameters  ReplayCheck `json:"parameters"`
	Market      ReplayCheck `json:"market"`
	Contract    ReplayCheck `json:"contract"`
	MarketPrice float64     `json:"market_price,omitempty"`
	CheckedAt   time.Time   `json:"checked_at"`
	// A preview of entry shape only: sizing, protection and execution are not simulated.
	EntryPlan  *resolvedEntryPlan `json:"entry_plan,omitempty"`
	EntryCheck *ReplayCheck       `json:"entry_check,omitempty"`
	// Alwayswin AI provisional stop computed at the replay-time price.
	ProvisionalStopLoss float64 `json:"provisional_stop_loss,omitempty"`
}

func uncheckedReplay(ins *SourceInterpretation) ReplayEvaluation {
	return ReplayEvaluation{Action: ins.Action, Symbol: ins.Symbol, CheckedAt: time.Now().UTC(),
		Source: ReplayCheck{Status: "not_checked"}, Parameters: ReplayCheck{Status: "not_checked"},
		Market: ReplayCheck{Status: "not_checked"}, Contract: ReplayCheck{Status: "not_checked"}}
}

func validationCheck(ins *SourceInterpretation, price float64) ReplayCheck {
	skip, err := ValidateInterpretation(ins, price)
	if err != nil {
		return ReplayCheck{Status: "failed", Code: "VALIDATION_FAILED", Detail: err.Error()}
	}
	if skip != SkipNone {
		return ReplayCheck{Status: "failed", Code: string(skip), Detail: string(skip)}
	}
	return ReplayCheck{Status: "passed"}
}

func (e *Engine) replayChecks(ins *SourceInterpretation) (ReplayEvaluation, string, string) {
	return e.replayInstrumentChecks(ins, false, false)
}

// replayInstrumentChecks applies the live provisional-stop rule to a
// stop-less Alwayswin AI OPEN (at the current price) before the checks.
func (e *Engine) replayInstrumentChecks(ins *SourceInterpretation, gold, alwayswinAI bool) (ReplayEvaluation, string, string) {
	if !alwayswinAI || !ins.IsActionable() || !ins.ProvisionalStop || e.cfg == nil {
		return e.replayInstrumentChecksCore(ins, gold, alwayswinAI)
	}
	rules := e.cfg.MessageRules()
	if !provisionalStopApplies(rules, ins) {
		return e.replayInstrumentChecksCore(ins, gold, alwayswinAI)
	}
	price := 0.0
	if canonical, err := resolveMessageInstrument(ins.Symbol, gold); err == nil {
		if p, perr := e.exec.ex.GetMarketPrice(canonical); perr == nil {
			price = p
		}
	}
	stop, ref := provisionalStopPrice(ins, price, rules.AlwayswinProvisionalSLPct)
	if stop <= 0 {
		ev, verdict, detail := e.replayInstrumentChecksCore(ins, gold, alwayswinAI)
		return ev, verdict, detail + "; provisional stop not computable (reference price unavailable)"
	}
	withStop := *ins
	withStop.StopLossLevels = []SLLevel{{Price: PriceSpec{Type: PriceFixed, Price: stop}}}
	ev, verdict, detail := e.replayInstrumentChecksCore(&withStop, gold, alwayswinAI)
	ev.ProvisionalStopLoss = stop
	return ev, verdict, detail + fmt.Sprintf("; provisional stop %.8g (%g%% from %.8g at replay time), awaiting author stop", stop, rules.AlwayswinProvisionalSLPct, ref)
}

func (e *Engine) replayInstrumentChecksCore(ins *SourceInterpretation, gold, alwayswinAI bool) (ReplayEvaluation, string, string) {
	ev := uncheckedReplay(ins)
	if !ins.IsActionable() {
		ev.Parameters = validationCheck(ins, 0)
		if ev.Parameters.Code == "VALIDATION_FAILED" {
			return ev, VerdictInvalid, ev.Parameters.Detail
		}
		ev.Parameters.Status = "not_required"
		return ev, VerdictSkip, ev.Parameters.Detail
	}
	canonical, err := resolveMessageInstrument(ins.Symbol, gold)
	if err != nil {
		ev.Parameters = ReplayCheck{Status: "failed", Code: string(SkipUnsupportedInstrument), Detail: err.Error()}
		return ev, VerdictSkip, ev.Parameters.Detail
	}
	ev.Canonical = canonical
	// Convert only the validation copy's author references, never the plan.
	parameters := *ins
	parameters.EntryOrders = append([]EntryOrder(nil), ins.EntryOrders...)
	for i := range parameters.EntryOrders {
		p := &parameters.EntryOrders[i].Price
		if p.Type == PriceMarket && p.Price > 0 {
			p.Type = PriceFixed
		}
	}
	ev.Parameters = validationCheck(&parameters, 0)
	if ev.Parameters.Code == string(SkipUnsupportedPriceSpec) && len(ins.EntryOrders) > 0 && ins.EntryOrders[0].Price.Type == PriceMarket && ins.EntryOrders[0].Price.Price == 0 {
		ev.Parameters = ReplayCheck{Status: "needs_price", Code: "NO_AUTHOR_ENTRY_PRICE", Detail: "no author entry reference; historical entry/SL/TP relationships cannot be verified"}
	}
	if ev.Parameters.Status == "failed" {
		return ev, VerdictInvalid, ev.Parameters.Detail
	}
	newRisk := ins.Action == ActionOpen || ins.Action == ActionAdd
	needsMarket := newRisk
	for _, sl := range ins.StopLossLevels {
		needsMarket = needsMarket || sl.Price.Type == PriceFixed
	}
	for _, tp := range ins.TakeProfitLevels {
		needsMarket = needsMarket || tp.Price.Type == PriceFixed
	}
	if !newRisk {
		ev.Contract = ReplayCheck{Status: "not_required", Detail: "management target state is not simulated"}
	}
	if newRisk {
		if reader, ok := e.exec.ex.(types.MarketRulesReader); ok {
			rules, err := reader.MarketRules(canonical)
			ev.Contract = contractStatusCheck(rules, err)
		}
	}
	if !needsMarket {
		ev.Market = ReplayCheck{Status: "not_required", Detail: "no current-price-dependent recognition check"}
		return ev, VerdictExecute, "management recognized; historical target state and execution not simulated"
	}
	price, err := e.exec.ex.GetMarketPrice(canonical)
	if err != nil || !finite(price) || price <= 0 {
		ev.Market = ReplayCheck{Status: "unavailable", Code: "PRICE_UNAVAILABLE", Detail: "current market price unavailable; this does not establish an interpretation error"}
		if ev.Contract.Status == "failed" {
			return ev, VerdictSkip, ev.Contract.Code + ": " + ev.Contract.Detail
		}
		return ev, VerdictSkip, ev.Market.Detail
	}
	ev.MarketPrice = price
	if alwayswinAI && newRisk && alwayswinTargetBehindMarket(ins, price) {
		ev.Market = ReplayCheck{Status: "failed", Code: string(SkipRiskRejected), Detail: alwayswinTargetSideDetail}
		return ev, VerdictSkip, "CURRENT_MARKET_CHECK: " + alwayswinTargetSideDetail
	}
	ev.Market = validationCheck(ins, price)
	if ev.Contract.Status == "failed" || ev.Contract.Status == "unavailable" {
		return ev, VerdictSkip, ev.Contract.Code + ": " + ev.Contract.Detail
	}
	if ev.Market.Status != "passed" {
		return ev, VerdictSkip, "CURRENT_MARKET_CHECK: " + ev.Market.Detail
	}
	if ins.Action == ActionOpen {
		plan, skip, planErr := resolveEntryPlan(ins.Direction, ins.EntryOrders, price, e.cfg.PriceOffsetPctFor(canonical), e.cfg.LimitToMarketWithin, e.cfg.MessageRules().EntryPolicy)
		if planErr != nil || skip != SkipNone {
			detail := string(skip)
			if planErr != nil {
				detail = planErr.Error()
			}
			ev.EntryCheck = &ReplayCheck{Status: "failed", Code: string(skip), Detail: detail}
			return ev, VerdictSkip, "ENTRY_PLAN_CHECK: " + detail
		}
		ev.EntryPlan = &plan
		ev.EntryCheck = &ReplayCheck{Status: "passed", Detail: "entry shape only; sizing, protection and execution not simulated"}
	}
	return ev, VerdictExecute, fmt.Sprintf("%s %s %s; recognition only, execution gates not evaluated", ins.Action, ins.Direction, canonical)
}
