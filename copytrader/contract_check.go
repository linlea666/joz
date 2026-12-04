package copytrader

import (
	"errors"
	"fmt"

	"nofx/trader/types"
)

func (e *Engine) checkEntryContract(traceID, signalID, messageID, symbol string) error {
	reader, ok := e.exec.ex.(types.MarketRulesReader)
	if !ok {
		return nil
	}
	rules, err := reader.MarketRules(symbol)
	check := contractStatusCheck(rules, err)
	if check.Status == "passed" {
		return nil
	}
	code := check.Code
	if err == nil {
		err = fmt.Errorf("%s", check.Detail)
	}
	fields := map[string]interface{}{"symbol": symbol, "error_code": code, "stage": "contract_preflight"}
	if rules != nil {
		fields["contract_status"] = rules.Status
		fields["contract_type"] = rules.ContractType
		fields["quote_asset"] = rules.QuoteAsset
	}
	e.events.Warn(traceID, signalID, messageID, EvRiskRejected, "entry contract check blocked submission", fields)
	return fmt.Errorf("%s: contract capability: %w", code, err)
}

func contractStatusCheck(rules *types.ManagedMarketRules, err error) ReplayCheck {
	switch {
	case rules != nil && rules.Status != "" && rules.Status != "TRADING":
		return ReplayCheck{Status: "failed", Code: "CONTRACT_NOT_TRADING", Detail: rules.Status}
	case rules != nil && err != nil:
		return ReplayCheck{Status: "failed", Code: "CONTRACT_RULES_REJECTED", Detail: err.Error()}
	case errors.Is(err, types.ErrInstrumentUnavailable):
		return ReplayCheck{Status: "failed", Code: "CONTRACT_UNAVAILABLE", Detail: err.Error()}
	case err != nil:
		return ReplayCheck{Status: "unavailable", Code: "CONTRACT_CHECK_FAILED", Detail: err.Error()}
	case rules == nil:
		return ReplayCheck{Status: "unavailable", Code: "EMPTY_CONTRACT_RULES"}
	case rules.Status == "":
		return ReplayCheck{Status: "unavailable", Code: "MISSING_CONTRACT_STATUS", Detail: "exchange returned no trading status"}
	default:
		return ReplayCheck{Status: "passed", Detail: rules.Status}
	}
}
