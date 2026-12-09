package copytrader

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"nofx/store"
)

const alwayswinProfile = "alwayswin_v1"
const alwayswinMirrorWindow = 10 * time.Second

// Only complete primary-text instructions can authorize an action. Embeds in
// this feed are frequently old signal cards attached to a status notification.
var (
	awSeparator       = regexp.MustCompile("(?m)^-{5,}[ \\t]*$")
	awRole            = regexp.MustCompile(`<@&[0-9]+>`)
	awTitle           = regexp.MustCompile(`(?i)^(?:(long|short)\s+\$?(BTC|ETH|SOL)|\$?(BTC|ETH|SOL)\s+(long|short)s?)(?:\s+\d+x)?$`)
	awInlineField     = regexp.MustCompile(`(?i)[ \t]+(entry|sl|tp[1-4]?)[ \t]+([0-9])`)
	awField           = regexp.MustCompile(`(?i)^(entry|sl|tp([1-4])?)\s+([0-9]+(?:\.[0-9]+)?)$`)
	awClose           = regexp.MustCompile(`(?i)^(?:close|closed)\s+\$?(BTC|ETH|SOL)(?:\s+and\s+\$?(BTC|ETH|SOL))?(?:\s+(short|long)s?)?$`)
	awClosed          = regexp.MustCompile(`(?i)^\$?(BTC|ETH|SOL)\s+(short|long)s?\s+closed$`)
	awAdjust          = regexp.MustCompile(`(?i)^adjust\s+\$?(BTC|ETH|SOL)\s+sl\s+([0-9]+(?:\.[0-9]+)?)$`)
	awPartial         = regexp.MustCompile(`(?i)^closed on partial profits(?:\s+(?:on\s+)?\$?(BTC|ETH|SOL))?$`)
	awProfit          = regexp.MustCompile(`(?i)^taken profits (?:here|her3)$`)
	awReport          = regexp.MustCompile(`(?i)^(?:#|hyperliquid futures|\+\$?\d|enjoy .*profits)`)
	awPlan            = regexp.MustCompile(`(?i)\b(if|once|until|wait|expecting|plan|poi|breaks|zone)\b`)
	awNamedLevels     = regexp.MustCompile(`(?i)^(?:adjust\s+)?\$?(BTC|ETH|SOL)\s+(sl|tp[1-4]?)\s+(.+)$`)
	awEnd             = regexp.MustCompile(`(?i)^\$?(BTC|ETH|SOL) closed(?: as well)?$`)
	awTranslatedPrice = regexp.MustCompile(`(?i)(入场|进场|止损|止盈)([1-4]?)(?:\s*[（(][^()（）]*[)）])?\s*[:：]?\s*([0-9]+(?:\.[0-9]+)?)`)
	awOppositeLong    = regexp.MustCompile(`(?i)做多|多头|\blong\b`)
	awOppositeShort   = regexp.MustCompile(`(?i)做空|空头|\bshort\b`)
	awCryptoSymbol    = regexp.MustCompile(`(?i)\b(?:BTC|ETH|SOL)\b`)
)

func awSkip(c Classification, reason string) *SourceInterpretation {
	return &SourceInterpretation{Classification: c, Action: ActionIgnore, Reasoning: reason}
}

func interpretAlwayswin(msg *store.DiscordMessage) *SourceInterpretation {
	ins, _ := classifyAlwayswin(msg)
	return ins
}

// awOutcome tells the opt-in AI mode which v1 results are final. It never
// changes the v1 interpretation itself.
type awOutcome int

const (
	awUnresolved awOutcome = iota // incomplete, ambiguous or plan-like: the model may read it
	awAction                      // complete instruction in the fixed grammar
	awReported                    // status, result or promotion broadcast
)

func classifyAlwayswin(msg *store.DiscordMessage) (*SourceInterpretation, awOutcome) {
	body := strings.TrimSpace(awRole.ReplaceAllString(strings.ReplaceAll(msg.Content, "\r\n", "\n"), ""))
	parts := awSeparator.Split(body, 2)
	en := strings.TrimSpace(parts[0])
	lines := strings.Split(awInlineField.ReplaceAllString(en, "\n${1} ${2}"), "\n")
	evidence := &ActionEvidence{SourceID: "body", Text: en}
	if head := awTitle.FindStringSubmatch(strings.TrimSpace(lines[0])); head != nil {
		symbol, dir := head[2]+head[3], head[1]+head[4]
		ins := &SourceInterpretation{Classification: ClassificationSignal, Action: ActionOpen, Symbol: strings.ToUpper(symbol), Direction: Direction(strings.ToUpper(dir)), ActionEvidence: evidence}
		for _, line := range lines[1:] {
			if strings.TrimSpace(line) == "" {
				continue
			}
			m := awField.FindStringSubmatch(strings.TrimSpace(line))
			if m == nil {
				return awSkip(ClassificationAmbiguous, "unrecognized card field or price range"), awUnresolved
			}
			n, err := strconv.ParseFloat(m[3], 64)
			if err != nil || !finite(n) || n <= 0 {
				return awSkip(ClassificationAmbiguous, "invalid card price"), awUnresolved
			}
			price := PriceSpec{Type: PriceFixed, Price: n}
			switch strings.ToLower(m[1]) {
			case "entry":
				if len(ins.EntryOrders) > 0 {
					return awSkip(ClassificationAmbiguous, "multiple entry prices"), awUnresolved
				}
				ins.EntryOrders = []EntryOrder{{OrderType: EntryLimit, Price: price}}
			case "sl":
				if len(ins.StopLossLevels) > 0 {
					return awSkip(ClassificationAmbiguous, "multiple stops"), awUnresolved
				}
				ins.StopLossLevels = []SLLevel{{Price: price}}
			default:
				ordinal := len(ins.TakeProfitLevels) + 1
				if ordinal > 4 || (m[2] != "" && m[2] != strconv.Itoa(ordinal)) {
					return awSkip(ClassificationAmbiguous, "unexpected target ordinal"), awUnresolved
				}
				ins.TakeProfitLevels = append(ins.TakeProfitLevels, TPLevel{Price: price})
			}
		}
		if len(ins.EntryOrders) != 1 || len(ins.StopLossLevels) != 1 || len(ins.TakeProfitLevels) == 0 {
			return awSkip(ClassificationNeedsContext, "incomplete entry card"), awUnresolved
		}
		if reason, err := ValidateInterpretation(ins, 0); reason != SkipNone || err != nil {
			return awSkip(ClassificationAmbiguous, "inconsistent entry, stop or targets"), awUnresolved
		}
		if len(parts) == 2 && conflictingAlwayswinTranslation(ins, parts[1]) {
			return awSkip(ClassificationAmbiguous, "translated card conflicts with primary fields"), awUnresolved
		}
		return ins, awAction
	}
	if m := awEnd.FindStringSubmatch(en); m != nil {
		return awCloseInstruction(m[1], "", evidence), awAction
	}
	if m := awClosed.FindStringSubmatch(en); m != nil {
		return awCloseInstruction(m[1], m[2], evidence), awAction
	}
	if m := awClose.FindStringSubmatch(en); m != nil {
		first := awCloseInstruction(m[1], m[3], evidence)
		if m[2] == "" || strings.EqualFold(m[1], m[2]) {
			return first, awAction
		}
		return &SourceInterpretation{Classification: ClassificationSignal, Action: ActionClose, Instructions: []*SourceInterpretation{first, awCloseInstruction(m[2], m[3], evidence)}}, awAction
	}
	if m := awAdjust.FindStringSubmatch(en); m != nil {
		price, err := strconv.ParseFloat(m[2], 64)
		if err != nil || price <= 0 {
			return awSkip(ClassificationAmbiguous, "invalid stop"), awUnresolved
		}
		return &SourceInterpretation{Classification: ClassificationSignal, Action: ActionUpdateSL, Symbol: strings.ToUpper(m[1]), StopLossLevels: []SLLevel{{Price: PriceSpec{Type: PriceFixed, Price: price}}}, ActionEvidence: evidence}, awAction
	}
	if update := alwayswinLevels(en, evidence); update != nil {
		return update, awAction
	}
	if m := awPartial.FindStringSubmatch(en); m != nil {
		if m[1] != "" || msg.ReplyToMessageID != "" {
			return &SourceInterpretation{Classification: ClassificationSignal, Action: ActionReduce, CloseMode: CloseModePartial, Symbol: strings.ToUpper(m[1]), TradeReference: TradeReference{ReplyMessageID: msg.ReplyToMessageID}, ActionEvidence: evidence}, awAction
		}
		return awSkip(ClassificationNeedsContext, "partial exit without a unique source trade"), awUnresolved
	}
	if awProfit.MatchString(en) {
		return awSkip(ClassificationAmbiguous, "profit report gives no exit quantity or named trade"), awUnresolved
	}
	if awReport.MatchString(en) {
		return awSkip(ClassificationIgnore, "status, result or conditional plan"), awReported
	}
	if awPlan.MatchString(en) {
		return awSkip(ClassificationIgnore, "status, result or conditional plan"), awUnresolved
	}
	return awSkip(ClassificationNeedsContext, "no complete supported instruction in current author text"), awUnresolved
}

// Supported split updates contain one named instrument and labelled prices.
// Mixed SL+TP follow-ups can describe an incomplete new setup. Require an
// independent management instruction before changing an older trade.
func alwayswinLevels(body string, evidence *ActionEvidence) *SourceInterpretation {
	lines := strings.Split(body, "\n")
	head := awNamedLevels.FindStringSubmatch(lines[0])
	if head == nil {
		return nil
	}
	lines[0] = head[2] + " " + head[3]
	ins := &SourceInterpretation{Classification: ClassificationSignal, Symbol: strings.ToUpper(head[1]), ActionEvidence: evidence}
	for _, line := range lines {
		field := awField.FindStringSubmatch(strings.TrimSpace(line))
		if field == nil {
			return nil
		}
		n, err := strconv.ParseFloat(field[3], 64)
		if err != nil || n <= 0 {
			return nil
		}
		price := PriceSpec{Type: PriceFixed, Price: n}
		switch strings.ToLower(field[1]) {
		case "entry":
			return nil
		case "sl":
			if len(lines) != 1 {
				return nil
			}
			ins.Action = ActionUpdateSL
			ins.StopLossLevels = []SLLevel{{Price: price}}
		default:
			ordinal := len(ins.TakeProfitLevels) + 1
			if ordinal > 4 || (field[2] != "" && field[2] != strconv.Itoa(ordinal)) {
				return nil
			}
			ins.Action = ActionUpdateTP
			ins.TakeProfitLevels = append(ins.TakeProfitLevels, TPLevel{Price: price})
		}
	}
	return ins
}

func conflictingAlwayswinTranslation(ins *SourceInterpretation, text string) bool {
	if (ins.Direction == DirectionShort && awOppositeLong.MatchString(text)) || (ins.Direction == DirectionLong && awOppositeShort.MatchString(text)) {
		return true
	}
	for _, symbol := range awCryptoSymbol.FindAllString(text, -1) {
		if !strings.EqualFold(symbol, ins.Symbol) {
			return true
		}
	}
	target := 0
	for _, m := range awTranslatedPrice.FindAllStringSubmatch(text, -1) {
		var want float64
		switch m[1] {
		case "入场", "进场":
			want = ins.EntryOrders[0].Price.Price
		case "止损":
			want = ins.StopLossLevels[0].Price.Price
		case "止盈":
			if target >= len(ins.TakeProfitLevels) || (m[2] != "" && m[2] != strconv.Itoa(target+1)) {
				return true
			}
			want = ins.TakeProfitLevels[target].Price.Price
			target++
		}
		n, err := strconv.ParseFloat(m[3], 64)
		if err != nil || n != want {
			return true
		}
	}
	return false
}

func awCloseInstruction(symbol, direction string, evidence *ActionEvidence) *SourceInterpretation {
	return &SourceInterpretation{Classification: ClassificationSignal, Action: ActionClose, CloseMode: CloseModeFull, Symbol: strings.ToUpper(symbol), Direction: Direction(strings.ToUpper(direction)), ActionEvidence: evidence}
}

// Check the archive in message time so replay and live use the same window.
// Never read an edit made after the message being evaluated.
func (e *Engine) checkAlwayswinMirror(msg *store.DiscordMessage, ins *SourceInterpretation, dryRun bool) (*SourceInterpretation, error) {
	if ins.Action != ActionOpen || !ins.IsActionable() {
		return ins, nil
	}
	if msg.AuthorID == "" || msg.MessageTimestamp.IsZero() {
		return awSkip(ClassificationNeedsContext, "missing author or timestamp for mirror check"), nil
	}
	peers, err := e.st.DiscordMessage().MirrorCandidates(e.traderID, msg, alwayswinMirrorWindow, dryRun)
	if err != nil {
		return nil, err
	}
	facts := duplicateInstructionFacts(ins)
	for _, p := range peers {
		other := interpretAlwayswin(&p)
		if other.Action == ActionOpen && other.Symbol == ins.Symbol && duplicateInstructionFacts(other) == facts {
			return awSkip(ClassificationIgnore, "duplicate of Alwayswin card "+p.MessageID), nil
		}
	}
	return ins, nil
}
