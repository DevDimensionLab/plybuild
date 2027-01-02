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

func addKnown[T int64 | float64](left, right *T) *T {
	if left == nil || right == nil {
		return nil
	}
	return new(*left + *right)
}

func (a *TokenAmounts) add(b TokenAmounts) {
	a.Input = addKnown(a.Input, b.Input)
	a.CacheWrite = addKnown(a.CacheWrite, b.CacheWrite)
	a.CacheRead = addKnown(a.CacheRead, b.CacheRead)
	a.Output = addKnown(a.Output, b.Output)
	a.CostUSD = addKnown(a.CostUSD, b.CostUSD)
}
