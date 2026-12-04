package copytrader

import (
	"encoding/json"
	"fmt"
	"github.com/stretchr/testify/require"
	"nofx/store"
	"os"
	"testing"
	"time"
)

const solCard = "Short $SOL 20X\nENTRY 73.6\nSL 78.6\nTP 70\nTP2 65\nTp3 60"

func TestAlwayswinReplayAndMirror(t *testing.T) {
	_, v, st := managedExecutor(t)
	e := liveTestEngine(t, v, st, alwayswinProfile)
	m := store.DiscordMessage{ChannelID: "chan-1", AuthorID: "a", MessageID: "1", MessageTimestamp: time.Now().UTC(), Content: solCard}
	_, err := st.DiscordMessage().Upsert(&m)
	require.NoError(t, err)
	interpret := func(msg store.DiscordMessage) *SourceInterpretation {
		got, run, _, err := e.interpret("replay", "", &msg, false, true)
		require.NoError(t, err)
		require.Equal(t, "deterministic:alwayswin_v1", run.Model)
		return got
	}
	require.Equal(t, ActionOpen, interpret(m).Action)
	m.MessageID = "2"
	m.MessageTimestamp = m.MessageTimestamp.Add(2412 * time.Millisecond)
	m.Content += "\n-----------------------\n做空 SOL 入场 73.6"
	require.False(t, interpret(m).IsActionable())
	m.Content = "Short $SOL 20X\nENTRY 72.8\nSL 78.6\nTP 70\nTP2 65\nTp3 60"
	require.Equal(t, ActionOpen, interpret(m).Action)
	m.Content = solCard
	m.AuthorID = "b"
	require.True(t, interpret(m).IsActionable())
	m.AuthorID = "a"
	m.ChannelID = "other"
	require.True(t, interpret(m).IsActionable())
	m.ChannelID = "chan-1"
	m.MessageTimestamp = m.MessageTimestamp.Add(time.Minute)
	require.True(t, interpret(m).IsActionable())
	for _, body := range []string{"Taken profits here", "Closed on partial profits", "Short $GOLD and $SILVER", "Once BTC breaks 59000 short", "$ETH next POI", "All targets achieved", "Short $BTC\nEntry 61000\nSL 62000\nTP 60000-59500"} {
		m.Content = body
		m.EmbedsJSON = `[{"description":"Short $ETH 30x\nEntry 1712\nSl 1750\nTp1 1600"}]`
		require.False(t, interpret(m).IsActionable(), body)
	}
	m.Content = "Closed $BTC and $ETH Short\n-----------------------\n已平仓 BTC 和 ETH 空头"
	got := interpret(m)
	require.Len(t, got.Instructions, 2)
	for i, ins := range got.Instructions {
		require.Equal(t, ActionClose, ins.Action)
		require.Equal(t, []string{"BTC", "ETH"}[i], ins.Symbol)
		require.Equal(t, DirectionShort, ins.Direction)
	}
}

// Optional private archive, exported chronologically from the collector. No
// provider credentials, exchange requests or production writes are required.
func TestAlwayswinArchive(t *testing.T) {
	path := os.Getenv("ALWAYSWIN_ARCHIVE")
	if path == "" {
		t.Skip("private archive not supplied")
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var rows []store.DiscordMessage
	require.NoError(t, json.Unmarshal(data, &rows))
	_, v, st := managedExecutor(t)
	e := liveTestEngine(t, v, st, alwayswinProfile)
	// Independently labelled eligible cards and explicit exits in the Nov 19–
	// Dec 3 snapshot. Ranges, split setups and conditional reversals are excluded.
	require.Len(t, rows, 324)
	require.Equal(t, "1574003489099747444", rows[24].MessageID)
	expected := map[int][]string{
		24: {"OPEN ETH"}, 27: {"OPEN BTC"}, 48: {"OPEN BTC"}, 84: {"CLOSE BTC"}, 86: {"CLOSE ETH"},
		127: {"CLOSE BTC", "CLOSE ETH"}, 159: {"OPEN BTC"}, 162: {"OPEN ETH"}, 184: {"OPEN SOL"},
		194: {"OPEN ETH"}, 197: {"OPEN BTC"}, 213: {"OPEN BTC"}, 216: {"OPEN ETH"}, 220: {"OPEN SOL"},
		239: {"OPEN ETH"}, 262: {"OPEN ETH"}, 264: {"OPEN BTC"}, 269: {"OPEN BTC"}, 272: {"OPEN SOL"},
	}
	for i := range rows {
		m := &rows[i]
		_, err := st.DiscordMessage().Upsert(m)
		require.NoError(t, err)
		got, _, _, err := e.interpret("archive", "", m, false, true)
		require.NoError(t, err)
		var actions []string
		for _, ins := range got.Flatten() {
			skip, detail, err := ValidateActionEvidenceDetailed(ins, e.messageSources(m))
			require.NoError(t, err)
			if ins.IsActionable() {
				require.Equal(t, SkipNone, skip, detail)
				actions = append(actions, string(ins.Action)+" "+ins.Symbol)
			}
		}
		require.Equal(t, expected[i], actions, fmt.Sprint("archive row ", i))
		if i > 0 {
			require.False(t, m.MessageTimestamp.Before(rows[i-1].MessageTimestamp), fmt.Sprint(i))
		}
	}
}

func TestAlwayswinManagementAndPriceConflicts(t *testing.T) {
	_, v, st := managedExecutor(t)
	e := liveTestEngine(t, v, st, alwayswinProfile)
	for _, tc := range []struct {
		body, reply string
		action      Action
		targets     int
	}{
		{"Closed $BTC and $ETH Short", "", ActionClose, 2},
		{"Closed on partial profits on BTC", "", ActionReduce, 1},
		{"Closed on partial profits", "reply", ActionReduce, 1},
		{"Adjust BTC SL 60000", "", ActionUpdateSL, 1},
		{"$ETH TP1 1600\nTP2 1500", "", ActionUpdateTP, 1},
		{solCard + "\n-----------------------\n止损 80", "", ActionIgnore, 0},
		{solCard + "\n-----------------------\n做多 SOL", "", ActionIgnore, 0},
		{"$BTC SL 60400\n59500\nTP 55500", "", ActionIgnore, 0},
	} {
		m := &store.DiscordMessage{Content: tc.body, ReplyToMessageID: tc.reply, ChannelID: "chan-1", AuthorID: "author", MessageID: "m", MessageTimestamp: time.Now().UTC()}
		got, _, _, err := e.interpret("test", "", m, false, true)
		require.NoError(t, err)
		n := 0
		for _, ins := range got.Flatten() {
			if !ins.IsActionable() {
				continue
			}
			skip, detail, err := ValidateActionEvidenceDetailed(ins, e.messageSources(m))
			require.NoError(t, err)
			require.Equal(t, SkipNone, skip, tc.body+": "+detail)
			require.Equal(t, tc.action, ins.Action)
			n++
		}
		require.Equal(t, tc.targets, n, tc.body)
	}
}

func TestAlwayswinTargetAllocation(t *testing.T) {
	data, err := os.ReadFile("../testdata/copytrading/alwayswin_regressions.json")
	require.NoError(t, err)
	var fixtures []struct {
		Body    string
		Entry   float64
		Targets []float64
	}
	require.NoError(t, json.Unmarshal(data, &fixtures))
	for _, f := range fixtures {
		ins := interpretAlwayswin(&store.DiscordMessage{Content: f.Body})
		require.Equal(t, ActionOpen, ins.Action)
		require.Equal(t, f.Entry, ins.EntryOrders[0].Price.Price)
		var prices []float64
		for _, tp := range ins.TakeProfitLevels {
			prices = append(prices, tp.Price.Price)
			require.Nil(t, tp.Ratio)
		}
		require.Equal(t, f.Targets, prices)
		kept, levels, dropped := CapTPLadder(prices, ins.TakeProfitLevels, ins.Direction)
		size := min(3, len(prices))
		require.Equal(t, prices[:size], kept)
		require.ElementsMatch(t, prices[size:], dropped)
		ratios, err := AllocateTPRatios(levels, []float64{50, 30, 20})
		require.NoError(t, err)
		require.Equal(t, [][]float64{{100}, {50, 50}, {50, 30, 20}}[size-1], ratios)
	}
}
