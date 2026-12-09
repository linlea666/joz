package copytrader

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// TraderType distinguishes the autonomous market-scan trader from the
// Discord copy-trading trader. The two modes are mutually exclusive.
type TraderType string

const (
	TraderTypeAIScan TraderType = "ai_scan"
	TraderTypeCopy   TraderType = "copy_trading"
)

// RiskMode determines how position size is derived.
type RiskMode string

const (
	// RiskModeByLoss ("以损定量"): qty = riskAmount / |entry - stopLoss|.
	RiskModeByLoss RiskMode = "by_loss"
	// RiskModePercent: margin = equity * riskAmount%, qty = margin*leverage/entry.
	RiskModePercent RiskMode = "percent"
	// RiskModeFixed: margin = riskAmount USD, qty = margin*leverage/entry.
	RiskModeFixed RiskMode = "fixed"
)

const (
	EntryPolicyLegacy      = "legacy"
	EntryPolicySplit       = "market_reference_split"
	EntryPolicyParticipate = "market_reference_participate"
	DualPriceLegacy        = "legacy"
	DualPriceRange         = "range"
	DualPriceSplit         = "market_then_limit"
	DualPriceReject        = "reject"
)

// Both opt-in policies use the same managed two-leg execution and risk budget.
func sharedRiskEntryPolicy(policy string) bool {
	return policy == EntryPolicySplit || policy == EntryPolicyParticipate
}

// CopyTradingConfig is the per-trader copy-trading configuration.
// Stored as JSON in traders.copy_trading_config; parse via ParseCopyTradingConfig.
type CopyTradingConfig struct {
	// Signal source
	PrimaryChannelID      string   `json:"primary_channel_id"`
	SourceMode            string   `json:"source_mode,omitempty"`
	SourceAuthorNames     []string `json:"source_author_names,omitempty"`
	SourceChannelIDs      []string `json:"source_channel_ids,omitempty"`
	SourceAuthorIDs       []string `json:"source_author_ids,omitempty"` // empty = accept all authors
	ChannelNotes          string   `json:"channel_notes,omitempty"`     // free-text channel profile injected into the prompt
	InterpretationProfile string   `json:"interpretation_profile,omitempty"`
	EntryPolicy           string   `json:"entry_policy,omitempty"`
	MarketDualPriceMode   string   `json:"market_dual_price_mode,omitempty"`
	DefaultReduceRatio    *float64 `json:"default_reduce_ratio,omitempty"`

	// AI parsing
	AlwayswinGold        bool `json:"alwayswin_okx_gold,omitempty"`
	AlwayswinAI          bool `json:"alwayswin_ai,omitempty"`
	ParseImages          bool `json:"parse_images"`
	SendPositionSnapshot bool `json:"send_position_snapshot"`
	SignalContextEnabled bool `json:"signal_context_enabled"`
	ContextLookbackDays  int  `json:"context_lookback_days"`
	// ReasoningEffort is RESERVED and not wired into the LLM layer yet
	// ("", "low", "medium", "high"). Setting it has NO effect in V1.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`

	// Risk
	RiskMode               RiskMode `json:"risk_mode"`
	RiskAmountUSD          float64  `json:"risk_amount_usd"`           // by_loss: USD risk; percent: % of equity; fixed: margin USD
	MaxPositionNotionalUSD float64  `json:"max_position_notional_usd"` // hard cap on single-position notional; must be > 0 (stored 0 is read as DefaultMaxPositionNotionalUSD)
	MaxOpenPositions       int      `json:"max_open_positions"`
	MajorLeverage          int      `json:"major_leverage"`
	AltcoinLeverage        int      `json:"altcoin_leverage"`

	// Entry
	MajorPriceOffsetPct   float64 `json:"major_price_offset_pct"`   // market entry deviation threshold for BTC/ETH (0 = disabled)
	AltcoinPriceOffsetPct float64 `json:"altcoin_price_offset_pct"` // same for other coins (0 = disabled)
	LimitToMarketWithin   bool    `json:"limit_to_market_within_threshold"`
	OpenSignalTTLSeconds  int     `json:"open_signal_ttl_seconds"`
	MgmtSignalTTLSeconds  int     `json:"management_signal_ttl_seconds"`
	EntryTimeoutMinutes   int     `json:"entry_timeout_minutes"` // cancel unfilled limit entries after this long (0 = never)

	// Exit. Stop-loss is always required for live opens (not configurable).
	DefaultTPRatios      string `json:"default_tp_ratios"` // e.g. "50,30,20" — allocation when the author gives multiple TPs without ratios
	AutoBreakevenAfterTP bool   `json:"auto_breakeven_after_tp"`

	// Safety
	DuplicateOpenProtection bool `json:"duplicate_open_protection"`
	Paused                  bool `json:"paused"` // emergency pause: blocks OPEN/ADD, still allows CLOSE/UPDATE_SL

	// Alwayswin AI provisional stop (requires alwayswin_ai). An AI-read OPEN
	// without any stop opens with a stop this many percent from its entry
	// reference; the author's later stop replaces it. 0 disables it.
	AlwayswinProvisionalSLPct float64 `json:"alwayswin_provisional_sl_pct,omitempty"`
	// Email once when a filled trade still has its provisional stop after
	// this many minutes (0 = DefaultProvisionalAlertMinutes).
	AlwayswinProvisionalAlertMinutes int `json:"alwayswin_provisional_sl_alert_minutes,omitempty"`
}

// DefaultCopyTradingConfig returns the recommended defaults
// (mirrors the reference project's proven configuration).
func DefaultCopyTradingConfig() CopyTradingConfig {
	return CopyTradingConfig{
		ParseImages:             true,
		SendPositionSnapshot:    true,
		SignalContextEnabled:    true,
		ContextLookbackDays:     5,
		RiskMode:                RiskModeByLoss,
		RiskAmountUSD:           50,
		MaxPositionNotionalUSD:  DefaultMaxPositionNotionalUSD,
		MaxOpenPositions:        5,
		MajorLeverage:           20,
		AltcoinLeverage:         10,
		MajorPriceOffsetPct:     0.3,
		AltcoinPriceOffsetPct:   1.0,
		LimitToMarketWithin:     true,
		OpenSignalTTLSeconds:    300,
		MgmtSignalTTLSeconds:    1800,
		EntryTimeoutMinutes:     240,
		DefaultTPRatios:         "50,30,20",
		AutoBreakevenAfterTP:    false,
		DuplicateOpenProtection: true,
	}
}

// ParseCopyTradingConfig decodes the stored JSON, applying defaults for
// fields absent from the payload.
func ParseCopyTradingConfig(raw string) (*CopyTradingConfig, error) {
	cfg := DefaultCopyTradingConfig()
	if strings.TrimSpace(raw) == "" {
		return &cfg, nil
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, fmt.Errorf("invalid copy trading config JSON: %w", err)
	}
	// Older configurations stored 0 meaning "default". Normalize it here so
	// they keep starting; Validate rejects 0 for anything constructed anew.
	if cfg.MaxPositionNotionalUSD == 0 {
		cfg.MaxPositionNotionalUSD = DefaultMaxPositionNotionalUSD
	}
	return &cfg, nil
}

// DefaultMaxPositionNotionalUSD is the single-position notional cap applied
// when a stored configuration (or an in-flight entry plan) carries no cap.
const DefaultMaxPositionNotionalUSD = 30000.0

// EffectiveNotionalCap is the ONE interpretation of a notional cap value used
// by every sizing path: a positive finite value is the cap, anything else
// (legacy 0 / missing) is the default cap. There is no "unlimited".
func EffectiveNotionalCap(v float64) float64 {
	if finite(v) && v > 0 {
		return v
	}
	return DefaultMaxPositionNotionalUSD
}

// NotionalCap returns the effective single-position notional cap.
func (c *CopyTradingConfig) NotionalCap() float64 {
	return EffectiveNotionalCap(c.MaxPositionNotionalUSD)
}

// Encode serializes the config for storage.
func (c *CopyTradingConfig) Encode() (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Validate checks the configuration for a copy-trading trader.
func (c *CopyTradingConfig) Validate() error {
	switch c.SourceMode {
	case "", "channel", "chroma":
	default:
		return fmt.Errorf("unknown source_mode")
	}
	if c.SourceMode == "chroma" && (len(c.SourceChannelIDs) == 0 || (len(c.SourceAuthorIDs) == 0 && len(c.SourceAuthorNames) == 0)) {
		return fmt.Errorf("Chroma requires actual source channels and an exact author filter")
	}
	seen := map[string]bool{}
	for _, id := range c.SourceChannelIDs {
		n, err := strconv.ParseUint(id, 10, 64)
		if err != nil || n == 0 || seen[id] {
			return fmt.Errorf("source_channel_ids must contain unique numeric IDs")
		}
		seen[id] = true
	}
	if len(seen) > 20 {
		return fmt.Errorf("at most 20 source channels")
	}
	for _, name := range c.SourceAuthorNames {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("author names cannot be blank")
		}
	}
	switch c.MarketDualPriceMode {
	case "", DualPriceLegacy, DualPriceRange, DualPriceSplit, DualPriceReject:
	default:
		return fmt.Errorf("unknown market_dual_price_mode %q", c.MarketDualPriceMode)
	}
	if c.DefaultReduceRatio != nil && (!finite(*c.DefaultReduceRatio) || *c.DefaultReduceRatio <= 0 || *c.DefaultReduceRatio > 100) {
		return fmt.Errorf("default_reduce_ratio must be within (0,100]")
	}
	if c.EntryTimeoutMinutes < 0 || int64(c.EntryTimeoutMinutes) > math.MaxInt64/int64(time.Minute) || c.OpenSignalTTLSeconds < 0 || int64(c.OpenSignalTTLSeconds) > math.MaxInt64/int64(time.Second) || c.MgmtSignalTTLSeconds < 0 || int64(c.MgmtSignalTTLSeconds) > math.MaxInt64/int64(time.Second) {
		return fmt.Errorf("timeouts must be nonnegative and fit a time.Duration")
	}
	for _, v := range []float64{c.RiskAmountUSD, c.MaxPositionNotionalUSD, c.MajorPriceOffsetPct, c.AltcoinPriceOffsetPct} {
		if !finite(v) || v < 0 {
			return fmt.Errorf("risk and price settings must be finite and nonnegative")
		}
	}
	if c.ReasoningEffort != "" {
		return fmt.Errorf("reasoning_effort is reserved and not supported")
	}
	if c.InterpretationProfile == alwayswinProfile && c.SourceMode == "chroma" {
		return fmt.Errorf("Alwayswin requires direct channel messages")
	}
	if c.AlwayswinAI && (c.InterpretationProfile != alwayswinProfile || c.SourceMode == "chroma") {
		return fmt.Errorf("Alwayswin AI 解读需要 Alwayswin 预设，且信号源为频道直连消息")
	}
	if !finite(c.AlwayswinProvisionalSLPct) || c.AlwayswinProvisionalSLPct < 0 || c.AlwayswinProvisionalSLPct > MaxProvisionalSLPct {
		return fmt.Errorf("临时止损百分比 alwayswin_provisional_sl_pct 必须在 0 到 %g 之间（0 为关闭）", MaxProvisionalSLPct)
	}
	if c.AlwayswinProvisionalSLPct > 0 && !c.AlwayswinAI {
		return fmt.Errorf("临时止损需要开启 Alwayswin AI 解读")
	}
	if c.AlwayswinProvisionalAlertMinutes < 0 || c.AlwayswinProvisionalAlertMinutes > MaxProvisionalAlertMinutes {
		return fmt.Errorf("未补止损提醒分钟数 alwayswin_provisional_sl_alert_minutes 必须在 1 到 %d 之间（0 为默认 %d）", MaxProvisionalAlertMinutes, DefaultProvisionalAlertMinutes)
	}
	if _, ok := LookupInterpretationPreset(c.InterpretationProfile); !ok {
		return fmt.Errorf("unknown interpretation_profile %q", c.InterpretationProfile)
	}
	if c.EntryPolicy != "" && c.EntryPolicy != EntryPolicyLegacy && !sharedRiskEntryPolicy(c.EntryPolicy) {
		return fmt.Errorf("unknown entry_policy %q", c.EntryPolicy)
	}
	if (sharedRiskEntryPolicy(c.EntryPolicy) || c.MarketDualPriceMode == DualPriceSplit) && c.RiskMode != RiskModeByLoss {
		return fmt.Errorf("shared-risk entry requires by_loss risk mode")
	}
	if strings.TrimSpace(c.PrimaryChannelID) == "" {
		return fmt.Errorf("primary_channel_id is required")
	}
	if _, err := strconv.ParseUint(strings.TrimSpace(c.PrimaryChannelID), 10, 64); err != nil {
		return fmt.Errorf("primary_channel_id must be a numeric Discord channel id")
	}
	switch c.RiskMode {
	case RiskModeByLoss, RiskModePercent, RiskModeFixed:
	default:
		return fmt.Errorf("invalid risk_mode: %q", c.RiskMode)
	}
	if c.RiskAmountUSD <= 0 {
		return fmt.Errorf("risk_amount_usd must be > 0")
	}
	if c.MaxPositionNotionalUSD <= 0 {
		return fmt.Errorf("单仓名义价值上限 max_position_notional_usd 必须大于 0，请填写一个上限（默认 %.0f）(max_position_notional_usd must be > 0; set a notional cap, default %.0f)", DefaultMaxPositionNotionalUSD, DefaultMaxPositionNotionalUSD)
	}
	if c.RiskMode == RiskModePercent && c.RiskAmountUSD > 100 {
		return fmt.Errorf("percent risk mode requires risk_amount_usd <= 100 (it is a percentage)")
	}
	if c.MajorLeverage <= 0 || c.AltcoinLeverage <= 0 {
		return fmt.Errorf("leverage must be > 0")
	}
	if c.MajorLeverage > 125 || c.AltcoinLeverage > 125 {
		return fmt.Errorf("leverage must be <= 125")
	}
	if c.MaxOpenPositions <= 0 {
		return fmt.Errorf("max_open_positions must be > 0")
	}
	if c.ContextLookbackDays < 0 || c.ContextLookbackDays > 30 {
		return fmt.Errorf("context_lookback_days must be within 0-30")
	}
	if c.MajorPriceOffsetPct < 0 || c.AltcoinPriceOffsetPct < 0 {
		return fmt.Errorf("price offset thresholds must be >= 0 (0 disables the tolerance)")
	}
	if _, err := ParseTPRatios(c.DefaultTPRatios); err != nil {
		return err
	}
	return nil
}

// ValidateExchange checks the opt-in execution capability without changing old configurations.
func (c *CopyTradingConfig) ValidateExchange(exchangeType string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.AlwayswinGold && (c.InterpretationProfile != alwayswinProfile || !strings.EqualFold(exchangeType, "okx") || !c.ParseImages || c.SourceMode == "chroma") {
		return fmt.Errorf("Alwayswin 黄金图文跟单需要 OKX、Alwayswin 预设和图片解析")
	}
	// Copy trading needs precise exit/stop recovery that is only implemented
	// and exercised for these venues; others would run without it.
	switch strings.ToLower(strings.TrimSpace(exchangeType)) {
	case "binance", "okx":
	default:
		return fmt.Errorf("跟单仅支持 Binance 与 OKX，交易所 %q 缺少可靠的平仓/止损恢复能力 (copy trading supports Binance and OKX only; exchange %q lacks reliable exit/stop recovery)", exchangeType, exchangeType)
	}
	if (sharedRiskEntryPolicy(c.EntryPolicy) || c.MarketDualPriceMode == DualPriceSplit) && strings.ToLower(exchangeType) != "binance" {
		return fmt.Errorf("shared-risk entry currently supports Binance only")
	}
	return nil
}

// LeverageFor returns the configured leverage for a canonical symbol.
func (c *CopyTradingConfig) LeverageFor(canonicalSymbol string) int {
	if IsMajorSymbol(canonicalSymbol) {
		return c.MajorLeverage
	}
	return c.AltcoinLeverage
}

// PriceOffsetPctFor returns the market-entry deviation threshold (percent)
// for a canonical symbol. 0 means the threshold is disabled.
func (c *CopyTradingConfig) PriceOffsetPctFor(canonicalSymbol string) float64 {
	if IsMajorSymbol(canonicalSymbol) {
		return c.MajorPriceOffsetPct
	}
	return c.AltcoinPriceOffsetPct
}

// ParseTPRatios parses "50,30,20" into ratio values, validating each entry
// and the total (must be >0 and <=100, at most 3 levels in V1).
func ParseTPRatios(s string) ([]float64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return []float64{50, 30, 20}, nil
	}
	parts := strings.Split(s, ",")
	if len(parts) > 3 {
		return nil, fmt.Errorf("default_tp_ratios supports at most 3 levels, got %d", len(parts))
	}
	ratios := make([]float64, 0, len(parts))
	total := 0.0
	for _, p := range parts {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return nil, fmt.Errorf("invalid TP ratio %q", p)
		}
		if !finite(v) || v <= 0 || v > 100 {
			return nil, fmt.Errorf("TP ratio %v out of range (0, 100]", v)
		}
		ratios = append(ratios, v)
		total += v
	}
	if total > 100+1e-9 {
		return nil, fmt.Errorf("TP ratios sum to %.2f, must not exceed 100", total)
	}
	return ratios, nil
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func (c *CopyTradingConfig) ReduceRatio() float64 {
	if c.DefaultReduceRatio != nil {
		return *c.DefaultReduceRatio
	}
	return 50
}

func (c *CopyTradingConfig) ListenChannels() []string {
	if len(c.SourceChannelIDs) > 0 {
		return append([]string(nil), c.SourceChannelIDs...)
	}
	return []string{c.PrimaryChannelID}
}

// A wording-only change does not revoke an in-flight interpretation. Execution
// and source settings do, while the old message keeps its interpretation rules.
//
// The key hashes the configuration's meaning, not its spelling: values the
// runtime treats identically (an omitted field versus its explicit default)
// produce the same key, so re-saving a config with defaults filled in (for
// example when only the trader name or AI model changed) does not revoke the
// route. A config already written in normalized form keeps its previous key.
func (c *CopyTradingConfig) ExecutionKey() string {
	v := c.executionKeyView()
	b, _ := json.Marshal(v)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// executionKeyView returns the normalized copy hashed by ExecutionKey.
func (c *CopyTradingConfig) executionKeyView() CopyTradingConfig {
	v := *c
	// Prompt wording only; never changes execution.
	v.ChannelNotes = ""
	// Reserved and rejected by Validate; never wired into execution.
	v.ReasoningEffort = ""
	if v.EntryPolicy == "" {
		v.EntryPolicy = EntryPolicyLegacy
	}
	if v.InterpretationProfile == "" {
		v.InterpretationProfile = "default"
	}
	if v.MarketDualPriceMode == "" {
		v.MarketDualPriceMode = DualPriceLegacy
	}
	if v.SourceMode == "" {
		v.SourceMode = "channel"
	}
	ratio := c.ReduceRatio()
	v.DefaultReduceRatio = &ratio
	// The channels actually listened to: empty means [primary_channel_id].
	v.SourceChannelIDs = c.ListenChannels()
	return v
}
