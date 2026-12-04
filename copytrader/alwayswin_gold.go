package copytrader

import (
	"regexp"
	"strconv"
	"strings"

	"nofx/mcp"
	"nofx/store"
)

// This filter selects the asset-specific interpreter, never the trade intent.
var goldMention = regexp.MustCompile(`(?i)\b(GOLD|XAU(?:USD[T]?)?)\b|黄金|黃金`)
var goldNumber = regexp.MustCompile(`[0-9]+(?:\.[0-9]+)?`)

const alwayswinGoldPrompt = `Alwayswin gold: interpret the author's current text and original chart together. Decide what the author intends now. A chart can express stop, entry and targets visually without printed field names. Distinguish a trade from a scenario, POI, performance report or a projected later reversal. Quotes and previous messages give context only. Do not convert predictions into additional orders. If the current intent, source, instrument or a required price is ambiguous, return NEEDS_CONTEXT and explain the ambiguity. Preserve any unmet conditions. Return one gold instruction at most. Use symbol GOLD or XAU. For an action, action_evidence must quote the exact current body text with its source_id; explain the combined textual and visual evidence in reasoning. For every fixed entry, entry reference, stop and target, include a price_evidence array with {role:"entry"|"sl"|"tp",price:number,source_id:string,detail:string}. Use the exact supplied current image source ID when reading a chart. Describe the boundary or label for each price and distinguish price from distance, P&L and unrelated horizontal lines. A market entry can omit its reference price. A fixed protective stop is required to open. An unspecified TP is an empty list. Never infer quantity or leverage from the chart.`

type GoldPriceEvidence struct {
	Role     string  `json:"role"`
	Price    float64 `json:"price"`
	SourceID string  `json:"source_id"`
	Detail   string  `json:"detail"`
}

func (e *Engine) goldMessage(r MessageRules, msg *store.DiscordMessage) bool {
	if e.cfg == nil || !e.cfg.AlwayswinGold || !r.AlwayswinGold || !r.ParseImages || r.Profile != alwayswinProfile || r.SourceMode == "chroma" || e.exchangeType != "okx" {
		return false
	}
	for _, s := range buildBodySourceSegments(msg.Content, r.Profile) {
		if s.Role == "current" && goldMention.MatchString(s.Text) {
			return true
		}
	}
	return false
}

func isGold(raw string) bool {
	switch strings.ToUpper(strings.TrimPrefix(strings.TrimSpace(raw), "$")) {
	case "GOLD", "XAU", "XAUUSD", "XAUUSDT", "XAU/USD", "XAU/USDT":
		return true
	}
	return false
}
func resolveMessageInstrument(raw string, gold bool) (string, error) {
	if gold && isGold(raw) {
		return "XAUUSDT", nil
	}
	return ResolveInstrument(raw)
}

// Called after parsing and before saving the interpretation. Image identifiers
// come from the actual outbound multimodal request, not the attachment list.
func verifyGoldInterpretation(ins *SourceInterpretation, sources []SourceSegment, parts []mcp.ContentPart) *SourceInterpretation {
	if !ins.IsActionable() {
		return ins
	}
	if len(ins.Instructions) > 1 {
		return awSkip(ClassificationAmbiguous, "multiple gold instructions require review")
	}
	if len(ins.Instructions) == 1 {
		ins = ins.Instructions[0]
	}
	if !isGold(ins.Symbol) {
		return awSkip(ClassificationNeedsContext, "current signal does not identify one gold trade")
	}
	if skip, detail, _ := checkMessageEvidence(ins, sources, true); skip != SkipNone {
		return awSkip(ClassificationNeedsContext, detail)
	}
	images := map[string]bool{}
	for i, p := range parts {
		if i+1 < len(parts) && parts[i+1].ImageURL != nil && strings.HasPrefix(p.Text, "Current image source_id=") {
			images[strings.TrimPrefix(p.Text, "Current image source_id=")] = true
		}
	}
	for _, s := range sources {
		if s.Role == "current" && s.Image && !images[s.ID] {
			return awSkip(ClassificationNeedsContext, "gold chart was not supplied to the model")
		}
	}
	hasPrice := func(role string, price PriceSpec) bool {
		if price.Type != PriceFixed && price.Type != PriceMarket {
			return false
		}
		if !finite(price.Price) || price.Price <= 0 {
			return false
		}
		for _, v := range ins.PriceEvidence {
			if v.Role != role || v.Price != price.Price || strings.TrimSpace(v.Detail) == "" {
				continue
			}
			s := findSourceSegment(sources, v.SourceID)
			if s == nil || s.Role != "current" {
				continue
			}
			if s.Image {
				if images[s.ID] {
					return true
				}
				continue
			}
			for _, number := range goldNumber.FindAllString(strings.ReplaceAll(s.Text, ",", ""), -1) {
				if n, err := strconv.ParseFloat(number, 64); err == nil && n == price.Price {
					return true
				}
			}
		}
		return false
	}
	if ins.Action == ActionOpen || ins.Action == ActionAdd {
		if len(ins.StopLossLevels) != 1 || ins.StopLossLevels[0].Price.Type != PriceFixed || ins.StopLossLevels[0].Conditional != "" {
			return awSkip(ClassificationNeedsContext, "gold entry requires one evidenced hard stop")
		}
		for _, v := range ins.EntryOrders {
			if v.Price.Type == PriceMarket && v.Price.Price == 0 {
				continue
			}
			if !hasPrice("entry", v.Price) {
				return awSkip(ClassificationNeedsContext, "gold entry price evidence missing")
			}
		}
	}
	for _, sl := range ins.StopLossLevels {
		if ins.Action == ActionUpdateSL && sl.Conditional == "" && (sl.Price.Type == PriceEntry || sl.Price.Type == PriceBreakeven || sl.Price.Type == PriceTPLevel) {
			continue
		} // resolved from the uniquely correlated position
		if !hasPrice("sl", sl.Price) {
			return awSkip(ClassificationNeedsContext, "gold stop price evidence missing or image unavailable")
		}
	}
	for _, tp := range ins.TakeProfitLevels {
		if !hasPrice("tp", tp.Price) {
			return awSkip(ClassificationNeedsContext, "gold target price evidence missing or image unavailable")
		}
	}
	return ins
}

func checkMessageEvidence(ins *SourceInterpretation, sources []SourceSegment, gold bool) (SkipReason, string, error) {
	if !gold || !ins.IsActionable() {
		return ValidateActionEvidenceDetailed(ins, sources)
	}
	if !isGold(ins.Symbol) || ins.ActionEvidence == nil || strings.TrimSpace(ins.Reasoning) == "" {
		return SkipSourceEvidence, "missing current gold intent evidence", nil
	}
	s := findSourceSegment(sources, ins.ActionEvidence.SourceID)
	if s == nil || s.Role != "current" || s.Image || !goldMention.MatchString(s.Text) || strings.TrimSpace(ins.ActionEvidence.Text) == "" {
		return SkipSourceEvidence, "gold intent requires current author text", nil
	}
	if _, _, ok := findEvidenceSpan(s.Text, ins.ActionEvidence.Text); !ok {
		return SkipSourceEvidence, "gold action evidence not found in current source", nil
	}
	if len(ins.EligibilityConditions) > 0 {
		return SkipNeedsContext, "gold signal has unresolved conditions", nil
	}
	return SkipNone, "", nil
}
