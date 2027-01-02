package workmeasure

type TokenAmounts struct {
	Input      *int64   `json:"input"`
	CacheWrite *int64   `json:"cache_write"`
	CacheRead  *int64   `json:"cache_read"`
	Output     *int64   `json:"output"`
	CostUSD    *float64 `json:"cost_usd"`
}

func zeroTokenAmounts() TokenAmounts {
	return TokenAmounts{Input: new(int64(0)), CacheWrite: new(int64(0)), CacheRead: new(int64(0)),
		Output: new(int64(0)), CostUSD: new(0.0)}
}

func SumKnown[T int64 | float64](values ...*T) *T {
	var sum T
	for _, value := range values {
		if value == nil {
			return nil
		}
		sum += *value
	}
	return &sum
}

func (a *TokenAmounts) add(b TokenAmounts) {
	a.Input = SumKnown(a.Input, b.Input)
	a.CacheWrite = SumKnown(a.CacheWrite, b.CacheWrite)
	a.CacheRead = SumKnown(a.CacheRead, b.CacheRead)
	a.Output = SumKnown(a.Output, b.Output)
	a.CostUSD = SumKnown(a.CostUSD, b.CostUSD)
}
