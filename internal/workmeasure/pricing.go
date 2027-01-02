package workmeasure

import (
	_ "embed"
	"encoding/json"
)

type PriceUsage struct {
	Model                                                            string
	Input, CacheWrite, CacheWrite5m, CacheWrite1h, CacheRead, Output *int64
	Speed, InferenceGeo                                              *string
}

type TokenPrices struct {
	Input        *float64 `json:"input"`
	CacheWrite5m *float64 `json:"cache_write_5m"`
	CacheWrite1h *float64 `json:"cache_write_1h"`
	CacheRead    *float64 `json:"cache_read"`
	Output       *float64 `json:"output"`
}

type PromptPriceTier struct {
	AboveTokens   int64       `json:"above_tokens"`
	USDPerMillion TokenPrices `json:"usd_per_million"`
}

type Price struct {
	ValidFrom     string           `json:"valid_from"`
	Provider      string           `json:"provider"`
	Model         string           `json:"model"`
	USDPerMillion TokenPrices      `json:"usd_per_million"`
	PromptTier    *PromptPriceTier `json:"prompt_tier,omitempty"`
}

type PriceList []Price

//go:embed prices.json
var priceData []byte

func DefaultPrices() (PriceList, error) {
	var prices PriceList
	err := json.Unmarshal(priceData, &prices)
	return prices, err
}

func (p PriceList) CostUSD(provider, date string, call PriceUsage) *float64 {
	cost, _ := p.QuoteUSD(provider, date, call)
	return cost
}

func (p PriceList) QuoteUSD(provider, date string, call PriceUsage) (*float64, *string) {
	if (call.Speed != nil && *call.Speed != "standard") || (call.InferenceGeo != nil && *call.InferenceGeo != "global") {
		return nil, nil
	}
	var price *Price
	for i := range p {
		row := &p[i]
		if row.Provider == provider && row.Model == call.Model && row.ValidFrom <= date &&
			(price == nil || row.ValidFrom > price.ValidFrom) {
			price = row
		}
	}
	if price == nil || call.CacheWrite == nil {
		return nil, nil
	}
	rates := price.USDPerMillion
	if tier := price.PromptTier; tier != nil {
		prompt := addKnown(addKnown(call.Input, call.CacheRead), call.CacheWrite)
		if prompt == nil {
			return nil, nil
		}
		if *prompt > tier.AboveTokens {
			rates = tier.USDPerMillion
		}
	}
	type charge struct {
		tokens *int64
		rate   *float64
	}
	charges := []charge{
		{call.Input, rates.Input},
		{call.CacheRead, rates.CacheRead},
		{call.Output, rates.Output},
	}
	if *call.CacheWrite > 0 {
		split := addKnown(call.CacheWrite5m, call.CacheWrite1h)
		if split == nil || *split != *call.CacheWrite {
			return nil, nil
		}
		charges = append(charges, charge{call.CacheWrite5m, rates.CacheWrite5m}, charge{call.CacheWrite1h, rates.CacheWrite1h})
	}
	var total float64
	for _, charge := range charges {
		if charge.tokens == nil || (*charge.tokens > 0 && charge.rate == nil) {
			return nil, nil
		}
		if *charge.tokens > 0 {
			total += float64(*charge.tokens) * *charge.rate
		}
	}
	return new(total / 1_000_000), &price.ValidFrom
}
