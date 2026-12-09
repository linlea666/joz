package copytrader

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"nofx/mcp"
	"nofx/store"
)

type alwayswinAIFixture struct {
	MessageID   string          `json:"message_id"`
	Timestamp   time.Time       `json:"timestamp"`
	Content     string          `json:"content"`
	Route       string          `json:"route"`
	Model       json.RawMessage `json:"model"`
	Expect      []awAIExpected  `json:"expect"`
	Skip        string          `json:"skip"`
	Unsupported bool            `json:"unsupported"`
	DuplicateOf string          `json:"duplicate_of"`
}

type awAIExpected struct {
	Action    string    `json:"action"`
	Symbol    string    `json:"symbol"`
	Direction string    `json:"direction"`
	EntryType string    `json:"entry_type"`
	Entry     float64   `json:"entry"`
	SL        float64   `json:"sl"`
	TP        []float64 `json:"tp"`
}

func loadAlwayswinAIFixtures(t *testing.T) []alwayswinAIFixture {
	t.Helper()
	data, err := os.ReadFile("../testdata/copytrading/alwayswin_ai_regressions.json")
	require.NoError(t, err)
	var rows []alwayswinAIFixture
	require.NoError(t, json.Unmarshal(data, &rows))
	require.Len(t, rows, 64)
	return rows
}

func alwayswinAIEngine(t *testing.T, on bool) (*Engine, *fixtureLLM, *store.Store) {
	t.Helper()
	_, v, st := managedExecutor(t)
	e := liveTestEngine(t, v, st, alwayswinProfile)
	e.cfg.AlwayswinAI = on
	llm := &fixtureLLM{}
	e.llm = llm
	return e, llm, st
}

func (f alwayswinAIFixture) message() *store.DiscordMessage {
	return &store.DiscordMessage{ChannelID: "chan-1", AuthorID: "alwayswin", MessageID: f.MessageID, Content: f.Content, MessageTimestamp: f.Timestamp}
}

// a) With the switch off every sample keeps the exact v1 result and no model call.
func TestAlwayswinAIOffKeepsV1(t *testing.T) {
	e, llm, st := alwayswinAIEngine(t, false)
	require.NotContains(t, e.cfg.MessageRules().Snapshot(), "alwayswin_ai")
	for _, f := range loadAlwayswinAIFixtures(t) {
		msg := f.message()
		_, err := st.DiscordMessage().Upsert(msg)
		require.NoError(t, err)
		require.False(t, e.alwayswinAIMessage(e.cfg.MessageRules(), msg))
		got, run, _, err := e.interpret("test", "", msg, false, true)
		require.NoError(t, err)
		require.Equal(t, "deterministic:alwayswin_v1", run.Model)
		require.Equal(t, PromptVersion, run.PromptVersion)
		want := interpretAlwayswin(msg)
		require.Equal(t, want.Classification, got.Classification, f.Content)
		require.Equal(t, want.Reasoning, got.Reasoning, f.Content)
		require.Equal(t, len(want.Flatten()), len(got.Flatten()), f.Content)
		for i, ins := range want.Flatten() {
			require.Equal(t, ins.Action, got.Flatten()[i].Action, f.Content)
			require.Equal(t, ins.Symbol, got.Flatten()[i].Symbol, f.Content)
		}
	}
	require.Zero(t, llm.calls)
}

// b) c) e) Routing, model calls, evidence gates and values on the 12-04..12-09 samples.
func TestAlwayswinAIRegressions(t *testing.T) {
	e, llm, st := alwayswinAIEngine(t, true)
	rules := e.cfg.MessageRules()
	require.Contains(t, rules.Snapshot(), `"alwayswin_ai":true`)
	for _, f := range loadAlwayswinAIFixtures(t) {
		msg := f.message()
		_, err := st.DiscordMessage().Upsert(msg)
		require.NoError(t, err)
		llm.response = string(f.Model)
		before := llm.calls
		got, run, _, err := e.interpret("test", "", msg, false, true)
		require.NoError(t, err, f.Content)
		switch f.Route {
		case "report", "deterministic":
			require.Equal(t, before, llm.calls, f.Content)
			require.Equal(t, "deterministic:alwayswin_v1", run.Model, f.Content)
			require.False(t, e.alwayswinAIMessage(rules, msg), f.Content)
			want := interpretAlwayswin(msg)
			require.Equal(t, want.Reasoning, got.Reasoning, f.Content)
		case "spot":
			require.Equal(t, before, llm.calls, f.Content)
			require.Equal(t, ClassificationIgnore, got.Classification)
			require.Equal(t, alwayswinSpotDetail, got.Reasoning)
		case "duplicate":
			require.Equal(t, before, llm.calls, f.Content)
			require.False(t, got.IsActionable())
			require.Equal(t, ClassificationIgnore, got.Classification)
			require.Equal(t, "duplicate of Alwayswin message "+f.DuplicateOf, got.Reasoning)
		case "model":
			require.Equal(t, before+1, llm.calls, f.Content)
			require.True(t, strings.HasSuffix(run.PromptVersion, "-alwayswin-ai-v2"))
			require.Contains(t, run.SystemPrompt, alwayswinAIPrompt)
		default:
			t.Fatalf("unknown route %q", f.Route)
		}
		// The stored reading is what execution consumes after a restart.
		b, _ := json.Marshal(got)
		restored, err := ParseInterpretation(string(b))
		require.NoError(t, err)
		var actions []awAIExpected
		for _, ins := range restored.Flatten() {
			if !ins.IsActionable() {
				if f.Skip != "" {
					require.Contains(t, ins.Reasoning, f.Skip, f.Content)
				}
				continue
			}
			skip, detail, err := e.checkInstructionEvidence(rules, msg, ins, e.messageSources(msg, rules.Profile))
			require.NoError(t, err)
			require.Equal(t, SkipNone, skip, f.Content+": "+detail)
			ev, _, _ := e.replayEvaluateSourceChecks(ins, msg)
			require.Equal(t, "passed", ev.Source.Status, f.Content)
			_, rerr := ResolveInstrument(ins.Symbol)
			require.Equal(t, f.Unsupported, rerr != nil, f.Content)
			got := awAIExpected{Action: string(ins.Action), Symbol: ins.Symbol, Direction: string(ins.Direction)}
			if len(ins.EntryOrders) > 0 {
				got.EntryType = string(ins.EntryOrders[0].OrderType)
				if ins.EntryOrders[0].Price.Type == PriceFixed {
					got.Entry = ins.EntryOrders[0].Price.Price
				}
			}
			if len(ins.StopLossLevels) > 0 {
				got.SL = ins.StopLossLevels[0].Price.Price
			}
			for _, tp := range ins.TakeProfitLevels {
				got.TP = append(got.TP, tp.Price.Price)
			}
			if ins.Action == ActionClose {
				got.Direction = ""
			}
			actions = append(actions, got)
		}
		if f.Skip != "" {
			require.Empty(t, actions, f.Content)
		}
		require.Equal(t, nilIfEmpty(f.Expect), nilIfEmpty(actions), f.Content)
	}
}

func nilIfEmpty(v []awAIExpected) []awAIExpected {
	if len(v) == 0 {
		return []awAIExpected{}
	}
	return v
}

func TestAlwayswinAINumbersAndRouting(t *testing.T) {
	takeBack := alwayswinNumbers("Take back $BTC short\nSl 53k\nT0 41000\n-----\n止损 99999")
	require.Contains(t, takeBack, 53000.0)
	require.Contains(t, takeBack, 41000.0)
	require.NotContains(t, takeBack, 99999.0)
	require.Contains(t, alwayswinNumbers("SL $BTC 40K"), 40000.0)
	require.Contains(t, alwayswinNumbers("Sl 50,000"), 50000.0)
	require.Contains(t, alwayswinNumbers("sl 1.5k"), 1500.0)
	require.Contains(t, alwayswinNumbers("Long $SOL\nSL 51.25"), 51.25)
	require.NotContains(t, alwayswinNumbers("Short $BTC\n-----------------------\n止损(SL) 49000"), 49000.0, "translation never supplies prices")

	on := MessageRules{AlwayswinAI: true, Profile: alwayswinProfile, Version: MessageRulesVersion}
	e, _, _ := alwayswinAIEngine(t, true)
	for body, model := range map[string]bool{
		"Short $BTC 30x\nEntry 61600\nSl 62000\nTp 60700": false, // complete card
		"close $BTC and $ETH":                             false,
		"Adjust $BTC SL 49600":                            false,
		"$ETH TP1 1600\nTP2 1500":                         false,
		"#BTC/USDT All entries achieved":                  false,
		"+$93k profits":                                   false,
		"Hyperliquid futures":                             false,
		"Enjoy your profits":                              false,
		"$BTC Targeting 50k zone":                         true, // plan keyword only
		"Short $BTC\nSl 49000\nTp 44000":                  true, // incomplete card
		"Taken profits here":                              true, // ambiguous in v1
		"Long back $BTC and $ETH":                         true,
	} {
		require.Equal(t, model, e.alwayswinAIMessage(on, &store.DiscordMessage{Content: body}), body)
	}
	// Gold keeps its own route when that switch is on.
	e.cfg.AlwayswinGold, e.cfg.ParseImages, e.exchangeType = true, true, "okx"
	goldOn := on
	goldOn.AlwayswinGold, goldOn.ParseImages = true, true
	require.False(t, e.alwayswinAIMessage(goldOn, &store.DiscordMessage{Content: "Long GOLD 3654\nsl 3630"}))
	require.True(t, e.alwayswinAIMessage(goldOn, &store.DiscordMessage{Content: "Long $SOL\nSL 51"}))
	for _, r := range []MessageRules{
		{AlwayswinAI: false, Profile: alwayswinProfile, Version: MessageRulesVersion},
		{AlwayswinAI: true, Profile: "tyler_v1", Version: MessageRulesVersion},
		{AlwayswinAI: true, Profile: alwayswinProfile, Version: MessageRulesVersion, SourceMode: "chroma"},
		{AlwayswinAI: true, Profile: alwayswinProfile, Version: 3},
	} {
		require.False(t, e.alwayswinAIMessage(r, &store.DiscordMessage{Content: "Long $SOL\nSL 51"}))
	}
}

func TestAlwayswinAIConfigValidation(t *testing.T) {
	cfg := DefaultCopyTradingConfig()
	cfg.PrimaryChannelID = "123"
	cfg.InterpretationProfile = alwayswinProfile
	cfg.AlwayswinAI = true
	require.NoError(t, cfg.Validate())
	require.NoError(t, cfg.ValidateExchange("binance"))
	require.NoError(t, cfg.ValidateExchange("okx"))
	require.True(t, cfg.MessageRules().AlwayswinAI)
	cfg.InterpretationProfile = "tyler_v1"
	require.ErrorContains(t, cfg.Validate(), "Alwayswin AI")
	cfg.InterpretationProfile = alwayswinProfile
	cfg.SourceMode = "chroma"
	require.Error(t, cfg.Validate())
}

// d) Invented prices, unquoted evidence, missing stops, duplicate entries and
// hedged text are rejected with a clear reason.
func TestAlwayswinAIRejections(t *testing.T) {
	verify := func(body, raw string, parts ...mcp.ContentPart) *SourceInterpretation {
		msg := &store.DiscordMessage{Content: body, EmbedsJSON: `[{"description":"Short $BTC 30x\nEntry 49500\nSl 50000\nTp 44000"}]`}
		interp, err := ParseInterpretation(raw)
		require.NoError(t, err)
		return verifyAlwayswinAIInterpretation(interp, BuildSourceSegments(msg, alwayswinProfile), parts)
	}
	short := "Short $BTC\nSl 49000\nTp 44000\n-----------------------\n做空比特币(BTC)\n止损(SL) 49500\n止盈(TP) 44000"
	open := func(evidence, prices string) string {
		return `{"classification":"SIGNAL","action":"OPEN","symbol":"BTC","direction":"SHORT","entry_orders":[{"order_type":"MARKET","price":{"type":"MARKET"}}],"stop_loss_levels":[{"price":{"type":"FIXED","price":49000}}],"take_profit_levels":[{"price":{"type":"FIXED","price":44000}}],"action_evidence":` + evidence + `,"price_evidence":` + prices + `,"reasoning":"Short now."}`
	}
	goodEvidence := `{"source_id":"body","text":"Short $BTC"}`
	goodPrices := `[{"role":"sl","price":49000,"source_id":"body","detail":"Sl 49000"},{"role":"tp","price":44000,"source_id":"body","detail":"Tp 44000"}]`
	require.True(t, verify(short, open(goodEvidence, goodPrices)).IsActionable())

	for name, tc := range map[string]struct{ body, raw, reason string }{
		"invented stop":              {short, strings.Replace(open(goodEvidence, strings.Replace(goodPrices, "49000", "49500", 1)), `"price":49000}`, `"price":49500}`, 1), "stop price evidence missing"},
		"stop from translation only": {short, strings.Replace(open(goodEvidence, strings.Replace(goodPrices, "49000", "49500", 1)), `"price":49000}`, `"price":49500}`, 1), "stop price evidence missing"},
		"price from embed":           {short, open(goodEvidence, `[{"role":"sl","price":49000,"source_id":"embed:0","detail":"old card"},{"role":"tp","price":44000,"source_id":"body","detail":"Tp 44000"}]`), "stop price evidence missing"},
		"missing price evidence":     {short, open(goodEvidence, `[]`), "price evidence missing"},
		"evidence not quoted":        {short, open(`{"source_id":"body","text":"Short BTC now"}`, goodPrices), "not found in current English text"},
		"evidence from translation":  {short, open(`{"source_id":"body","text":"做空比特币(BTC)"}`, goodPrices), "not found in current English text"},
		"evidence from embed":        {short, open(`{"source_id":"embed:0","text":"Short $BTC 30x"}`, goodPrices), "requires current author text"},
		"no stop":                    {"LONG $BTC and $ETH", `{"classification":"SIGNAL","action":"OPEN","symbol":"BTC","direction":"LONG","entry_orders":[{"order_type":"MARKET","price":{"type":"MARKET"}}],"action_evidence":{"source_id":"body","text":"LONG $BTC and $ETH"},"reasoning":"Long now."}`, alwayswinAIStopText},
		"no entry order":             {"Long $SOL\nSL 51", `{"classification":"SIGNAL","action":"OPEN","symbol":"SOL","direction":"LONG","stop_loss_levels":[{"price":{"type":"FIXED","price":51}}],"action_evidence":{"source_id":"body","text":"Long $SOL"},"price_evidence":[{"role":"sl","price":51,"source_id":"body","detail":"SL 51"}],"reasoning":"Long now."}`, "no entry order"},
		"plan is not an entry": {"$ETH Strong reaction\nLongs from 1524\nsl 1475\nwith $ETH having good breakout, i will consider looking $BTC when $ETH gets to entry zone",
			`{"classification":"SIGNAL","action":"OPEN","symbol":"ETH","direction":"LONG","entry_orders":[{"order_type":"LIMIT","price":{"type":"FIXED","price":1524}}],"stop_loss_levels":[{"price":{"type":"FIXED","price":1475}}],"action_evidence":{"source_id":"body","text":"$ETH Strong reaction\nLongs from 1524"},"price_evidence":[{"role":"entry","price":1524,"source_id":"body","detail":"from 1524"},{"role":"sl","price":1475,"source_id":"body","detail":"sl 1475"}],"reasoning":"Long."}`, "conditional or a plan"},
		"wait for breakout":  {"$BTC Buy setup\ni will wait breakout before taking position", `{"classification":"SIGNAL","action":"OPEN","symbol":"BTC","direction":"LONG","entry_orders":[{"order_type":"MARKET","price":{"type":"MARKET"}}],"action_evidence":{"source_id":"body","text":"$BTC Buy setup"},"reasoning":"Buy."}`, "conditional or a plan"},
		"wrong instrument":   {"$BTC SL 41700\n$ETH SL 1320", `{"classification":"SIGNAL","action":"UPDATE_SL","symbol":"ETH","stop_loss_levels":[{"price":{"type":"FIXED","price":1320}}],"action_evidence":{"source_id":"body","text":"$BTC SL 41700"},"price_evidence":[{"role":"sl","price":1320,"source_id":"body","detail":"$ETH SL 1320"}],"reasoning":"ETH stop."}`, "does not name ETH"},
		"image not supplied": {short, open(goodEvidence, `[{"role":"sl","price":49000,"source_id":"attachment:0:image","detail":"chart"},{"role":"tp","price":44000,"source_id":"body","detail":"Tp 44000"}]`), "stop price evidence missing"},
	} {
		got := verify(tc.body, tc.raw)
		require.False(t, got.IsActionable(), name)
		require.Contains(t, got.Reasoning, tc.reason, name)
	}

	// Two entries for one instrument in a single message are never executed.
	twice := `{"classification":"SIGNAL","action":"OPEN","instructions":[` + open(goodEvidence, goodPrices) + `,` + open(goodEvidence, goodPrices) + `],"reasoning":"x"}`
	got := verify(short, twice)
	require.False(t, got.IsActionable())
	require.Equal(t, ClassificationAmbiguous, got.Classification)
	require.Contains(t, got.Reasoning, "multiple Alwayswin entries for BTC")

	// Separate instruments are checked independently; a 40K stop is 40000.
	both := "Long back $BTC and $ETH\nSL $BTC 40K\nSL $ETH 1240"
	pair := `{"classification":"SIGNAL","action":"OPEN","instructions":[
	 {"action":"OPEN","symbol":"BTC","direction":"LONG","entry_orders":[{"order_type":"MARKET","price":{"type":"MARKET"}}],"stop_loss_levels":[{"price":{"type":"FIXED","price":40000}}],"action_evidence":{"source_id":"body","text":"Long back $BTC and $ETH"},"price_evidence":[{"role":"sl","price":40000,"source_id":"body","detail":"SL $BTC 40K"}]},
	 {"action":"OPEN","symbol":"ETH","direction":"LONG","entry_orders":[{"order_type":"MARKET","price":{"type":"MARKET"}}],"stop_loss_levels":[{"price":{"type":"FIXED","price":1250}}],"action_evidence":{"source_id":"body","text":"Long back $BTC and $ETH"},"price_evidence":[{"role":"sl","price":1250,"source_id":"body","detail":"invented"}]}],"reasoning":"x"}`
	got = verify(both, pair)
	require.True(t, got.Instructions[0].IsActionable())
	require.Equal(t, 40000.0, got.Instructions[0].StopLossLevels[0].Price.Price)
	require.False(t, got.Instructions[1].IsActionable())
	require.Equal(t, "ETH", got.Instructions[1].Symbol)
	require.Contains(t, got.Instructions[1].Reasoning, "stop price evidence missing")

	// The shared opening phrase evidences each instrument; a paraphrase does not.
	quoted := strings.Replace(pair, `"price":1250}}],"action_evidence":{"source_id":"body","text":"Long back $BTC and $ETH"},"price_evidence":[{"role":"sl","price":1250,"source_id":"body","detail":"invented"}]`, `"price":1240}}],"action_evidence":{"source_id":"body","text":"Long back $BTC and $ETH"},"price_evidence":[{"role":"sl","price":1240,"source_id":"body","detail":"SL $ETH 1240"}]`, 1)
	require.NotEqual(t, pair, quoted)
	got = verify(both, quoted)
	require.True(t, got.Instructions[0].IsActionable())
	require.True(t, got.Instructions[1].IsActionable(), got.Instructions[1].Reasoning)
	require.Equal(t, 1240.0, got.Instructions[1].StopLossLevels[0].Price.Price)
	got = verify(both, strings.Replace(quoted, `"text":"Long back $BTC and $ETH"},"price_evidence":[{"role":"sl","price":1240`, `"text":"Long back $ETH"},"price_evidence":[{"role":"sl","price":1240`, 1))
	require.True(t, got.Instructions[0].IsActionable())
	require.False(t, got.Instructions[1].IsActionable())
	require.Contains(t, got.Instructions[1].Reasoning, "not found in current English text")

	// A chart actually sent to the model may evidence a price.
	withImage := &store.DiscordMessage{Content: short, AttachmentsJSON: `[{"filename":"c.png","content_type":"image/png","url":"https://cdn.discordapp.com/c.png"}]`}
	interp, err := ParseInterpretation(open(goodEvidence, `[{"role":"sl","price":49000,"source_id":"attachment:0:image","detail":"stop line"},{"role":"tp","price":44000,"source_id":"body","detail":"Tp 44000"}]`))
	require.NoError(t, err)
	parts := []mcp.ContentPart{mcp.NewTextPart("Current image source_id=attachment:0:image"), mcp.NewImagePart("data:image/png;base64,x")}
	require.True(t, verifyAlwayswinAIInterpretation(interp, BuildSourceSegments(withImage, alwayswinProfile), parts).IsActionable())
}

// Spot advice is settled before the model; ordinary uses of "spot" are not.
func TestAlwayswinAISpotAdvice(t *testing.T) {
	for body, spot := range map[string]bool{
		"You can safely accumulate\n$BTC\n$ETH\n$SOL on spot\nFutures trade will come later": true,
		"Buy spot $ETH here":                      true,
		"Accumulating $SOL":                       true,
		"$BTC spot bags are fine":                 true,
		"Good spot to long $BTC\nSL 41000":        false,
		"Short $BTC\nSl 49000\nTp 44000":          false,
		"Long $SOL\nSL 51\n-----\n现货(spot) 也可以买入": false,
	} {
		require.Equal(t, spot, awAISpot.MatchString(alwayswinPrimary(body)), body)
	}

	e, llm, st := alwayswinAIEngine(t, true)
	msg := &store.DiscordMessage{ChannelID: "chan-1", AuthorID: "alwayswin", MessageID: "spot-1", Content: "Long $BTC\nSL 41000\nand accumulate $ETH on spot", MessageTimestamp: time.Date(2026, 12, 5, 0, 30, 0, 0, time.UTC)}
	_, err := st.DiscordMessage().Upsert(msg)
	require.NoError(t, err)
	got, run, _, err := e.interpret("test", "", msg, false, true)
	require.NoError(t, err)
	require.Zero(t, llm.calls, "spot advice never reaches the model")
	require.False(t, got.IsActionable())
	require.Equal(t, alwayswinSpotDetail, got.Reasoning)
	require.Equal(t, "deterministic:alwayswin_v1", run.Model)
}

// e) Mirror deduplication by identical English text only.
func TestAlwayswinAIMirror(t *testing.T) {
	e, llm, st := alwayswinAIEngine(t, true)
	llm.response = `{"classification":"SIGNAL","action":"OPEN","symbol":"ETH","direction":"SHORT","entry_orders":[{"order_type":"MARKET","price":{"type":"MARKET"}}],"stop_loss_levels":[{"price":{"type":"FIXED","price":1530}}],"take_profit_levels":[{"price":{"type":"FIXED","price":1340}}],"action_evidence":{"source_id":"body","text":"Short $ETH"},"price_evidence":[{"role":"sl","price":1530,"source_id":"body","detail":"Sl 1530"},{"role":"tp","price":1340,"source_id":"body","detail":"Tp 1340"}],"reasoning":"Short now."}`
	at := time.Date(2026, 12, 7, 5, 23, 23, 0, time.UTC)
	post := func(id, body string, offset time.Duration) *SourceInterpretation {
		m := &store.DiscordMessage{ChannelID: "chan-1", AuthorID: "alwayswin", MessageID: id, Content: body, MessageTimestamp: at.Add(offset)}
		_, err := st.DiscordMessage().Upsert(m)
		require.NoError(t, err)
		got, _, _, err := e.interpret("test", "", m, false, true)
		require.NoError(t, err)
		return got
	}
	first := post("1", "<@&1> Short $ETH\nSl 1530\nTp 1340\n-----------------------\n做空(short) 以太坊(ETH) 止损(SL) 1530 止盈(TP) 1340", 0)
	require.True(t, first.IsActionable(), first.Reasoning)
	require.Equal(t, 1, llm.calls)
	dup := post("2", "Short  $ETH\nSl 1530\nTp 1340\n-----------------------\n做空(short) 以太坊(ETH)\n止损(SL) 1530\n止盈(TP) 1340", 1124*time.Millisecond)
	require.False(t, dup.IsActionable())
	require.Equal(t, "duplicate of Alwayswin message 1", dup.Reasoning)
	require.Equal(t, 1, llm.calls, "the mirror never reaches the model")
	// Different English text, or outside the window, is a separate decision.
	require.True(t, post("3", "Short $ETH now\nSl 1530\nTp 1340", 3*time.Second).IsActionable())
	require.Equal(t, 2, llm.calls)
	require.True(t, post("4", "Short $ETH\nSl 1530\nTp 1340", 40*time.Second).IsActionable())
	require.Equal(t, 3, llm.calls)
	// The earlier post is not affected by the later mirror in replay order.
	require.True(t, post("1", "<@&1> Short $ETH\nSl 1530\nTp 1340\n-----------------------\n做空(short) 以太坊(ETH) 止损(SL) 1530 止盈(TP) 1340", 0).IsActionable())
}

// f) A target already behind the live price skips the whole entry.
func TestAlwayswinAITargetSide(t *testing.T) {
	ins := &SourceInterpretation{Classification: ClassificationSignal, Action: ActionOpen, Direction: DirectionShort, TakeProfitLevels: []TPLevel{{Price: PriceSpec{Type: PriceFixed, Price: 44000}}}}
	require.True(t, alwayswinTargetBehindMarket(ins, 43000))
	require.True(t, alwayswinTargetBehindMarket(ins, 44000))
	require.False(t, alwayswinTargetBehindMarket(ins, 46000))
	require.False(t, alwayswinTargetBehindMarket(ins, 0))
	ins.Direction = DirectionLong
	require.False(t, alwayswinTargetBehindMarket(ins, 43000))
	require.True(t, alwayswinTargetBehindMarket(ins, 44500))

	for _, tc := range []struct {
		price   float64
		skipped bool
	}{{43000, true}, {46000, false}} {
		e, llm, st := alwayswinAIEngine(t, true)
		venue := &recordedEntryExchange{mockExchange: &mockExchange{orderStatus: map[string]interface{}{"status": "FILLED"}}, price: tc.price}
		e.exec.ex = venue
		llm.response = `{"classification":"SIGNAL","action":"OPEN","symbol":"BTC","direction":"SHORT","entry_orders":[{"order_type":"MARKET","price":{"type":"MARKET"}}],"stop_loss_levels":[{"price":{"type":"FIXED","price":49000}}],"take_profit_levels":[{"price":{"type":"FIXED","price":44000}}],"action_evidence":{"source_id":"body","text":"Short $BTC"},"price_evidence":[{"role":"sl","price":49000,"source_id":"body","detail":"Sl 49000"},{"role":"tp","price":44000,"source_id":"body","detail":"Tp 44000"}],"reasoning":"Short now."}`
		msg := &store.DiscordMessage{ChannelID: "chan-1", AuthorID: "alwayswin", MessageID: "short", Content: "Short $BTC\nSl 49000\nTp 44000", MessageTimestamp: time.Now().UTC()}
		_, err := st.DiscordMessage().Upsert(msg)
		require.NoError(t, err)
		require.NoError(t, e.HandleMessage(msg, false))
		sig, err := st.CopyTrade().LatestSignal(e.traderID, msg.MessageID, msg.Revision)
		require.NoError(t, err)
		require.Equal(t, 1, llm.calls)
		if tc.skipped {
			require.Equal(t, string(SkipRiskRejected), sig.SkipReason)
			require.Contains(t, sig.InstructionResultsJSON, alwayswinTargetSideDetail)
			require.Zero(t, venue.marketEntries)
			ev, verdict, detail := e.replayEvaluateSourceChecks(&SourceInterpretation{Classification: ClassificationSignal, Action: ActionOpen, Symbol: "BTC", Direction: DirectionShort, EntryOrders: []EntryOrder{{OrderType: EntryMarket, Price: PriceSpec{Type: PriceMarket}}}, StopLossLevels: []SLLevel{{Price: PriceSpec{Type: PriceFixed, Price: 49000}}}, TakeProfitLevels: []TPLevel{{Price: PriceSpec{Type: PriceFixed, Price: 44000}}}, ActionEvidence: &ActionEvidence{SourceID: "body", Text: "Short $BTC"}}, msg)
			require.Equal(t, VerdictSkip, verdict)
			require.Equal(t, string(SkipRiskRejected), ev.Market.Code)
			require.Contains(t, detail, alwayswinTargetSideDetail)
		} else {
			require.Equal(t, store.SignalStatusExecuted, sig.Status, sig.SkipReason+" "+sig.ErrorMessage)
			require.Equal(t, 1, venue.marketEntries)
		}
	}
}
