package price_test

import (
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/andrewmccall/sproozi/internal/endpoints/model/price"
)

// A rate that is omitted, zero or negative is not stated, so Rate never
// hands a caller 0 as if it were a price.
func TestRateSaysWhetherThePriceStatesIt(t *testing.T) {
	p := price.New(price.Rates{InputMicrosPerMillionTokens: 3, CachedInputMicrosPerMillionTokens: 0,
		OutputMicrosPerMillionTokens: -1, CacheWrite5mMicrosPerMillionTokens: 5})
	for category, want := range map[price.Category]struct {
		micros int64
		ok     bool
	}{
		price.Input: {3, true}, price.CachedInput: {0, false}, price.Output: {0, false},
		price.CacheWrite5m: {5, true}, price.CacheWrite1h: {0, false}, price.Category(200): {0, false},
	} {
		if micros, ok := p.Rate(category); micros != want.micros || ok != want.ok {
			t.Errorf("Rate(%s) = %d, %v; want %d, %v", category, micros, ok, want.micros, want.ok)
		}
	}
	if _, ok := (price.Price{}).Rate(price.Input); ok {
		t.Error("the zero price states a rate")
	}
}

// Cost prices only what it has rates for: a non-zero count in a category
// with no rate is ErrUnpriced, never a cost of 0 for those tokens.
func TestCostRefusesTokensWithoutARate(t *testing.T) {
	p := price.New(price.Rates{InputMicrosPerMillionTokens: 1_000_000, CachedInputMicrosPerMillionTokens: 1,
		OutputMicrosPerMillionTokens: 2_000_000})
	got, err := p.Cost(price.Tokens{Category: price.Input, Count: 10}, price.Tokens{Category: price.Output, Count: 5},
		price.Tokens{Category: price.CacheWrite5m})
	if err != nil || got != 20 {
		t.Fatalf("cost = %d, %v; want 20 with no cache-write tokens", got, err)
	}
	if got, err := p.Cost(price.Tokens{Category: price.CachedInput, Count: 1}); err != nil || got != 1 {
		t.Fatalf("a fraction of a micro-dollar = %d, %v; want it rounded up to 1", got, err)
	}
	for _, tokens := range []price.Tokens{{Category: price.CacheWrite5m, Count: 1}, {Category: price.CacheWrite1h, Count: 1}} {
		if _, err := p.Cost(tokens); !errors.Is(err, price.ErrUnpriced) {
			t.Errorf("%s tokens without a rate: error = %v, want ErrUnpriced", tokens.Category, err)
		}
	}
	if _, err := p.Cost(price.Tokens{Category: price.Input, Count: -1}); err == nil {
		t.Error("a negative count was priced")
	}
	huge := price.New(price.Rates{InputMicrosPerMillionTokens: math.MaxInt64})
	if _, err := huge.Cost(price.Tokens{Category: price.Input, Count: math.MaxInt64}); err == nil {
		t.Error("an overflowing cost was priced")
	}
}

func TestValidateRequiresInputCachedInputAndOutputRates(t *testing.T) {
	valid := price.Rates{InputMicrosPerMillionTokens: 1, CachedInputMicrosPerMillionTokens: 1, OutputMicrosPerMillionTokens: 1}
	if err := price.New(valid).Validate(); err != nil {
		t.Fatalf("cache-write rates are optional: %v", err)
	}
	for name, tc := range map[string]struct {
		edit func(*price.Rates)
		want error
	}{
		"no input":                {func(r *price.Rates) { r.InputMicrosPerMillionTokens = 0 }, price.ErrRequiredRate},
		"no cached input":         {func(r *price.Rates) { r.CachedInputMicrosPerMillionTokens = 0 }, price.ErrRequiredRate},
		"negative output":         {func(r *price.Rates) { r.OutputMicrosPerMillionTokens = -1 }, price.ErrRequiredRate},
		"negative 5m cache write": {func(r *price.Rates) { r.CacheWrite5mMicrosPerMillionTokens = -1 }, price.ErrNegativeRate},
		"negative 1h cache write": {func(r *price.Rates) { r.CacheWrite1hMicrosPerMillionTokens = -1 }, price.ErrNegativeRate},
	} {
		rates := valid
		tc.edit(&rates)
		if err := price.New(rates).Validate(); !errors.Is(err, tc.want) {
			t.Errorf("%s: error = %v, want %v", name, err, tc.want)
		}
	}
}

// The pricing file's JSON shape is unchanged: the same field names, the
// cache-write rates optional and omitted when unstated, and an unknown field
// refused.
func TestPriceJSONKeepsThePricingFileShape(t *testing.T) {
	const document = `{"inputMicrosPerMillionTokens":3000000,"cachedInputMicrosPerMillionTokens":300000,` +
		`"outputMicrosPerMillionTokens":15000000,"cacheWrite5mMicrosPerMillionTokens":3750000}`
	var p price.Price
	if err := json.Unmarshal([]byte(document), &p); err != nil {
		t.Fatal(err)
	}
	if rate, ok := p.Rate(price.CacheWrite5m); !ok || rate != 3_750_000 {
		t.Fatalf("5 minute cache-write rate = %d, %v", rate, ok)
	}
	if _, ok := p.Rate(price.CacheWrite1h); ok {
		t.Fatal("an omitted 1 hour cache-write rate is stated")
	}
	encoded, err := json.Marshal(p)
	if err != nil || string(encoded) != document {
		t.Fatalf("encoded = %s, %v; want %s", encoded, err, document)
	}
	if err := json.Unmarshal([]byte(`{"inputMicrosPerMillionTokens":1,"secret":"no"}`), &p); err == nil {
		t.Fatal("an unknown field was accepted")
	}
}
