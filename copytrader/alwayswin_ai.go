package copytrader

import (
	"regexp"
	"strconv"
	"strings"

	"nofx/mcp"
	"nofx/store"
)

// Opt-in Alwayswin AI mode. Complete fixed-grammar instructions and status
// broadcasts stay deterministic; every other current message is read by the
// configured model and then has to pass the evidence checks below.
const alwayswinAIPrompt = `Alwayswin: decide what the author intends right now from the current English body. The English text before the "-----" separator is authoritative; the Chinese text after it is only a translation and can never add, remove or change an instrument, direction or price. Embeds, quotes, replies and previous messages are old cards or context and never supply an action or a price.
Classify the intent as one of: a trade to open now; management of an existing trade (move stop, close, reduce, change target); a plan, POI, scenario, watchlist, opinion or prediction; or a performance/status report. Plans, POIs, "setup", "targeting", "i will wait", "i will consider", "expected play" and predictions are IGNORE and are never converted into orders. Reports such as "+$93k profits", "#BTC/USDT All entries achieved", "Closed at stoploss", "Taken profits here" or "Enjoy your profits" are IGNORE.
Market entries: "Short $BTC / Sl 49000 / Tp 44000", "Take back $BTC short / Sl 53k / T0 41000" and "Long $SOL / SL 51" open now at market (entry_orders [{"order_type":"MARKET","price":{"type":"MARKET"}}]). "Long back $BTC and $ETH / SL $BTC 40K / SL $ETH 1240" opens two trades, each with its own stop; use "instructions" with one OPEN per instrument. "$ETH long at 1331 / sl 1243" is a LIMIT entry at 1331. "Still on $BTC short / Sl 50,000" moves the stop of the existing trade (UPDATE_SL).
Prices: 53k means 53000, 40K means 40000, 50,000 means 50000. "T0", "T", "Tp" and "TP" label targets. The author's leverage (e.g. 20x) never changes quantity; ignore it. Never invent a price. If no stop is stated, leave stop_loss_levels empty; do not derive one. An unspecified target is an empty list.
Only futures trades are copied: spot buying or accumulation advice is IGNORE.
Every executable instruction (top level, or each element of "instructions") must carry its own action_evidence {source_id, text}. Its text must be one contiguous span copied character for character from the current English body: never rephrase, shorten, drop words or join separate parts. When one phrase acts on several instruments, quote that whole phrase in each instruction, e.g. "Long back $BTC and $ETH" for both the BTC and the ETH entry. Each instruction also carries and its own price_evidence array with one {role:"entry"|"sl"|"tp",price:number,source_id:string,detail:string} for every fixed entry, entry reference, stop and target, where price is the normalized number and detail quotes how the author wrote it. If the current intent, instrument or a required price is unclear, return NEEDS_CONTEXT and explain why.`

var (
	awAINumber = regexp.MustCompile(`(?i)([0-9]{1,3}(?:,[0-9]{3})+|[0-9]+)(\.[0-9]+)?(k)?\b`)
	awAITicker = regexp.MustCompile(`(?i)\$([A-Z][A-Z0-9]{1,14})\b|\b(BTC|ETH|SOL|GOLD|SILVER|XAU|XAG)\b`)
	// Hedged or conditional wording in the authoritative English text. "zone"
	// is deliberately absent: "long at 43950 zone" is a stated limit entry.
	awAIHedge  = regexp.MustCompile(`(?i)\b(if|once|until|wait|waiting|expect|expected|expecting|plan|plans|planning|poi|consider|considering|maybe|might|perhaps|scenario|targeting)\b`)
	awAISpaces = regexp.MustCompile(`\s+`)
	// Spot buying or accumulation advice. "Good spot to long" stays with the
	// model; only spot-market wording and accumulation are matched.
	awAISpot = regexp.MustCompile(`(?i)\b(?:on|in|for|buy|buying|accumulate|accumulating|hold|holding)\s+(?:the\s+)?spot\b|\bspot\s+(?:only|market|buys?|bags?|holdings?|accumulation)\b|\baccumulat(?:e|es|ed|ing|ion)\b`)
)

const alwayswinSpotDetail = "spot buying or accumulation advice; only futures trades are copied"

// alwayswinAIPrecheck settles a model-routed message without a model call:
// spot advice is never a futures order, and a mirrored post is a duplicate.
func (e *Engine) alwayswinAIPrecheck(msg *store.DiscordMessage, dryRun bool) (*SourceInterpretation, error) {
	if awAISpot.MatchString(alwayswinPrimary(msg.Content)) {
		return awSkip(ClassificationIgnore, alwayswinSpotDetail), nil
	}
	return e.alwayswinAIDuplicate(msg, dryRun)
}

const alwayswinAIStopText = "Alwayswin entry requires an evidenced hard stop"

var alwayswinAIVerifyText = awVerifyText{
	stop:  alwayswinAIStopText,
	entry: "Alwayswin entry price evidence missing from current author text",
	sl:    "Alwayswin stop price evidence missing from current author text",
	tp:    "Alwayswin target price evidence missing from current author text",
}

// alwayswinAIEnabled reads only the frozen rule snapshot so live processing
// and replay of the same signal route identically.
func alwayswinAIEnabled(r MessageRules) bool {
	return r.AlwayswinAI && r.Profile == alwayswinProfile && r.SourceMode != "chroma" && r.Version >= 4
}

// alwayswinAIMessage reports whether this message is interpreted by the model
// under the AI mode. Gold messages keep their own route.
func (e *Engine) alwayswinAIMessage(r MessageRules, msg *store.DiscordMessage) bool {
	if !alwayswinAIEnabled(r) || e.goldMessage(r, msg) {
		return false
	}
	_, outcome := classifyAlwayswin(msg)
	return outcome == awUnresolved
}

// alwayswinPrimary is the authoritative English text before the separator.
func alwayswinPrimary(content string) string {
	body := strings.TrimSpace(awRole.ReplaceAllString(strings.ReplaceAll(content, "\r\n", "\n"), ""))
	return strings.TrimSpace(awSeparator.Split(body, 2)[0])
}

func alwayswinMirrorText(content string) string {
	return strings.TrimSpace(awAISpaces.ReplaceAllString(alwayswinPrimary(content), " "))
}

// alwayswinAIDuplicate drops the second of two posts from the same author
// within the mirror window whose English bodies are identical (they differ
// only in translation). MirrorCandidates returns only messages ordered before
// this one, plus — live only — later ones that already opened a trade, so
// exactly one message of a pair proceeds.
func (e *Engine) alwayswinAIDuplicate(msg *store.DiscordMessage, dryRun bool) (*SourceInterpretation, error) {
	text := alwayswinMirrorText(msg.Content)
	if text == "" {
		return nil, nil
	}
	if msg.AuthorID == "" || msg.MessageTimestamp.IsZero() {
		return awSkip(ClassificationNeedsContext, "missing author or timestamp for mirror check"), nil
	}
	peers, err := e.st.DiscordMessage().MirrorCandidates(e.traderID, msg, alwayswinMirrorWindow, dryRun)
	if err != nil {
		return nil, err
	}
	for _, p := range peers {
		if alwayswinMirrorText(p.Content) == text {
			return awSkip(ClassificationIgnore, "duplicate of Alwayswin message "+p.MessageID), nil
		}
	}
	return nil, nil
}

// alwayswinNumbers reads prices from the English body only: 53k / 40K are
// thousands, "50,000" uses thousands separators.
func alwayswinNumbers(text string) []float64 {
	var out []float64
	for _, m := range awAINumber.FindAllStringSubmatch(alwayswinPrimary(text), -1) {
		n, err := strconv.ParseFloat(strings.ReplaceAll(m[1], ",", "")+m[2], 64)
		if err != nil {
			continue
		}
		if m[3] != "" {
			n *= 1000
		}
		out = append(out, n)
	}
	return out
}

func alwayswinSymbolBase(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.TrimLeft(s, "$#")
	for _, suffix := range []string{"/USDT", "-USDT", "USDT"} {
		if strings.HasSuffix(s, suffix) && len(s) > len(suffix) {
			s = strings.TrimSuffix(s, suffix)
			break
		}
	}
	return s
}

func alwayswinTickers(text string) map[string]bool {
	out := map[string]bool{}
	for _, m := range awAITicker.FindAllStringSubmatch(text, -1) {
		out[strings.ToUpper(m[1]+m[2])] = true
	}
	return out
}

// checkAlwayswinAIEvidence is the source gate for model-read Alwayswin
// messages. It replaces the generic verb gate, which needs words such as
// "entry" and would reject "Take back $BTC short" or "Long back $BTC".
func checkAlwayswinAIEvidence(ins *SourceInterpretation, sources []SourceSegment) (SkipReason, string, error) {
	if !ins.IsActionable() {
		return SkipNone, "", nil
	}
	if ins.ActionEvidence == nil || strings.TrimSpace(ins.ActionEvidence.Text) == "" {
		return SkipSourceEvidence, "missing current Alwayswin intent evidence", nil
	}
	s := findSourceSegment(sources, ins.ActionEvidence.SourceID)
	if s == nil || s.Role != "current" || s.Image || !strings.HasPrefix(s.ID, "body") {
		return SkipSourceEvidence, "Alwayswin intent requires current author text", nil
	}
	primary := alwayswinPrimary(s.Text)
	if _, _, ok := findEvidenceSpan(primary, ins.ActionEvidence.Text); !ok {
		return SkipSourceEvidence, "Alwayswin action evidence not found in current English text", nil
	}
	base := alwayswinSymbolBase(ins.Symbol)
	if base == "" {
		return SkipNeedsContext, "Alwayswin instruction does not name an instrument", nil
	}
	named := alwayswinTickers(ins.ActionEvidence.Text)[base]
	if !named {
		// A follow-up line such as "Sl 50,000" can rely on the only ticker in the body.
		all := alwayswinTickers(primary)
		named = len(all) == 1 && all[base]
	}
	if !named {
		return SkipSourceEvidence, "Alwayswin action evidence does not name " + base, nil
	}
	if len(ins.EligibilityConditions) > 0 {
		return SkipNeedsContext, "Alwayswin signal has unresolved conditions", nil
	}
	scope := ins.ActionEvidence.Text
	if ins.Action == ActionOpen || ins.Action == ActionAdd {
		scope = primary
	}
	if matchesSourceCue(sourceActionNegation, scope) {
		return SkipSourceEvidence, "current Alwayswin text negates the parsed action", nil
	}
	if awAIHedge.MatchString(scope) || matchesSourceCue(sourceConditional, scope) {
		return SkipNeedsContext, "current Alwayswin text is conditional or a plan", nil
	}
	return SkipNone, "", nil
}

// verifyAlwayswinAIInterpretation runs after the model reply is parsed and
// before it is stored. Each instruction is checked on its own; one instrument
// may not receive two entries from the same message.
func verifyAlwayswinAIInterpretation(interp *SourceInterpretation, sources []SourceSegment, parts []mcp.ContentPart) *SourceInterpretation {
	return verifyAlwayswinAIInterpretationPct(interp, sources, parts, 0)
}

// awAIStopWord: the English body states some stop. An entry from such a body
// must carry that stop; a provisional stop never replaces one the model missed.
var awAIStopWord = regexp.MustCompile(`(?i)\b(sl|stop|stops|stoploss|stop-loss)\b`)

// verifyAlwayswinAIInterpretationPct is verifyAlwayswinAIInterpretation with
// the frozen provisional stop percentage. With provisionalPct 0 it behaves
// exactly like the original gate (an entry without a stop is rejected).
func verifyAlwayswinAIInterpretationPct(interp *SourceInterpretation, sources []SourceSegment, parts []mcp.ContentPart, provisionalPct float64) *SourceInterpretation {
	// The flag is set only below; a model can never request it.
	if interp != nil {
		interp.ProvisionalStop = false
		for _, ins := range interp.Instructions {
			if ins != nil {
				ins.ProvisionalStop = false
			}
		}
	}
	if !interp.IsActionable() {
		return interp
	}
	list := interp.Flatten()
	opens := map[string]int{}
	for _, ins := range list {
		if ins.IsActionable() && (ins.Action == ActionOpen || ins.Action == ActionAdd) {
			opens[alwayswinSymbolBase(ins.Symbol)]++
			if opens[alwayswinSymbolBase(ins.Symbol)] > 1 {
				return awSkip(ClassificationAmbiguous, "multiple Alwayswin entries for "+alwayswinSymbolBase(ins.Symbol))
			}
		}
	}
	images := suppliedImages(parts)
	out := make([]*SourceInterpretation, 0, len(list))
	for _, ins := range list {
		out = append(out, verifyAlwayswinAIInstruction(ins, interp, sources, images, len(list) > 1, provisionalPct))
	}
	if len(list) == 1 {
		return out[0]
	}
	interp.Instructions = out
	return interp
}

func verifyAlwayswinAIInstruction(ins, parent *SourceInterpretation, sources []SourceSegment, images map[string]bool, multi bool, provisionalPct float64) *SourceInterpretation {
	if !ins.IsActionable() {
		return ins
	}
	reject := func(c Classification, reason string) *SourceInterpretation {
		skip := awSkip(c, reason)
		skip.Symbol, skip.Direction = ins.Symbol, ins.Direction
		return skip
	}
	if skip, detail, _ := checkAlwayswinAIEvidence(ins, sources); skip != SkipNone {
		return reject(ClassificationNeedsContext, detail)
	}
	if (ins.Action == ActionOpen || ins.Action == ActionAdd) && len(ins.EntryOrders) == 0 {
		return reject(ClassificationNeedsContext, "Alwayswin entry has no entry order")
	}
	if multi && len(parent.PriceEvidence) > 0 {
		// A shared top-level evidence list is accepted; every price must still
		// match the current English body or a supplied image.
		ins.PriceEvidence = append(append([]GoldPriceEvidence(nil), ins.PriceEvidence...), parent.PriceEvidence...)
	}
	text := alwayswinAIVerifyText
	provisional := provisionalPct > 0 && ins.Action == ActionOpen && len(ins.StopLossLevels) == 0 && !alwayswinAIMentionsStop(ins, sources)
	text.allowNoStop = provisional
	checked := verifyAlwayswinInterpretation(ins, sources, images, text, alwayswinNumbers)
	if checked != ins {
		return reject(checked.Classification, checked.Reasoning)
	}
	ins.ProvisionalStop = provisional
	return ins
}

// alwayswinAIMentionsStop reports whether the English body of the action's
// source mentions a stop. Missing segments count as a mention (fail closed).
func alwayswinAIMentionsStop(ins *SourceInterpretation, sources []SourceSegment) bool {
	if ins.ActionEvidence == nil {
		return true
	}
	s := findSourceSegment(sources, ins.ActionEvidence.SourceID)
	if s == nil {
		return true
	}
	return awAIStopWord.MatchString(alwayswinPrimary(s.Text))
}

// alwayswinTargetBehindMarket: a target already on the losing side of the live
// price means the author probably meant another entry. The whole entry is
// skipped rather than opened without that target.
func alwayswinTargetBehindMarket(ins *SourceInterpretation, marketPrice float64) bool {
	if !finite(marketPrice) || marketPrice <= 0 {
		return false
	}
	for _, tp := range ins.TakeProfitLevels {
		p := tp.Price.Price
		if tp.Price.Type != PriceFixed || p <= 0 {
			continue
		}
		if (ins.Direction == DirectionLong && p <= marketPrice) || (ins.Direction == DirectionShort && p >= marketPrice) {
			return true
		}
	}
	return false
}

const alwayswinTargetSideDetail = "target on wrong side of market; author may mean a different entry"

// checkInstructionEvidence selects the source gate for one instruction: gold
// and AI-read Alwayswin messages use their own gates, everything else the
// generic one.
func (e *Engine) checkInstructionEvidence(r MessageRules, msg *store.DiscordMessage, ins *SourceInterpretation, sources []SourceSegment) (SkipReason, string, error) {
	if e.alwayswinAIMessage(r, msg) {
		return checkAlwayswinAIEvidence(ins, sources)
	}
	return checkMessageEvidence(ins, sources, e.goldMessage(r, msg))
}
