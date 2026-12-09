package copytrader

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"nofx/store"
	"nofx/trader/types"
)

// TPPlanEntry is one planned take-profit order (persisted on the context).
type TPPlanEntry struct {
	ReplacedBy          string   `json:"replaced_by,omitempty"`
	ReplacementFilled   float64  `json:"replacement_filled,omitempty"`
	DesiredQuantity     *float64 `json:"desired_quantity,omitempty"`
	Ordinal             int      `json:"ordinal,omitempty"`
	Price               float64  `json:"price"`
	Quantity            float64  `json:"quantity"`
	OrderID             string   `json:"order_id,omitempty"`
	Filled              bool     `json:"filled,omitempty"`
	FilledQuantity      float64  `json:"filled_quantity,omitempty"`
	PriorFilledQuantity float64  `json:"prior_filled_quantity,omitempty"`
	Generation          int      `json:"generation,omitempty"`
	OrderKind           string   `json:"order_kind,omitempty"`
	ClientID            string   `json:"client_id,omitempty"`
	Status              string   `json:"status,omitempty"`
	// SyncedFill is this level's cumulative fill (see tpCumulativeFill) at
	// the moment tp_position_quantity was last persisted. Absent in older plans.
	SyncedFill *float64 `json:"synced_fill,omitempty"`
}

// Executor turns validated instructions into idempotent exchange operations.
// Failure policy per saga step:
//   - entry failed          => trade INVALID, nothing to roll back
//   - entry ok, SL failed   => retry, then EMERGENCY CLOSE (never hold naked)
//   - SL ok, TP failed      => keep position (protected), warn
type Executor struct {
	beforeEntrySubmit func(*store.CopyTradeOrder) error
	traderID          string
	ex                types.Trader
	gridEx            types.GridTrader // nil when the exchange has no native limit orders
	st                *store.Store
	events            *EventLogger
}

// NewExecutor wraps the exchange trader.
func NewExecutor(traderID string, ex types.Trader, st *store.Store, events *EventLogger) *Executor {
	gridEx, _ := ex.(types.GridTrader)
	return &Executor{traderID: traderID, ex: ex, gridEx: gridEx, st: st, events: events}
}

// retrySleep is time.Sleep, injectable so unit tests do not wait for real
// backoff delays.
var retrySleep = time.Sleep

// positionSideOf maps direction to the exchange positionSide parameter.
func positionSideOf(direction string) string {
	if direction == string(DirectionShort) {
		return "SHORT"
	}
	return "LONG"
}

// OpenPlan is the fully resolved, deterministic plan for an OPEN.
type OpenPlan struct {
	EntryDecisionJSON json.RawMessage
	RequestedStopLoss float64
	ExchangeID        string
	RulesSnapshotJSON string
	Symbol            string // canonical
	RawSymbol         string
	Direction         Direction
	EntryType         EntryPlanType
	EntryPrice        float64 // limit price (LIMIT) or market reference (MARKET)
	Quantity          float64
	Leverage          int
	StopLoss          float64
	TPPrices          []float64
	TPRatios          []float64
	TPOrdinals        []int
	TPOriginalPrices  []float64
	Sizing            *SizingResult
	RootMsgID         string
	ChannelID         string
	SplitReference    float64
	RiskBudget        float64
	MaxNotional       float64
	AvailableMargin   float64
	EntryTimeout      time.Duration
	SignalExpiresAt   time.Time
	BreakevenTPLevel  int
	// ProvisionalStop: StopLoss is the Alwayswin AI provisional stop, to be
	// replaced when the author posts one (see alwayswin_provisional.go).
	ProvisionalStop bool
}

// ExecuteOpen runs the OPEN saga and returns the created trade context.
func (x *Executor) ExecuteOpen(traceID, signalID string, plan *OpenPlan) (*store.CopyTradeContext, error) {
	// The account binding is resolved first so admission serializes per
	// exchange account rather than globally (see managedAdmission).
	exchangeID, err := x.st.CopyTrade().TraderExchangeID(x.traderID)
	if err != nil {
		return nil, err
	}
	admission := admissionLock(exchangeID)
	admission.Lock()
	defer admission.Unlock()
	plan.ExchangeID = exchangeID
	owners, err := x.st.CopyTrade().AccountContexts(x.traderID, plan.Symbol, string(plan.Direction))
	if err != nil {
		return nil, err
	}
	if len(owners) > 0 {
		return nil, fmt.Errorf("account/symbol/direction already owned")
	}
	pos, err := x.freshPosition(plan.Symbol, string(plan.Direction))
	if err != nil {
		return nil, err
	}
	if pos != nil && pos.qty > 0 {
		return nil, fmt.Errorf("existing exchange position prevents exclusive admission")
	}
	orders, err := x.ex.GetOpenOrders(plan.Symbol)
	if err != nil {
		return nil, err
	}
	for _, o := range orders {
		if (o.PositionSide == string(plan.Direction)) || o.PositionSide == "BOTH" || o.PositionSide == "NET" || o.PositionSide == "" {
			return nil, fmt.Errorf("unattributed pending order prevents exclusive admission")
		}
	}
	if plan.RequestedStopLoss == 0 {
		plan.RequestedStopLoss = plan.StopLoss
	}
	normalized, _, _, err := x.normalizeStop(plan.Symbol, plan.StopLoss)
	if err != nil {
		return nil, err
	}
	plan.StopLoss = normalized
	if _, ok := x.ex.(types.ManagedOrderTrader); ok {
		return x.executeManagedOpen(traceID, signalID, plan)
	}
	x.logEntryPlan(traceID, signalID, plan, []map[string]interface{}{{"type": plan.EntryType, "price": plan.EntryPrice, "quantity": plan.Quantity, "risk_fraction": 1}})
	if err := x.ex.SetLeverage(plan.Symbol, plan.Leverage); err != nil {
		return nil, fmt.Errorf("configured leverage rejected: %w", err)
	}

	qtyStr, err := x.ex.FormatQuantity(plan.Symbol, plan.Quantity)
	if err == nil {
		if q, perr := strconv.ParseFloat(qtyStr, 64); perr == nil && q > 0 {
			// Unit-mismatch guard: precision alignment may only nudge the
			// quantity (flooring to one step cuts at most ~50%; rounding up
			// adds at most half a step). A larger deviation means the
			// exchange returned a different UNIT (e.g. contract count
			// instead of base asset) — submitting it would trade a wildly
			// wrong size, so refuse instead.
			if q > plan.Quantity*1.5 || q < plan.Quantity*0.5 {
				x.events.Error(traceID, signalID, "", EvExecutionError,
					fmt.Sprintf("quantity sanity check failed: planned %.8g, formatted %.8g — unit mismatch suspected, order refused", plan.Quantity, q), nil)
				return nil, fmt.Errorf("quantity sanity check failed: planned %.8g vs formatted %.8g (unit mismatch suspected)", plan.Quantity, q)
			}
			plan.Quantity = q
		}
	}
	if plan.Quantity <= 0 {
		return nil, fmt.Errorf("quantity is zero after precision formatting")
	}

	ctx := &store.CopyTradeContext{
		ID:         uuid.NewString(),
		ExchangeID: plan.ExchangeID, RulesSnapshotJSON: plan.RulesSnapshotJSON, EntrySignalID: signalID, RequestedStopLoss: plan.RequestedStopLoss,
		TraderID:          x.traderID,
		ChannelID:         plan.ChannelID,
		RootMessageID:     plan.RootMsgID,
		Symbol:            plan.Symbol,
		RawSymbol:         plan.RawSymbol,
		Direction:         string(plan.Direction),
		State:             string(StateNew),
		PlannedEntryPrice: plan.EntryPrice,
		Quantity:          plan.Quantity,
		Leverage:          plan.Leverage,
		StopLossPrice:     plan.StopLoss,
		TPRecipeJSON:      planRecipeJSON(plan),
		BreakevenAfterTP:  plan.BreakevenTPLevel > 0,
		BreakevenTPLevel:  plan.BreakevenTPLevel,
		ProvisionalStop:   plan.ProvisionalStop,
	}
	if plan.EntryTimeout > 0 {
		deadline := time.Now().UTC().Add(plan.EntryTimeout)
		ctx.EntryDeadline = &deadline
	}
	if err := x.st.CopyTrade().CreateContext(ctx); err != nil {
		return nil, fmt.Errorf("failed to persist trade context: %w", err)
	}

	switch plan.EntryType {
	case EntryPlanMarket:
		return x.executeMarketOpen(traceID, signalID, plan, ctx)
	case EntryPlanLimit:
		return x.executeLimitOpen(traceID, signalID, plan, ctx)
	default:
		x.markContext(ctx, StateInvalid, map[string]interface{}{"last_error": "unsupported entry plan"})
		return ctx, fmt.Errorf("unsupported entry plan %q", plan.EntryType)
	}
}

func (x *Executor) executeMarketOpen(traceID, signalID string, plan *OpenPlan, ctx *store.CopyTradeContext) (*store.CopyTradeContext, error) {
	if err := x.persistContext(ctx, map[string]interface{}{"last_action": "ENTRY_SUBMITTING"}); err != nil {
		return ctx, err
	}
	start := time.Now()
	var order map[string]interface{}
	var err error
	if plan.Direction == DirectionLong {
		order, err = x.ex.OpenLong(plan.Symbol, plan.Quantity, plan.Leverage)
	} else {
		order, err = x.ex.OpenShort(plan.Symbol, plan.Quantity, plan.Leverage)
	}
	if err != nil {
		x.updateContext(ctx, map[string]interface{}{"last_error": "ENTRY_OUTCOME_UNKNOWN: " + err.Error()})
		x.events.Error(traceID, signalID, "", EvExecutionError, fmt.Sprintf("market entry failed: %v", err), nil)
		return ctx, fmt.Errorf("market entry failed: %w", err)
	}
	orderID := orderIDString(order)
	x.events.Success(traceID, signalID, "", EvEntrySubmitted,
		fmt.Sprintf("market %s %s qty=%.8g", plan.Direction, plan.Symbol, plan.Quantity),
		time.Since(start).Milliseconds(),
		map[string]interface{}{"order_id": orderID, "type": "MARKET"})

	// Confirm the actual fill (price can differ from the signal reference).
	avgPrice, filledQty := x.confirmFill(plan.Symbol, orderID, plan.Quantity, plan.EntryPrice)
	now := time.Now().UTC()
	if err := x.persistContext(ctx, map[string]interface{}{
		"state":          string(StateOpen),
		"entry_order_id": orderID,
		"avg_fill_price": avgPrice,
		"quantity":       filledQty,
		"opened_at":      &now,
	}); err != nil {
		return ctx, err
	}
	x.events.Success(traceID, signalID, "", EvEntryFilled,
		fmt.Sprintf("filled %s %s qty=%.8g avg=%.8g", plan.Direction, plan.Symbol, filledQty, avgPrice), 0,
		map[string]interface{}{"avg_price": avgPrice, "filled_qty": filledQty})

	// Effective risk audit: market fills away from the reference silently
	// inflate the loss if the SL hits.
	if plan.StopLoss > 0 && plan.Sizing != nil && plan.Sizing.EstimatedRiskUSD > 0 {
		eff := EffectiveRisk(filledQty, avgPrice, plan.StopLoss)
		if eff > plan.Sizing.EstimatedRiskUSD*1.5 {
			x.events.Warn(traceID, signalID, "", EvRiskRejected,
				fmt.Sprintf("effective risk $%.2f exceeds planned $%.2f by >50%% (slippage)", eff, plan.Sizing.EstimatedRiskUSD), nil)
		}
	}

	if err := x.placeProtections(traceID, signalID, plan, ctx, filledQty, avgPrice); err != nil {
		return ctx, err
	}
	return ctx, nil
}

func (x *Executor) executeLimitOpen(traceID, signalID string, plan *OpenPlan, ctx *store.CopyTradeContext) (*store.CopyTradeContext, error) {
	if x.gridEx == nil {
		// No native limit orders on this exchange: refuse rather than fake it.
		x.markContext(ctx, StateInvalid, map[string]interface{}{"last_error": "exchange does not support limit entry"})
		return ctx, fmt.Errorf("exchange does not support limit entries")
	}
	side := "BUY"
	if plan.Direction == DirectionShort {
		side = "SELL"
	}
	clientID := "ct-" + ctx.ID[:8] + "-e"
	if err := x.persistContext(ctx, map[string]interface{}{"last_action": "ENTRY_SUBMITTING"}); err != nil {
		return ctx, err
	}
	res, err := x.gridEx.PlaceLimitOrder(&types.LimitOrderRequest{
		Symbol:       plan.Symbol,
		Side:         side,
		PositionSide: positionSideOf(string(plan.Direction)),
		Price:        plan.EntryPrice,
		Quantity:     plan.Quantity,
		Leverage:     plan.Leverage,
		ClientID:     clientID,
	})
	if err != nil {
		x.updateContext(ctx, map[string]interface{}{"last_error": "ENTRY_OUTCOME_UNKNOWN: " + err.Error()})
		x.events.Error(traceID, signalID, "", EvExecutionError, fmt.Sprintf("limit entry failed: %v", err), nil)
		return ctx, fmt.Errorf("limit entry failed: %w", err)
	}
	// Ratios already live in the versioned TPRecipe. TPPlan contains actual
	// order quantities only, and is created when the entry starts filling.
	if err := x.persistContext(ctx, map[string]interface{}{
		"state":          string(StateEntryPending),
		"entry_working":  true,
		"entry_order_id": res.OrderID,
		"tp_plan_json":   "",
	}); err != nil {
		return ctx, err
	}
	x.events.Success(traceID, signalID, "", EvEntrySubmitted,
		fmt.Sprintf("limit %s %s qty=%.8g @ %.8g", plan.Direction, plan.Symbol, plan.Quantity, plan.EntryPrice), 0,
		map[string]interface{}{"order_id": res.OrderID, "type": "LIMIT"})
	return ctx, nil
}

// placeProtections sets SL first (mandatory), then the TP ladder.
// Called for market fills immediately and by the reconciler after limit fills.
func (x *Executor) placeProtections(traceID, signalID string, plan *OpenPlan, ctx *store.CopyTradeContext, filledQty, avgPrice float64) error {

	// --- Stop loss (mandatory, retried, emergency close on failure) ---
	slErr := x.setStopProtection(traceID, signalID, ctx, filledQty, plan.StopLoss)
	if slErr != nil {
		if errors.Is(slErr, ErrProtectionUnconfirmed) {
			return slErr
		}
		x.events.Error(traceID, signalID, "", EvEmergencyClose,
			fmt.Sprintf("stop loss placement failed (%v) — closing position immediately", slErr), nil)
		if closeErr := x.emergencyClose(traceID, signalID, plan.Symbol, string(plan.Direction)); closeErr != nil {
			// Both SL and emergency close failed: the position is live and
			// unprotected. Keep the context in its non-terminal state so the
			// reconciler keeps retrying SL placement every cycle.
			x.updateContext(ctx, map[string]interface{}{
				"last_error": "UNPROTECTED: SL placement failed (" + slErr.Error() + ") and emergency close failed (" + closeErr.Error() + ")",
			})
			return fmt.Errorf("SL placement failed and emergency close failed — position UNPROTECTED, reconciler will retry: SL err: %v, close err: %w", slErr, closeErr)
		}
		x.markContext(ctx, StateClosed, map[string]interface{}{
			"last_error": "emergency close: SL placement failed: " + slErr.Error(),
		})
		return fmt.Errorf("SL placement failed, position emergency-closed: %w", slErr)
	}
	x.events.Success(traceID, signalID, "", EvSLSet,
		fmt.Sprintf("stop loss set @ %.8g (qty %.8g)", plan.StopLoss, filledQty), 0, nil)

	// --- Take profits (best effort; position already protected) ---
	tpPlan := x.placeTPLadder(traceID, signalID, plan, filledQty)
	tpJSON, _ := json.Marshal(tpPlan)
	return x.persistContext(ctx, map[string]interface{}{"tp_plan_json": string(tpJSON)})
}

// placeTPLadder places reduce-only limit TPs (maker fees) with quantities from
// the ACTUAL filled amount; falls back to trigger TPs without grid support.
func (x *Executor) placeTPLadder(traceID, signalID string, plan *OpenPlan, filledQty float64) []TPPlanEntry {
	if len(plan.TPPrices) == 0 {
		return nil
	}
	stepSize := x.detectStepSize(plan.Symbol, filledQty)
	quantities, err := SplitTPQuantities(filledQty, plan.TPRatios, stepSize, 0)
	if err != nil {
		x.events.Warn(traceID, signalID, "", EvExecutionError, fmt.Sprintf("TP quantity split failed: %v", err), nil)
		return nil
	}

	posSide := positionSideOf(string(plan.Direction))
	closeSide := "SELL"
	if plan.Direction == DirectionShort {
		closeSide = "BUY"
	}

	result := make([]TPPlanEntry, 0, len(plan.TPPrices))
	for i, price := range plan.TPPrices {
		if i >= len(quantities) || quantities[i] <= 0 {
			continue
		}
		entry := TPPlanEntry{Ordinal: planOrdinal(plan, i), Price: price, Quantity: quantities[i]}
		if x.gridEx != nil {
			res, err := x.gridEx.PlaceLimitOrder(&types.LimitOrderRequest{
				Symbol:       plan.Symbol,
				Side:         closeSide,
				PositionSide: posSide,
				Price:        price,
				Quantity:     quantities[i],
				ReduceOnly:   true,
				PostOnly:     false, // do not risk rejection when price is already through
			})
			if err != nil {
				x.events.Warn(traceID, signalID, "", EvExecutionError,
					fmt.Sprintf("TP%d limit order failed, falling back to trigger TP: %v", i+1, err), nil)
				if terr := x.ex.SetTakeProfit(plan.Symbol, posSide, quantities[i], price); terr != nil {
					x.events.Warn(traceID, signalID, "", EvExecutionError, fmt.Sprintf("TP%d trigger fallback failed: %v", i+1, terr), nil)
					continue
				}
			} else {
				entry.OrderID = res.OrderID
			}
		} else {
			if err := x.ex.SetTakeProfit(plan.Symbol, posSide, quantities[i], price); err != nil {
				x.events.Warn(traceID, signalID, "", EvExecutionError, fmt.Sprintf("TP%d trigger order failed: %v", i+1, err), nil)
				continue
			}
		}
		x.events.Success(traceID, signalID, "", EvTPSet,
			fmt.Sprintf("TP%d set @ %.8g qty=%.8g", i+1, price, quantities[i]), 0, nil)
		result = append(result, entry)
	}
	return result
}

// ExecuteClose closes a trade (full or partial). Idempotent: closing an
// already-flat position is a NOOP.
func (x *Executor) ExecuteClose(traceID, signalID string, ctx *store.CopyTradeContext, closeRatio float64) (SkipReason, error) {
	_, managed := x.ex.(types.ManagedOrderTrader)
	var intent *store.CopyTradeOrder
	if !managed && signalID != "" {
		row, skip, err := x.legacyExitIntent(ctx, signalID)
		if err != nil || skip != SkipNone {
			return skip, err
		}
		intent = row
	}
	if err := x.closeEntryEligibility(traceID, ctx, "EXIT_REQUESTED"); err != nil {
		if !errors.Is(err, errEntryCancelUnconfirmed) {
			if !managed {
				return SkipNone, fmt.Errorf("%w: %v", errExitNotSubmitted, err)
			}
			return SkipNone, err
		}
		// entry_disabled is already durable; a stuck entry cancel must not keep
		// the known position from being closed.
		x.events.Warn(traceID, signalID, "", EvExecutionError, "entry cancellation unconfirmed; entry eligibility closed, continuing exit: "+err.Error(), map[string]interface{}{"context_id": ctx.ID})
	}
	x.refreshTPProgress(traceID, ctx)
	if managed {
		return x.executeManagedClose(traceID, signalID, ctx, closeRatio)
	}
	return x.executeLegacyClose(traceID, signalID, ctx, closeRatio, intent)
}

// errExitNotSubmitted: a legacy-venue exit failed BEFORE any close order was
// sent (position lookup, entry cancel, intent persistence). Such an exit is
// safe to retry; anything that may have reached the venue is not.
var errExitNotSubmitted = errors.New("exit not submitted")

// Legacy exit ledger statuses. They are deliberately outside the managed
// order status set (no ownership/cleanup query treats them as live orders).
const (
	legacyExitIntent     = "INTENT"      // recorded, nothing sent
	legacyExitSending    = "SENDING"     // about to send: outcome unknown after a crash
	legacyExitSent       = "SENT"        // venue accepted the close
	legacyExitSendFailed = "SEND_FAILED" // send returned an error: outcome unknown
	legacyExitNotNeeded  = "NOT_NEEDED"  // already flat / nothing to send
)

// legacyExitIntent records (or reuses) the durable per-signal exit marker on
// venues without client-ID recovery, so recovery can prove "never sent".
func (x *Executor) legacyExitIntent(ctx *store.CopyTradeContext, signalID string) (*store.CopyTradeOrder, SkipReason, error) {
	rows, err := x.exitRows(ctx, signalID)
	if err != nil {
		return nil, SkipNone, fmt.Errorf("%w: %v", errExitNotSubmitted, err)
	}
	for _, r := range rows {
		switch r.Status {
		case legacyExitIntent:
			return r, SkipNone, nil
		case legacyExitSent, legacyExitNotNeeded:
			return nil, SkipDuplicate, nil
		default:
			return nil, SkipWaitingReconciliation, fmt.Errorf("previous close for this signal has unknown outcome (%s); not resending, manual review required", r.Status)
		}
	}
	row := x.newExitOrder(ctx, signalID, 0, 0, 0)
	row.Status = legacyExitIntent
	if err = x.st.CopyTrade().CreateOrder(row); err != nil {
		return nil, SkipNone, fmt.Errorf("%w: record exit intent: %v", errExitNotSubmitted, err)
	}
	return row, SkipNone, nil
}

// legacyExitRetryable reports whether recovery may resend a legacy exit:
// only when its durable intent exists and was never moved past INTENT.
func (x *Executor) legacyExitRetryable(ctx *store.CopyTradeContext, signalID string) bool {
	rows, err := x.exitRows(ctx, signalID)
	if err != nil || len(rows) == 0 {
		return false
	}
	for _, r := range rows {
		if r.Status != legacyExitIntent {
			return false
		}
	}
	return true
}

func (x *Executor) markLegacyExit(row *store.CopyTradeOrder, status string, updates map[string]interface{}) error {
	if row == nil {
		return nil
	}
	if updates == nil {
		updates = map[string]interface{}{}
	}
	updates["status"] = status
	if err := x.st.CopyTrade().UpdateOrder(row.ID, updates); err != nil {
		return err
	}
	row.Status = status
	return nil
}

// executeLegacyClose closes on venues without managed orders. Full closes send
// the close FIRST and remove the remaining SL/TP only after a fresh read shows
// the position flat, so a failed close never leaves the position unprotected.
func (x *Executor) executeLegacyClose(traceID, signalID string, ctx *store.CopyTradeContext, closeRatio float64, intent *store.CopyTradeOrder) (SkipReason, error) {
	pos, err := x.freshPosition(ctx.Symbol, ctx.Direction)
	if err != nil {
		return SkipNone, fmt.Errorf("%w: position lookup failed: %v", errExitNotSubmitted, err)
	}
	if pos == nil || pos.qty <= 0 {
		// Nothing on the exchange: reconcile the context.
		if err := x.markLegacyExit(intent, legacyExitNotNeeded, nil); err != nil {
			return SkipNone, fmt.Errorf("%w: %v", errExitNotSubmitted, err)
		}
		x.cancelTradeOrdersQuiet(ctx.Symbol, ctx.Direction)
		if err := x.markContext(ctx, StateClosed, map[string]interface{}{"last_action": "CLOSE(noop)"}); err != nil {
			return SkipNone, err
		}
		x.events.Info(traceID, signalID, "", EvTradeClosed, "position already flat (NOOP_ALREADY_FLAT)", nil)
		return SkipAlreadyFlat, nil
	}

	closeQty := pos.qty
	full := closeRatio <= 0 || closeRatio >= 100
	if !full {
		closeQty = pos.qty * closeRatio / 100
		// Exchange precision: an unrounded quantity gets rejected by most venues.
		if qtyStr, ferr := x.ex.FormatQuantity(ctx.Symbol, closeQty); ferr == nil {
			if q, perr := strconv.ParseFloat(qtyStr, 64); perr == nil && q > 0 {
				closeQty = q
			}
		}
		if closeQty <= 0 {
			if err := x.markLegacyExit(intent, legacyExitNotNeeded, nil); err != nil {
				return SkipNone, fmt.Errorf("%w: %v", errExitNotSubmitted, err)
			}
			x.events.Info(traceID, signalID, "", EvSignalSkipped,
				fmt.Sprintf("partial close skipped: %.0f%% of %.8g rounds to zero", closeRatio, pos.qty), nil)
			return SkipAlreadyFlat, nil
		}
		if closeQty >= pos.qty {
			full = true
		}
	}

	// From here on the close may reach the venue: never resend automatically.
	if err := x.markLegacyExit(intent, legacyExitSending, map[string]interface{}{"quantity": closeQty, "price": pos.entryPrice}); err != nil {
		return SkipNone, fmt.Errorf("%w: record exit submission: %v", errExitNotSubmitted, err)
	}
	start := time.Now()
	if ctx.Direction == string(DirectionLong) {
		_, err = x.ex.CloseLong(ctx.Symbol, closeQty)
	} else {
		_, err = x.ex.CloseShort(ctx.Symbol, closeQty)
	}
	if err != nil {
		_ = x.markLegacyExit(intent, legacyExitSendFailed, map[string]interface{}{"last_error": err.Error()})
		x.events.Error(traceID, signalID, "", EvExecutionError, fmt.Sprintf("close failed: %v", err), nil)
		return SkipNone, fmt.Errorf("close failed: %w", err)
	}
	if err := x.markLegacyExit(intent, legacyExitSent, nil); err != nil {
		x.events.Warn(traceID, signalID, "", EvExecutionError, "close sent but its ledger update failed: "+err.Error(), nil)
	}
	x.events.Success(traceID, signalID, "", EvCloseSubmitted,
		fmt.Sprintf("close %s %.8g/%.8g (%.0f%%)", ctx.Symbol, closeQty, pos.qty, math.Min(closeRatio, 100)),
		time.Since(start).Milliseconds(), nil)

	if full {
		// Only a confirmed flat position releases its stop loss and TPs.
		fresh, ferr := x.freshPosition(ctx.Symbol, ctx.Direction)
		if ferr != nil || (fresh != nil && fresh.qty > 0) {
			if err := x.markContext(ctx, StateClosePending, map[string]interface{}{"last_action": "CLOSE_SUBMITTED"}); err != nil {
				return SkipNone, err
			}
			x.events.Info(traceID, signalID, "", EvReconcile, fmt.Sprintf("close sent for %s; protections stay until the position is confirmed flat", ctx.Symbol), nil)
			return SkipNone, nil
		}
		x.cancelTradeOrdersQuiet(ctx.Symbol, ctx.Direction)
		if err := x.markContext(ctx, StateClosed, map[string]interface{}{"last_action": "CLOSE"}); err != nil {
			return SkipNone, err
		}
		x.events.Success(traceID, signalID, "", EvTradeClosed, fmt.Sprintf("trade %s closed", ctx.Symbol), 0, nil)
	} else {
		remaining := pos.qty - closeQty
		if err := x.persistContext(ctx, map[string]interface{}{"quantity": remaining, "last_action": "REDUCE"}); err != nil {
			return SkipNone, err
		}
		if err := x.restoreRemainingProtections(traceID, signalID, ctx, remaining); err != nil {
			return SkipNone, fmt.Errorf("reduction filled; remaining protections need reconciliation: %w", err)
		}
		x.events.Success(traceID, signalID, "", EvTradeUpdated,
			fmt.Sprintf("partial close done, remaining %.8g", remaining), 0, nil)
	}
	return SkipNone, nil
}

// ExecuteUpdateSL preserves the existing fixed-price execution interface.
func (x *Executor) ExecuteUpdateSL(traceID, signalID string, ctx *store.CopyTradeContext, newPrice float64) (SkipReason, error) {
	return x.ExecuteUpdateSLSpec(traceID, signalID, ctx, PriceSpec{Type: PriceFixed, Price: newPrice})
}

// Resolve entry-relative stops after cancellation settles any racing fills.
func (x *Executor) ExecuteUpdateSLSpec(traceID, signalID string, ctx *store.CopyTradeContext, spec PriceSpec) (SkipReason, error) {
	if err := x.closeEntryEligibility(traceID, ctx, "STOP_UPDATE"); err != nil {
		if !errors.Is(err, errEntryCancelUnconfirmed) {
			return SkipNone, err
		}
		// entry_disabled is durable; protect the known position regardless.
		x.events.Warn(traceID, signalID, "", EvExecutionError, "entry cancellation unconfirmed; entry eligibility closed, continuing stop update: "+err.Error(), map[string]interface{}{"context_id": ctx.ID})
	}
	pos, err := x.freshPosition(ctx.Symbol, ctx.Direction)
	if err != nil {
		return SkipNone, fmt.Errorf("position lookup failed: %w", err)
	}
	if pos == nil || pos.qty <= 0 {
		// One flat read is not proof of a close: the reconciler closes the
		// trade (and cleans its orders) only after two consecutive misses.
		x.events.Info(traceID, signalID, "", EvSignalSkipped, "UPDATE_SL skipped: no live position on this read (SKIPPED_NO_POSITION); trade closure is left to reconciliation", nil)
		return SkipNoPosition, nil
	}
	entry := ctx.AvgFillPrice
	if ctx.ExecutionVersion == 0 && pos.entryPrice > 0 {
		entry = pos.entryPrice
	}
	newPrice := resolveContextPrice(spec, ctx, entry)
	if newPrice <= 0 {
		return SkipUnsupportedPriceSpec, nil
	}
	if spec.Type == PriceEntry || spec.Type == PriceBreakeven {
		if err := x.ensureStopProtection(traceID, signalID, ctx, pos.qty); err != nil {
			return SkipNone, err
		}
		if tighterStop(ctx.Direction, ctx.StopLossPrice, newPrice) {
			newPrice = ctx.StopLossPrice
		}
	}

	if err := x.setStopProtection(traceID, signalID, ctx, pos.qty, newPrice); err != nil {
		return SkipNone, err
	}
	newPrice = ctx.StopLossPrice

	updates := map[string]interface{}{"stop_loss_price": newPrice, "last_action": "UPDATE_SL"}
	// Moving the stop to (or past) entry makes the trade risk-free.
	if entry > 0 {
		entry, _, _, _ = x.normalizeStop(ctx.Symbol, entry)
		if (ctx.Direction == string(DirectionLong) && newPrice >= entry) ||
			(ctx.Direction == string(DirectionShort) && newPrice <= entry) {
			if CanTransition(TradeState(ctx.State), StateBreakeven) {
				updates["state"] = string(StateBreakeven)
				updates["breakeven_applied"] = true
			}
		}
	}
	if err := x.persistContext(ctx, updates); err != nil {
		return SkipNone, err
	}
	x.events.Success(traceID, signalID, "", EvSLSet,
		fmt.Sprintf("stop loss confirmed at %.8g (qty %.8g)", newPrice, pos.qty), 0, nil)
	return SkipNone, nil
}

// ExecuteUpdateTP replaces the take-profit ladder for the remaining position.
func (x *Executor) ExecuteUpdateTP(traceID, signalID string, ctx *store.CopyTradeContext, prices, ratios []float64) (SkipReason, error) {
	return x.updateTakeProfits(traceID, signalID, ctx, prices, ratios)
}

// ExecuteCancel cancels an unfilled entry order. It only marks the context
// CANCELLED once the exchange confirms the order is gone; a filled-in-race
// order stays ENTRY_PENDING so the reconciler converts it to OPEN and places
// protections instead of orphaning the position.
func (x *Executor) ExecuteCancel(traceID, signalID string, ctx *store.CopyTradeContext) (SkipReason, error) {
	if err := x.closeEntryEligibility(traceID, ctx, "CANCEL"); err != nil {
		return SkipNone, err
	}
	if ctx.Quantity > 0 && ctx.OpenedAt != nil {
		return SkipNone, x.restoreRemainingProtections(traceID, signalID, ctx, ctx.Quantity)
	}
	return SkipNone, x.markContext(ctx, StateCancelled, map[string]interface{}{"last_action": "CANCEL"})
}

// emergencyClose force-closes a position after protection placement failed.
// Returns the close error so callers can avoid marking the trade terminal
// while an unprotected position may still be live on the exchange.
func (x *Executor) emergencyClose(traceID, signalID, symbol, direction string) error {
	var err error
	if direction == string(DirectionLong) {
		_, err = x.ex.CloseLong(symbol, 0) // 0 = close all
	} else {
		_, err = x.ex.CloseShort(symbol, 0)
	}
	if err != nil {
		// Worst case: position open without SL and close failed. Loudest alarm we have.
		x.events.Error(traceID, signalID, "", EvEmergencyClose,
			fmt.Sprintf("EMERGENCY CLOSE FAILED for %s %s — POSITION IS UNPROTECTED, manual action required: %v", symbol, direction, err), nil)
	}
	return err
}

// --- helpers ---

type positionInfo struct {
	qty        float64
	entryPrice float64
}

// findPosition locates the live position for symbol+direction.
func (x *Executor) findPosition(symbol, direction string) (*positionInfo, error) {
	positions, err := x.ex.GetPositions()
	if err != nil {
		return nil, err
	}
	return positionFromRows(positions, symbol, direction), nil
}

func positionFromRows(positions []map[string]interface{}, symbol, direction string) *positionInfo {
	wantSide := strings.ToLower(direction) // "long"/"short"
	for _, pos := range positions {
		s, _ := pos["symbol"].(string)
		if s != symbol {
			continue
		}
		side, _ := pos["side"].(string)
		if !strings.EqualFold(side, wantSide) {
			continue
		}
		qty, _ := pos["positionAmt"].(float64)
		if qty < 0 {
			qty = -qty
		}
		entry, _ := pos["entryPrice"].(float64)
		if qty > 0 {
			return &positionInfo{qty: qty, entryPrice: entry}
		}
	}
	return nil
}

// confirmFill polls the order status briefly for actual avg price / quantity,
// degrading to the reference values when the exchange is slow.
//
// The filled quantity is sanitized before being returned: contract-denominated
// exchanges report fills in contracts and convert with contracts*ctVal, whose
// float artifacts (414*0.1 = 41.400000000000006) would otherwise be persisted
// on the trade context and propagate into TP plans and later close math.
func (x *Executor) confirmFill(symbol, orderID string, fallbackQty, fallbackPrice float64) (avgPrice, filledQty float64) {
	avgPrice, filledQty = fallbackPrice, fallbackQty
	if orderID == "" {
		return
	}
	for attempt := 0; attempt < 5; attempt++ {
		status, err := x.ex.GetOrderStatus(symbol, orderID)
		if err == nil {
			st, _ := status["status"].(string)
			if st == "FILLED" {
				if p, ok := status["avgPrice"].(float64); ok && p > 0 {
					avgPrice = p
				}
				if q, ok := status["executedQty"].(float64); ok && q > 0 {
					filledQty = types.SanitizeBaseQuantity(q)
				}
				return
			}
		}
		time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
	}
	return
}

// detectStepSize infers the quantity step from FormatQuantity's precision.
func (x *Executor) detectStepSize(symbol string, sampleQty float64) float64 {
	formatted, err := x.ex.FormatQuantity(symbol, sampleQty)
	if err != nil {
		return 0
	}
	if idx := strings.Index(formatted, "."); idx >= 0 {
		decimals := len(strings.TrimRight(formatted[idx+1:], "0"))
		if decimals == 0 {
			decimals = len(formatted[idx+1:])
		}
		return math.Pow(10, -float64(decimals))
	}
	return 1
}

func (x *Executor) cancelAllQuiet(symbol string) {
	if err := x.ex.CancelAllOrders(symbol); err != nil {
		x.events.Warn("", "", "", EvOrderCancelled, fmt.Sprintf("cancel orders for %s failed: %v", symbol, err), nil)
	}
}

// sideAwareCanceller is implemented by exchanges that can cancel only the
// orders belonging to one hedge-mode position side.
type sideAwareCanceller interface {
	CancelOrdersBySide(symbol, positionSide string) error
}

// cancelTradeOrdersQuiet cancels the pending orders belonging to ONE trade
// (symbol + direction). In hedge mode both directions of a symbol can be live
// at once, each as its own trade context; a blanket CancelAllOrders would
// also kill the sibling direction's SL/TP (seen live: closing a BTCUSDT
// short cancelled the BTCUSDT long's stop loss, leaving it naked until the
// SL guard restored it a cycle later). Falls back to CancelAllOrders when the
// exchange cannot filter by side or the filtered cancel fails: a mistakenly
// cancelled sibling SL is restored by the SL guard, while an orphaned
// reduce-only order would fight future trades indefinitely.
func (x *Executor) cancelTradeOrdersQuiet(symbol, direction string) {
	if c, ok := x.ex.(sideAwareCanceller); ok {
		err := c.CancelOrdersBySide(symbol, positionSideOf(direction))
		if err == nil {
			return
		}
		x.events.Warn("", "", "", EvOrderCancelled,
			fmt.Sprintf("side-filtered cancel for %s %s failed, falling back to cancel-all: %v", symbol, direction, err), nil)
	}
	x.cancelAllQuiet(symbol)
}

// sideAwareSLCanceller is satisfied by exchanges that can cancel only the
// stop-loss orders of one position side (currently Binance futures and OKX).
type sideAwareSLCanceller interface {
	CancelStopLossOrdersBySide(symbol, positionSide string) error
}

// cancelStopLossOrders cancels the stop-loss orders of ONE trade
// (symbol + direction). In hedge mode a symbol-wide CancelStopLossOrders
// also removes the opposite direction's stop, leaving that sibling position
// naked until the SL guard restores it a cycle later. Falls back to the
// symbol-wide cancel when the exchange cannot filter by side or the filtered
// cancel fails (leaving a stale SL behind would fire at the wrong size).
func (x *Executor) cancelStopLossOrders(symbol, direction string) error {
	if c, ok := x.ex.(sideAwareSLCanceller); ok {
		err := c.CancelStopLossOrdersBySide(symbol, positionSideOf(direction))
		if err == nil {
			return nil
		}
		x.events.Warn("", "", "", EvOrderCancelled,
			fmt.Sprintf("side-filtered SL cancel for %s %s failed, falling back to symbol-wide: %v", symbol, direction, err), nil)
	}
	return x.ex.CancelStopLossOrders(symbol)
}

// checkStateTransition audits any update that changes the context state
// against the lifecycle table. Rewriting the current state is always allowed.
// A transition outside the table is a logic bug or a stale event: it is logged
// as an error for review. Only a malformed state value refuses the update.
func (x *Executor) checkStateTransition(ctx *store.CopyTradeContext, updates map[string]interface{}) error {
	raw, ok := updates["state"]
	if !ok {
		return nil
	}
	var to TradeState
	switch v := raw.(type) {
	case string:
		to = TradeState(v)
	case TradeState:
		to = v
	default:
		return fmt.Errorf("invalid trade state value %T", raw)
	}
	from := TradeState(ctx.State)
	if from == to || isSpuriousCloseRecovery(from, to, updates) {
		return nil
	}
	// Audit only: every existing write path is behaviour-tested, while refusing
	// a write the table did not anticipate could freeze a live trade in a stale
	// state. Unexpected transitions are surfaced loudly and still persisted.
	if _, err := Transition(from, to); err != nil {
		x.events.Error("reconcile-"+ctx.ID, "", "", EvExecutionError,
			fmt.Sprintf("%s %s: %v (not in lifecycle table; persisted, review required)", ctx.Symbol, ctx.Direction, err),
			map[string]interface{}{"context_id": ctx.ID, "from_state": string(from), "to_state": string(to)})
	}
	return nil
}

// persistContext writes updates with optimistic versioning (engine is the
// only writer per trader; versioning guards the reconciler races) and mirrors
// them onto ctx. State changes outside stateTransitions are audited.
func (x *Executor) persistContext(ctx *store.CopyTradeContext, updates map[string]interface{}) error {
	if err := x.checkStateTransition(ctx, updates); err != nil {
		return err
	}
	if err := x.st.CopyTrade().UpdateContextVersioned(ctx.ID, ctx.Version, updates); err != nil {
		return err
	}
	data, err := json.Marshal(updates)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(data, ctx); err != nil {
		return err
	}
	ctx.UpdatedAt = time.Now().UTC()
	return nil
}

func (x *Executor) updateContext(ctx *store.CopyTradeContext, updates map[string]interface{}) {
	if err := x.persistContext(ctx, updates); err != nil {
		x.events.Warn("", "", "", EvExecutionError, fmt.Sprintf("context update failed: %v", err), nil)
	}
}

func (x *Executor) markContext(ctx *store.CopyTradeContext, state TradeState, extra map[string]interface{}) error {
	updates := map[string]interface{}{"state": string(state)}
	if state == StateClosed {
		now := time.Now().UTC()
		updates["closed_at"] = &now
	}
	for k, v := range extra {
		updates[k] = v
	}
	return x.persistContext(ctx, updates)
}

func orderIDString(order map[string]interface{}) string {
	if order == nil {
		return ""
	}
	switch v := order["orderId"].(type) {
	case string:
		return v
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}
