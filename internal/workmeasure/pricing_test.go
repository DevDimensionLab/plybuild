package workmeasure

import (
	"math"
	"testing"
	"time"
)

func TestCostUsesTheLatestApplicableRatesForEachTokenType(t *testing.T) {
	rates := TokenPrices{new(2.0), new(3.0), new(4.0), new(0.5), new(5.0)}
	prices := PriceList{
		{ValidFrom: "2026-12-31", Provider: providerClaude, Model: "opus", USDPerMillion: rates},
		{ValidFrom: "2027-01-01", Provider: providerCodex, Model: "opus", USDPerMillion: TokenPrices{}},
		{ValidFrom: "2026-12-30", Provider: providerClaude, Model: "opus", USDPerMillion: TokenPrices{}},
		{ValidFrom: "2027-01-01", Provider: providerClaude, Model: "opus", USDPerMillion: TokenPrices{}},
	}
	at := time.Date(2026, 12, 30, 23, 0, 0, 0, time.UTC).In(time.FixedZone("Oslo", 3600))
	call := PriceUsage{Model: "opus", Input: new(int64(100)), CacheWrite: new(int64(500)), CacheWrite5m: new(int64(200)),
		CacheWrite1h: new(int64(300)), CacheRead: new(int64(400)), Output: new(int64(500)),
		Speed: new("standard"), InferenceGeo: new("global")}
	want := 0.0047
	if got := prices.CostUSD(providerClaude, at.Format(time.DateOnly), call); got == nil || math.Abs(*got-want) > 1e-12 {
		t.Fatalf("cost = %v, want %g", got, want)
	}
}

func TestCostIsUnknownWhenApplicableRatesOrMeasurementsAreMissing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*PriceUsage, *Price)
	}{
		{"model without a price", func(c *PriceUsage, p *Price) { c.Model = "unpriced" }},
		{"rates not yet applicable", func(c *PriceUsage, p *Price) { p.ValidFrom = "2027-01-01" }},
		{"missing rate for used tokens", func(c *PriceUsage, p *Price) { p.USDPerMillion.Output = nil }},
		{"missing split for cache writes", func(c *PriceUsage, p *Price) { c.CacheWrite1h = nil }},
		{"unknown read tokens", func(c *PriceUsage, p *Price) { c.CacheRead = nil }},
		{"fast mode", func(c *PriceUsage, p *Price) { c.Speed = new("fast") }},
		{"US inference", func(c *PriceUsage, p *Price) { c.InferenceGeo = new("us") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := PriceUsage{Model: "opus", Input: new(int64(1)), CacheWrite: new(int64(1)), CacheWrite5m: new(int64(1)),
				CacheWrite1h: new(int64(0)), CacheRead: new(int64(1)), Output: new(int64(1))}
			row := Price{ValidFrom: "2026-12-31", Provider: providerClaude, Model: "opus",
				USDPerMillion: TokenPrices{Input: new(2.0), CacheWrite5m: new(3.0), CacheRead: new(0.5), Output: new(5.0)}}
			price := func() *float64 {
				return PriceList{row}.CostUSD(providerClaude, "2026-12-31", call)
			}
			if got := price(); got == nil || *got != 0.0000105 {
				t.Fatalf("baseline cost = %v, want 0.0000105", got)
			}
			tc.change(&call, &row)
			if got := price(); got != nil {
				t.Fatalf("cost = %g, want unknown", *got)
			}
		})
	}
}

func TestDefaultPricesApplyOnlyFromTheirEffectiveDate(t *testing.T) {
	prices, err := DefaultPrices()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		model string
		want  float64
	}{
		{"claude-fable-5-2", 74.2},
		{"claude-opus-5-5", 37.2},
		{"claude-sonnet-5-5", 18.6},
	} {
		call := PriceUsage{Model: tc.model, Input: new(int64(1e6)), CacheWrite: new(int64(2e6)), CacheWrite5m: new(int64(1e6)),
			CacheWrite1h: new(int64(1e6)), CacheRead: new(int64(1e6)), Output: new(int64(1e6))}
		at := time.Date(2027, 1, 2, 0, 0, 0, 0, time.FixedZone("Oslo", 3600))
		if got := prices.CostUSD(providerClaude, at.Add(-time.Nanosecond).Format(time.DateOnly), call); got != nil {
			t.Errorf("%s cost before effective date = %g, want unknown", tc.model, *got)
		}
		if got := prices.CostUSD(providerClaude, at.Format(time.DateOnly), call); got == nil || math.Abs(*got-tc.want) > 1e-12 {
			t.Errorf("%s cost = %v, want %g", tc.model, got, tc.want)
		}
	}
}

func TestHaikuPricesAllTokenTypesAtTheRateForTheWholePrompt(t *testing.T) {
	prices, err := DefaultPrices()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		read  *int64
		price *float64
	}{
		{"below 100000", new(int64(69999)), new(0.00582499)},
		{"exactly 100000", new(int64(70000)), new(0.005825)},
		{"above 100000", new(int64(70001)), new(0.02912505)},
		{"unknown prompt length", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := PriceUsage{Model: "claude-haiku-5-5", Input: new(int64(10000)), CacheWrite: new(int64(20000)),
				CacheWrite5m: new(int64(5000)), CacheWrite1h: new(int64(15000)), CacheRead: tc.read,
				Output: new(int64(1000))}
			got := prices.CostUSD(providerClaude, "2027-01-02", call)
			if tc.price == nil {
				if got != nil {
					t.Fatalf("cost = %g, want unknown", *got)
				}
				return
			}
			if got == nil || math.Abs(*got-*tc.price) > 1e-12 {
				t.Fatalf("cost = %v, want %g", got, *tc.price)
			}
		})
	}
}
