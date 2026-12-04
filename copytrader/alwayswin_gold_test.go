package copytrader

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"nofx/discord"
	"nofx/mcp"
	"nofx/store"
)

func TestGoldChartPriceEvidenceAndGates(t *testing.T) {
	msg := &store.DiscordMessage{Content: "$GOLD Short here", AttachmentsJSON: `[{"filename":"chart.png","content_type":"image/png","url":"https://cdn.discordapp.com/chart.png"}]`}
	sources := BuildSourceSegments(msg, alwayswinProfile)
	parts := []mcp.ContentPart{mcp.NewTextPart("Current image source_id=attachment:0:image"), mcp.NewImagePart("data:image/png;base64,test")}
	makeOpen := func() *SourceInterpretation {
		return &SourceInterpretation{
			Classification: ClassificationSignal, Action: ActionOpen, Direction: DirectionShort, Symbol: "GOLD",
			Reasoning:      "Immediate short; upper edge of the chart risk box gives the stop.",
			ActionEvidence: &ActionEvidence{SourceID: "body", Text: msg.Content},
			EntryOrders:    []EntryOrder{{OrderType: EntryMarket, Price: PriceSpec{Type: PriceMarket}}},
			StopLossLevels: []SLLevel{{Price: PriceSpec{Type: PriceFixed, Price: 3778.96}}},
			PriceEvidence:  []GoldPriceEvidence{{Role: "sl", Price: 3778.96, SourceID: "attachment:0:image", Detail: "upper risk boundary"}},
		}
	}
	good := verifyGoldInterpretation(makeOpen(), sources, parts)
	require.True(t, good.IsActionable())
	require.Empty(t, good.TakeProfitLevels)
	skip, err := ValidateInterpretation(good, 3764)
	require.NoError(t, err)
	require.Equal(t, SkipNone, skip)
	_, err = ValidateInterpretation(good, 3780)
	require.Error(t, err)
	for _, change := range []func(*SourceInterpretation){
		func(i *SourceInterpretation) { i.PriceEvidence = nil },
		func(i *SourceInterpretation) { i.PriceEvidence[0].Price = 3778.04 },
		func(i *SourceInterpretation) { i.PriceEvidence[0].SourceID = "embed:0:image" },
		func(i *SourceInterpretation) { i.StopLossLevels = nil },
		func(i *SourceInterpretation) { i.Symbol = "SILVER" },
		func(i *SourceInterpretation) { i.EligibilityConditions = []string{"after breakout"} },
		func(i *SourceInterpretation) { i.ActionEvidence.Text = "invented intent" },
	} {
		ins := makeOpen()
		change(ins)
		require.False(t, verifyGoldInterpretation(ins, sources, parts).IsActionable())
	}
	require.False(t, verifyGoldInterpretation(makeOpen(), sources, nil).IsActionable())
	require.False(t, verifyGoldInterpretation(awSkip(ClassificationIgnore, "observation only"), sources, parts).IsActionable())
}

func TestAlwayswinGoldModelRoute(t *testing.T) {
	_, v, st := managedExecutor(t)
	e := liveTestEngine(t, v, st, alwayswinProfile)
	e.cfg.PrimaryChannelID = "123"
	e.cfg.ParseImages = true
	e.exchangeType = "okx"
	msg := &store.DiscordMessage{ChannelID: "123", MessageID: "gold", Content: "Selling $XAU here, invalidation 3778.96", MessageTimestamp: time.Now().UTC()}
	llm := &fixtureLLM{response: `{"classification":"SIGNAL","action":"OPEN","symbol":"XAU","direction":"SHORT","entry_orders":[{"order_type":"MARKET","price":{"type":"MARKET"}}],"stop_loss_levels":[{"price":{"type":"FIXED","price":3778.96}}],"action_evidence":{"source_id":"body","text":"Selling $XAU here"},"price_evidence":[{"role":"sl","price":3778.96,"source_id":"body","detail":"author names invalidation"}],"reasoning":"Author sells now and states a stop."}`}
	e.llm = llm
	off := e.cfg.MessageRules()
	e.cfg.AlwayswinGold = true
	require.False(t, e.goldMessage(off, msg), "historical snapshots remain disabled")
	on := e.cfg.MessageRules()
	require.True(t, e.goldMessage(on, msg))
	require.NoError(t, e.cfg.ValidateExchange("okx"))
	require.Error(t, e.cfg.ValidateExchange("binance"))
	ins, run, _, err := e.interpret("test", "", msg, false, true)
	require.NoError(t, err)
	require.True(t, ins.IsActionable(), ins.Reasoning)
	require.Equal(t, 1, llm.calls)
	require.Contains(t, run.SystemPrompt, alwayswinGoldPrompt)
	b, _ := json.Marshal(ins)
	restored, err := ParseInterpretation(string(b))
	require.NoError(t, err)
	skip, _, err := checkMessageEvidence(restored, e.messageSources(msg), true)
	require.NoError(t, err)
	require.Equal(t, SkipNone, skip)
	canonical, err := resolveMessageInstrument(ins.Symbol, true)
	require.NoError(t, err)
	require.Equal(t, "XAUUSDT", canonical)
	ev, _, _ := e.replayEvaluateSourceChecks(ins, msg)
	require.Equal(t, canonical, ev.Canonical)
	_, err = resolveMessageInstrument(ins.Symbol, false)
	require.Error(t, err)
	msg.Content = "$GOLD next POI"
	llm.response = `{"classification":"IGNORE","action":"IGNORE","reasoning":"A planned area only"}`
	ins, _, _, err = e.interpret("test", "", msg, false, true)
	require.NoError(t, err)
	require.False(t, ins.IsActionable())
	require.Equal(t, 2, llm.calls)
	msg.Content = "Short $BTC"
	require.False(t, e.goldMessage(on, msg))
	msg.Content = "$GOLD Short here"
	e.exchangeType = "binance"
	require.False(t, e.goldMessage(on, msg))
	e.exchangeType = "okx"
	e.cfg.AlwayswinGold = false
	require.False(t, e.goldMessage(on, msg))
}

// Exercise real archive bytes through the normal download, request assembly,
// parse and evidence paths. Only the transport and the model reply are fixtures.
type goldFixtureSource struct{ admissionSource }

func (*goldFixtureSource) Client() *discord.Client { return &discord.Client{} }

type goldImageTransport []byte

func (b goldImageTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"image/jpeg"}}, Body: io.NopCloser(bytes.NewReader(b))}, nil
}

func TestAlwayswinGoldArchiveImages(t *testing.T) {
	dir := os.Getenv("ALWAYSWIN_GOLD_IMAGES")
	if dir == "" {
		t.Skip("private archived chart attachments required")
	}
	t.Chdir(t.TempDir())
	_, v, st := managedExecutor(t)
	e := liveTestEngine(t, v, st, alwayswinProfile)
	e.cfg.ParseImages = true
	e.cfg.AlwayswinGold = true
	e.exchangeType = "okx"
	e.source = &goldFixtureSource{}
	venue := &recordedEntryExchange{mockExchange: &mockExchange{orderStatus: map[string]interface{}{"status": "FILLED"}}, price: 3764.04}
	e.exec.ex = venue
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	for i, body := range []string{"$GOLD next POI", "$GOLD Short here"} {
		data, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("gold%d.png", i)))
		require.NoError(t, err)
		http.DefaultTransport = goldImageTransport(data)
		msg := &store.DiscordMessage{ChannelID: "123", MessageID: fmt.Sprint(i + 1), MessageTimestamp: time.Now().UTC(), Content: body, AttachmentsJSON: `[{"filename":"chart.jpg","content_type":"image/jpeg","url":"https://cdn.discordapp.com/chart.jpg"}]`}
		llm := &fixtureLLM{response: `{"classification":"IGNORE","action":"IGNORE","reasoning":"Author marks a future area of interest."}`}
		if i == 1 {
			llm.response = `{"classification":"SIGNAL","action":"OPEN","direction":"SHORT","symbol":"GOLD","action_evidence":{"source_id":"body","text":"$GOLD Short here"},"reasoning":"Immediate short; red risk box above the entry and green reward box below.","entry_orders":[{"order_type":"MARKET","price":{"type":"MARKET"}}],"stop_loss_levels":[{"price":{"type":"FIXED","price":3778.96}}],"take_profit_levels":[{"price":{"type":"FIXED","price":3654.98}}],"price_evidence":[{"role":"sl","price":3778.96,"source_id":"attachment:0:image","detail":"upper edge of risk box"},{"role":"tp","price":3654.98,"source_id":"attachment:0:image","detail":"bottom of reward box"}]}`
		}
		e.llm = llm
		ins, run, _, err := e.interpret("archive", "", msg, false, true)
		require.NoError(t, err)
		require.Equal(t, 1, run.ImageCount)
		require.Equal(t, i == 1, ins.IsActionable())
		require.Equal(t, 1, llm.calls)
		messages := llm.request.Messages
		parts := messages[len(messages)-1].ContentParts
		image := parts[len(parts)-1].ImageURL
		require.NotNil(t, image)
		require.Equal(t, "high", image.Detail)
		require.Equal(t, "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(data), image.URL)
		require.NoError(t, e.HandleMessage(msg, false))
		require.Equal(t, i, venue.marketEntries)
		if i == 1 {
			sig, err := st.CopyTrade().LatestSignal(e.traderID, msg.MessageID, msg.Revision)
			require.NoError(t, err)
			require.Equal(t, store.SignalStatusExecuted, sig.Status, sig.SkipReason+" "+sig.ErrorMessage)
			ctx, err := st.CopyTrade().GetContext(sig.TradeContextID)
			require.NoError(t, err)
			require.Equal(t, "XAUUSDT", ctx.Symbol)
			require.Equal(t, "SHORT", ctx.Direction)
			require.NotEmpty(t, venue.setStopLossLog)
			require.NoError(t, e.HandleMessage(msg, false))
			require.Equal(t, 1, venue.marketEntries)
		}
	}
}
