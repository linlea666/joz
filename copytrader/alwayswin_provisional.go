package copytrader

import (
	"fmt"
	"math"
	"strings"
	"time"

	"nofx/notify"
	"nofx/store"
	"nofx/trader/types"
)

// Alwayswin AI provisional stop.
//
// The author often opens with "LONG $BTC and $ETH" and posts the stops a few
// minutes later ("Sl $BTC 41800 / SL $ETH 1320"). With
// alwayswin_provisional_sl_pct > 0 (frozen in the message rules) such an OPEN
// is not rejected: the verifier marks it ProvisionalStop, execution adds a
// stop pct% from the entry reference BEFORE validation and sizing, so the
// position is never naked and by_loss sizing works unchanged. The author's
// later UPDATE_SL replaces that stop (it may be looser), clears the flag and,
// in by_loss mode, trims the position back toward the risk budget. A filled
// trade still on its provisional stop after the alert delay triggers one
// email; the provisional stop itself always stays in place.

const (
	MaxProvisionalSLPct            = 10.0
	DefaultProvisionalAlertMinutes = 15
	MaxProvisionalAlertMinutes     = 240
	// provisionalRiskTolerance: the author's stop may carry this multiple of
	// the risk budget before the position is reduced (or the user alerted).
	provisionalRiskTolerance = 1.5
	// provisionalAlertRetry spaces failed alert emails.
	provisionalAlertRetry = 5 * time.Minute
)

// Replaced in tests. SMTP is never called while e.mu is held.
var (
	sendProvisionalAlert    = notify.SendAlert
	provisionalEmailEnabled = func(st *store.Store) (bool, error) {
		settings, err := notify.ResolveEmail(st)
		if err != nil {
			return false, err
		}
		return settings.Enabled, nil
	}
)

type provisionalMail struct {
	traceID, signalID, messageID string
	subject, body                string
}

// provisionalStopApplies: the frozen rules enable the provisional stop and the
// verifier marked this stop-less OPEN. Callers also require the Alwayswin AI
// route for the message.
func provisionalStopApplies(r MessageRules, ins *SourceInterpretation) bool {
	return r.AlwayswinProvisionalSLPct > 0 && ins.ProvisionalStop && ins.Action == ActionOpen && len(ins.StopLossLevels) == 0
}

// provisionalStopPrice derives the stop from the entry reference: the limit
// price for a limit entry, the live price for a market entry.
func provisionalStopPrice(ins *SourceInterpretation, marketPrice, pct float64) (stop, ref float64) {
	if len(ins.EntryOrders) != 1 || !finite(pct) || pct <= 0 || pct > MaxProvisionalSLPct {
		return 0, 0
	}
	switch p := ins.EntryOrders[0].Price; p.Type {
	case PriceFixed:
		ref = p.Price
	case PriceMarket:
		ref = marketPrice
	}
	if !finite(ref) || ref <= 0 {
		return 0, 0
	}
	switch ins.Direction {
	case DirectionLong:
		stop = ref * (100 - pct) / 100
	case DirectionShort:
		stop = ref * (100 + pct) / 100
	default:
		return 0, ref
	}
	return stop, ref
}

// applyProvisionalStop fills the provisional stop on a verified stop-less
// Alwayswin AI OPEN. It runs after the live-price check and before the target
// side check, validation and sizing, which then treat it as a hard stop.
func (e *Engine) applyProvisionalStop(traceID, signalID string, msg *store.DiscordMessage, rules MessageRules, interp *SourceInterpretation, marketPrice float64) (SkipReason, string) {
	pct := rules.AlwayswinProvisionalSLPct
	stop, ref := provisionalStopPrice(interp, marketPrice, pct)
	if stop <= 0 {
		return SkipRiskRejected, "provisional stop reference price unavailable"
	}
	interp.StopLossLevels = []SLLevel{{Price: PriceSpec{Type: PriceFixed, Price: stop}}}
	e.events.Warn(traceID, signalID, msg.MessageID, EvSignalClassified,
		fmt.Sprintf("作者未给止损：临时止损 %.8g（%g%%，参考价 %.8g），等待作者补充止损", stop, pct, ref),
		map[string]interface{}{"provisional_stop": true, "provisional_stop_loss": stop, "provisional_sl_pct": pct, "reference_price": ref, "symbol": interp.Symbol, "direction": interp.Direction})
	return SkipNone, ""
}

// replaceProvisionalStop applies the author's fixed stop to a trade still on
// its provisional stop. Unlike a normal UPDATE_SL it may loosen the stop and
// never cancels a working limit entry.
func (e *Engine) replaceProvisionalStop(traceID, signalID string, msg *store.DiscordMessage, interp *SourceInterpretation, ctx *store.CopyTradeContext) (SkipReason, error) {
	requested := interp.StopLossLevels[0].Price.Price
	if !finite(requested) || requested <= 0 {
		return SkipUnsupportedPriceSpec, nil
	}
	old := ctx.StopLossPrice
	data := map[string]interface{}{"context_id": ctx.ID, "provisional_stop_loss": old, "author_stop_loss": requested}
	state := TradeState(ctx.State)
	if state == StateEntryPending {
		// Nothing filled: no exchange stop exists yet. The fill-time
		// protection reads the context stop, so recording it is the update.
		long := ctx.Direction != string(DirectionShort)
		if entry := ctx.PlannedEntryPrice; entry > 0 && ((long && requested >= entry) || (!long && requested <= entry)) {
			e.events.Warn(traceID, signalID, msg.MessageID, EvRiskRejected,
				fmt.Sprintf("作者止损 %.8g 不在计划入场 %.8g 的亏损一侧，保留临时止损 %.8g", requested, entry, old), data)
			return SkipRiskRejected, nil
		}
		price, _, _, err := e.exec.normalizeStop(ctx.Symbol, requested)
		if err != nil {
			return SkipNone, err
		}
		if err = e.exec.persistContext(ctx, map[string]interface{}{"stop_loss_price": price, "requested_stop_loss": requested, "provisional_stop": false, "last_action": "UPDATE_SL"}); err != nil {
			return SkipNone, err
		}
		e.events.Success(traceID, signalID, msg.MessageID, EvSLSet,
			fmt.Sprintf("作者补充止损 %.8g，替换临时止损 %.8g（入场挂单未成交，成交后按新止损保护）", price, old), 0, data)
		e.checkProvisionalPlannedRisk(traceID, signalID, msg.MessageID, ctx, price)
		return SkipNone, nil
	}
	if !state.HasOpenPosition() {
		return SkipNoPosition, nil
	}
	pos, err := e.exec.freshPosition(ctx.Symbol, ctx.Direction)
	if err != nil {
		return SkipNone, fmt.Errorf("position lookup failed: %w", err)
	}
	if pos == nil || pos.qty <= 0 {
		e.events.Info(traceID, signalID, msg.MessageID, EvSignalSkipped, "UPDATE_SL skipped: no live position on this read (SKIPPED_NO_POSITION); trade closure is left to reconciliation", nil)
		return SkipNoPosition, nil
	}
	// Stop first. A failure keeps the provisional stop and the flag. Once a
	// target filled or the stop reached breakeven, the stop is never loosened.
	allowLooser := state == StateOpen && ctx.TPHitCount == 0 && !ctx.BreakevenApplied
	if err = e.exec.setStopProtectionMode(traceID, signalID, ctx, pos.qty, requested, allowLooser); err != nil {
		return SkipNone, err
	}
	newPrice := ctx.StopLossPrice
	if !allowLooser && tighterStop(ctx.Direction, newPrice, requested) {
		e.events.Info(traceID, signalID, msg.MessageID, EvSLSet,
			fmt.Sprintf("交易已止盈或保本，保留更紧的止损 %.8g，不放宽到作者止损 %.8g", newPrice, requested), data)
	}
	updates := map[string]interface{}{"provisional_stop": false, "last_action": "UPDATE_SL"}
	entry := ctx.AvgFillPrice
	if ctx.ExecutionVersion == 0 && pos.entryPrice > 0 {
		entry = pos.entryPrice
	}
	if entry > 0 {
		entry, _, _, _ = e.exec.normalizeStop(ctx.Symbol, entry)
		if (ctx.Direction == string(DirectionLong) && newPrice >= entry) || (ctx.Direction == string(DirectionShort) && newPrice <= entry) {
			if CanTransition(TradeState(ctx.State), StateBreakeven) {
				updates["state"] = string(StateBreakeven)
				updates["breakeven_applied"] = true
			}
		}
	}
	if err = e.exec.persistContext(ctx, updates); err != nil {
		return SkipNone, err
	}
	data["author_stop_loss"] = newPrice
	e.events.Success(traceID, signalID, msg.MessageID, EvSLSet,
		fmt.Sprintf("作者补充止损：临时止损 %.8g 已替换为 %.8g（数量 %.8g）", old, newPrice, pos.qty), 0, data)
	if ctx.EntryWorking {
		// Partial fill: the working entry is left as it is.
		e.checkProvisionalPlannedRisk(traceID, signalID, msg.MessageID, ctx, newPrice)
		return SkipNone, nil
	}
	e.rebalanceProvisionalRisk(traceID, signalID, msg.MessageID, ctx, pos.qty)
	return SkipNone, nil
}

// checkProvisionalPlannedRisk warns (event + email) when the author's stop
// puts the planned entry above the tolerated risk. The pending entry order is
// never resized.
func (e *Engine) checkProvisionalPlannedRisk(traceID, signalID, messageID string, ctx *store.CopyTradeContext, stop float64) {
	if e.cfg.RiskMode != RiskModeByLoss || e.cfg.RiskAmountUSD <= 0 {
		return
	}
	qty := ctx.Quantity
	if ctx.ExecutionVersion > 0 && ctx.EntryPlanJSON != "" {
		if orders, err := e.exec.entryOrders(ctx); err == nil && len(orders) > 0 {
			qty = 0
			for _, o := range orders {
				qty += o.Quantity
			}
		}
	}
	entry := ctx.PlannedEntryPrice
	if entry <= 0 {
		entry = ctx.AvgFillPrice
	}
	risk := qty * math.Abs(entry-stop)
	budget := e.cfg.RiskAmountUSD
	if qty <= 0 || entry <= 0 || risk <= provisionalRiskTolerance*budget {
		return
	}
	data := map[string]interface{}{"context_id": ctx.ID, "planned_quantity": qty, "planned_entry": entry, "stop_loss": stop, "risk_usd": risk, "risk_budget_usd": budget}
	e.events.Warn(traceID, signalID, messageID, EvRiskUpdated,
		fmt.Sprintf("作者止损更远：按计划数量 %.8g 计算风险 $%.2f，超过预算 $%.2f 的 %.1f 倍；入场挂单未调整，请手动处理", qty, risk, budget, provisionalRiskTolerance), data)
	e.queueProvisionalMail(provisionalMail{traceID: traceID, signalID: signalID, messageID: messageID,
		subject: fmt.Sprintf("[跟单] %s %s 作者止损更远，风险超出，请手动处理", e.provisionalTraderName(), ctx.Symbol),
		body: fmt.Sprintf("交易员：%s\n标的：%s\n方向：%s\n计划数量：%.8g\n计划入场价：%.8g\n作者止损：%.8g\n按计划数量的风险：$%.2f（预算 $%.2f）\n\n入场挂单尚未全部成交，系统没有修改挂单数量。请手动检查并处理。",
			e.provisionalTraderName(), ctx.Symbol, ctx.Direction, qty, entry, stop, risk, budget)})
}

// rebalanceProvisionalRisk trims a filled position whose new (author) stop
// carries more than provisionalRiskTolerance times the by_loss budget back to
// the budget. It runs only after the stop is in place; a failed reduction
// leaves that stop untouched and alerts. It never adds to the position.
func (e *Engine) rebalanceProvisionalRisk(traceID, signalID, messageID string, ctx *store.CopyTradeContext, qty float64) {
	if e.cfg.RiskMode != RiskModeByLoss || e.cfg.RiskAmountUSD <= 0 {
		return
	}
	avg := ctx.AvgFillPrice
	if avg <= 0 {
		avg = ctx.PlannedEntryPrice
	}
	stop := ctx.StopLossPrice
	if avg <= 0 || stop <= 0 || qty <= 0 {
		return
	}
	budget := e.cfg.RiskAmountUSD
	risk := qty * math.Abs(avg-stop)
	data := map[string]interface{}{"context_id": ctx.ID, "quantity": qty, "avg_price": avg, "stop_loss": stop, "risk_usd": risk, "risk_budget_usd": budget}
	if risk <= provisionalRiskTolerance*budget {
		e.events.Info(traceID, signalID, messageID, EvRiskUpdated,
			fmt.Sprintf("作者止损下风险 $%.2f 未超过预算 $%.2f 的 %.1f 倍，仓位不调整", risk, budget, provisionalRiskTolerance), data)
		return
	}
	fail := func(reason string) {
		e.events.Error(traceID, signalID, messageID, EvExecutionError, "作者止损已生效，但风险再平衡减仓失败："+reason, data)
		e.queueProvisionalMail(provisionalMail{traceID: traceID, signalID: signalID, messageID: messageID,
			subject: fmt.Sprintf("[跟单] %s %s 作者止损更远，减仓失败，请手动处理", e.provisionalTraderName(), ctx.Symbol),
			body: fmt.Sprintf("交易员：%s\n标的：%s\n方向：%s\n数量：%.8g\n均价：%.8g\n作者止损（已生效）：%.8g\n当前风险：$%.2f（预算 $%.2f）\n失败原因：%s\n\n止损已按作者价格设置，系统未能减仓。请手动检查仓位。",
				e.provisionalTraderName(), ctx.Symbol, ctx.Direction, qty, avg, stop, risk, budget, reason)})
	}
	if ctx.ClosePendingJSON != "" {
		fail("an exit is already in progress")
		return
	}
	want := types.SanitizeBaseQuantity(qty * (1 - budget/risk))
	step, minQty, err := e.exec.reductionLot(ctx.Symbol, want)
	if err != nil {
		fail(err.Error())
		return
	}
	reduce := 0.0
	if want > 0 && step > 0 {
		reduce, _ = types.DecimalFloor(want, step)
	}
	data["reduce_quantity"], data["target_reduce_quantity"] = reduce, want
	if reduce <= 0 || reduce < minQty || reduce >= qty {
		e.events.Warn(traceID, signalID, messageID, EvRiskUpdated,
			fmt.Sprintf("作者止损下风险 $%.2f 超过预算 $%.2f 的 %.1f 倍，但减仓量 %.8g 按步长取整后低于最小下单量，不减仓", risk, budget, provisionalRiskTolerance, want), data)
		return
	}
	skip, err := e.exec.ExecuteClose(traceID, signalID, ctx, reduce/qty*100)
	if err != nil {
		fail(err.Error())
		return
	}
	if skip != SkipNone && skip != SkipDuplicate {
		fail(string(skip))
		return
	}
	e.events.Success(traceID, signalID, messageID, EvRiskUpdated,
		fmt.Sprintf("作者止损下风险 $%.2f 超过预算 $%.2f 的 %.1f 倍，减仓 %.8g / %.8g 回到预算附近", risk, budget, provisionalRiskTolerance, reduce, qty), 0, data)
}

// reductionLot returns the market-order step and minimum for a reduction.
// Venues without market rules fall back to the precision the venue formats
// the reduction itself with (the minimum is then one step).
func (x *Executor) reductionLot(symbol string, sample float64) (step, minimum float64, err error) {
	if m, ok := x.ex.(types.ManagedOrderTrader); ok {
		rules, err := m.MarketRules(symbol)
		if err != nil {
			return 0, 0, err
		}
		step, minimum = rules.QuantityStep, rules.MinQuantity
		if rules.MarketQuantityStep > 0 {
			step, minimum = rules.MarketQuantityStep, rules.MarketMinQuantity
		}
		return step, minimum, nil
	}
	step = x.detectStepSize(symbol, sample)
	if step <= 0 {
		return 0, 0, fmt.Errorf("quantity step unknown for %s", symbol)
	}
	return step, step, nil
}

func (e *Engine) provisionalTraderName() string {
	if strings.TrimSpace(e.traderName) != "" {
		return e.traderName
	}
	return e.traderID
}

func (e *Engine) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now().UTC()
}

func (e *Engine) queueProvisionalMail(m provisionalMail) {
	e.alertMu.Lock()
	e.pendingMail = append(e.pendingMail, m)
	e.alertMu.Unlock()
}

// flushProvisionalMail sends queued one-shot emails. Callers must not hold e.mu.
func (e *Engine) flushProvisionalMail() {
	e.alertMu.Lock()
	queue := e.pendingMail
	e.pendingMail = nil
	e.alertMu.Unlock()
	for _, m := range queue {
		enabled, err := provisionalEmailEnabled(e.st)
		if err != nil {
			e.events.Error(m.traceID, m.signalID, m.messageID, EvExecutionError, "邮件设置读取失败，提醒未发送："+m.subject+": "+err.Error(), nil)
			continue
		}
		if !enabled {
			e.events.Warn(m.traceID, m.signalID, m.messageID, EvExecutionError, "邮件通知未启用，提醒未发送："+m.subject, nil)
			continue
		}
		if err = sendProvisionalAlert(e.st, m.subject, m.body); err != nil {
			e.events.Error(m.traceID, m.signalID, m.messageID, EvExecutionError, "提醒邮件发送失败："+m.subject+": "+err.Error(), nil)
		}
	}
}

func (e *Engine) provisionalAlertMinutes() int {
	if e.cfg.AlwayswinProvisionalAlertMinutes > 0 {
		return e.cfg.AlwayswinProvisionalAlertMinutes
	}
	return DefaultProvisionalAlertMinutes
}

// checkProvisionalAlerts emails once for every filled trade that still has its
// provisional stop after the alert delay. The decision is durable
// (provisional_alerted_at), so a restart never repeats it; only a failed send
// is retried, in memory, no sooner than provisionalAlertRetry. Callers must
// not hold e.mu (SMTP may block). The provisional stop is never removed here.
func (e *Engine) checkProvisionalAlerts() {
	ctxs, err := e.st.CopyTrade().GetActiveContexts(e.traderID)
	if err != nil {
		return
	}
	now := e.clock()
	for _, ctx := range ctxs {
		if !ctx.ProvisionalStop || ctx.ProvisionalAlertedAt != nil || !TradeState(ctx.State).HasOpenPosition() {
			continue
		}
		delay := time.Duration(e.provisionalAlertMinutes()) * time.Minute
		opened := ctx.CreatedAt
		if ctx.OpenedAt != nil {
			opened = *ctx.OpenedAt
		}
		if now.Sub(opened) < delay {
			continue
		}
		e.alertMu.Lock()
		retryAt, waiting := e.provisionalRetryAt[ctx.ID]
		e.alertMu.Unlock()
		if waiting && now.Before(retryAt) {
			continue
		}
		trace := "reconcile-" + ctx.ID
		subject, body := e.provisionalAlertText(ctx)
		data := map[string]interface{}{"context_id": ctx.ID, "provisional_stop_loss": ctx.StopLossPrice}
		enabled, err := provisionalEmailEnabled(e.st)
		if err != nil {
			e.events.Error(trace, ctx.EntrySignalID, ctx.RootMessageID, EvExecutionError, "临时止损提醒：邮件设置读取失败："+err.Error(), data)
			e.retryProvisionalAlert(ctx.ID, now)
			continue
		}
		if !enabled {
			e.events.Warn(trace, ctx.EntrySignalID, ctx.RootMessageID, EvRiskUpdated, "邮件通知未启用，未发送提醒："+subject, data)
			e.markProvisionalAlerted(trace, ctx, now)
			continue
		}
		if err = sendProvisionalAlert(e.st, subject, body); err != nil {
			e.events.Error(trace, ctx.EntrySignalID, ctx.RootMessageID, EvExecutionError, fmt.Sprintf("临时止损提醒邮件发送失败，%s 后重试：%v", provisionalAlertRetry, err), data)
			e.retryProvisionalAlert(ctx.ID, now)
			continue
		}
		e.events.Warn(trace, ctx.EntrySignalID, ctx.RootMessageID, EvRiskUpdated, "已发送提醒邮件："+subject, data)
		e.markProvisionalAlerted(trace, ctx, now)
	}
}

func (e *Engine) retryProvisionalAlert(id string, now time.Time) {
	e.alertMu.Lock()
	if e.provisionalRetryAt == nil {
		e.provisionalRetryAt = map[string]time.Time{}
	}
	e.provisionalRetryAt[id] = now.Add(provisionalAlertRetry)
	e.alertMu.Unlock()
}

func (e *Engine) markProvisionalAlerted(trace string, ctx *store.CopyTradeContext, now time.Time) {
	if _, err := e.st.CopyTrade().MarkProvisionalAlerted(ctx.ID, now); err != nil {
		e.events.Error(trace, ctx.EntrySignalID, ctx.RootMessageID, EvExecutionError, "临时止损提醒状态保存失败："+err.Error(), nil)
		// Never re-send every cycle because the marker did not persist.
		e.retryProvisionalAlert(ctx.ID, now)
		return
	}
	e.alertMu.Lock()
	delete(e.provisionalRetryAt, ctx.ID)
	e.alertMu.Unlock()
}

func (e *Engine) provisionalAlertText(ctx *store.CopyTradeContext) (string, string) {
	name := e.provisionalTraderName()
	subject := fmt.Sprintf("[跟单] %s %s 仍为临时止损，请手动设置", name, ctx.Symbol)
	direction := "做多"
	if ctx.Direction == string(DirectionShort) {
		direction = "做空"
	}
	avg := ctx.AvgFillPrice
	if avg <= 0 {
		avg = ctx.PlannedEntryPrice
	}
	opened := ctx.CreatedAt
	if ctx.OpenedAt != nil {
		opened = *ctx.OpenedAt
	}
	source := e.provisionalSourceText(ctx)
	if source == "" {
		source = "（未找到原始消息）"
	}
	body := fmt.Sprintf("作者开仓时没有给止损，系统按临时止损开仓；超过 %d 分钟作者仍未补充止损。临时止损会一直保留，请手动确认并设置止损。\n\n交易员：%s\n标的：%s\n方向：%s\n数量：%.8g\n均价：%.8g\n临时止损价：%.8g\n开仓时间：%s\n\n来源消息原文：\n%s",
		e.provisionalAlertMinutes(), name, ctx.Symbol, direction, ctx.Quantity, avg, ctx.StopLossPrice, opened.UTC().Format("2006-01-02 15:04:05 UTC"), source)
	return subject, body
}

func (e *Engine) provisionalSourceText(ctx *store.CopyTradeContext) string {
	if ctx.RootMessageID != "" {
		if m, err := e.st.DiscordMessage().GetByMessageID(ctx.ChannelID, ctx.RootMessageID); err == nil && m != nil {
			return m.Content
		}
	}
	if ctx.EntrySignalID != "" {
		if sig, err := e.st.CopyTrade().GetSignal(ctx.EntrySignalID); err == nil && sig != nil {
			if m, err := e.st.DiscordMessage().GetByMessageID(sig.ChannelID, sig.MessageID); err == nil && m != nil {
				return m.Content
			}
		}
	}
	return ""
}
