// Package price holds one model's administrator-owned rates and prices token
// counts with them.
//
// A rate the administrator did not state is absent, not zero. Price keeps its
// rates in unexported fields, so code outside this package reads a rate only
// through Rate, which says whether the rate is stated, or prices tokens through
// Cost, which refuses a non-zero count in a category with no rate. No caller
// can multiply an omitted rate in as 0.
package price

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
)

const tokensPerMillion = 1_000_000

// Category is one kind of token a model price can rate.
type Category uint8

// The token categories, in the order Rates lists them.
const (
	Input Category = iota
	CachedInput
	Output
	CacheWrite5m
	CacheWrite1h
	categories
)

var categoryNames = [categories]string{"input", "cached input", "output", "5 minute cache write", "1 hour cache write"}

func (c Category) String() string {
	if c >= categories {
		return fmt.Sprintf("category %d", uint8(c))
	}
	return categoryNames[c]
}

// Rates is how an administrator writes one model's price: millionths of a US
// dollar per million tokens. Using the provider's published unit preserves
// fractional micro-dollar per-token rates without floating-point arithmetic.
// A zero rate is one the price does not state. It is the pricing file's JSON
// shape; only New turns it into a Price, and nothing turns a Price back into
// Rates.
type Rates struct {
	InputMicrosPerMillionTokens        int64 `json:"inputMicrosPerMillionTokens"`
	CachedInputMicrosPerMillionTokens  int64 `json:"cachedInputMicrosPerMillionTokens"`
	OutputMicrosPerMillionTokens       int64 `json:"outputMicrosPerMillionTokens"`
	CacheWrite5mMicrosPerMillionTokens int64 `json:"cacheWrite5mMicrosPerMillionTokens,omitempty"`
	CacheWrite1hMicrosPerMillionTokens int64 `json:"cacheWrite1hMicrosPerMillionTokens,omitempty"`
}

// Price is one model's rates. Its zero value states no rate.
type Price struct {
	micros [categories]int64
}

// New is the price with the given rates. It does not validate them: Validate
// does, and a rate that is not positive is simply not stated.
func New(r Rates) Price {
	return Price{micros: [categories]int64{
		Input:        r.InputMicrosPerMillionTokens,
		CachedInput:  r.CachedInputMicrosPerMillionTokens,
		Output:       r.OutputMicrosPerMillionTokens,
		CacheWrite5m: r.CacheWrite5mMicrosPerMillionTokens,
		CacheWrite1h: r.CacheWrite1hMicrosPerMillionTokens,
	}}
}

// Rate is the price's rate for c in millionths of a US dollar per million
// tokens, and whether the price states one. A rate that is omitted, zero or
// negative is not stated, and Rate then returns 0 and false.
func (p Price) Rate(c Category) (micros int64, ok bool) {
	if c >= categories || p.micros[c] <= 0 {
		return 0, false
	}
	return p.micros[c], true
}

// Errors Validate returns.
var (
	ErrRequiredRate = errors.New("input, cached-input and output rates must be positive")
	ErrNegativeRate = errors.New("cache-write rates must not be negative")
)

// Validate refuses a price a pricing file must not hold: one without positive
// input, cached-input and output rates, or with a negative cache-write rate.
// The cache-write rates are optional.
func (p Price) Validate() error {
	for _, c := range []Category{Input, CachedInput, Output} {
		if p.micros[c] <= 0 {
			return ErrRequiredRate
		}
	}
	if p.micros[CacheWrite5m] < 0 || p.micros[CacheWrite1h] < 0 {
		return ErrNegativeRate
	}
	return nil
}

// UnmarshalJSON decodes one price as Rates, refusing a field Rates does not
// name, as the pricing file's decoder does for the rest of the file.
func (p *Price) UnmarshalJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var r Rates
	if err := decoder.Decode(&r); err != nil {
		return err
	}
	*p = New(r)
	return nil
}

// MarshalJSON encodes the price as the Rates it was made from.
func (p Price) MarshalJSON() ([]byte, error) {
	return json.Marshal(Rates{
		InputMicrosPerMillionTokens:        p.micros[Input],
		CachedInputMicrosPerMillionTokens:  p.micros[CachedInput],
		OutputMicrosPerMillionTokens:       p.micros[Output],
		CacheWrite5mMicrosPerMillionTokens: p.micros[CacheWrite5m],
		CacheWrite1hMicrosPerMillionTokens: p.micros[CacheWrite1h],
	})
}

// Tokens is a count of tokens in one category.
type Tokens struct {
	Category Category
	Count    int64
}

// ErrUnpriced is the error Cost returns for tokens in a category the price
// states no rate for.
var ErrUnpriced = errors.New("price: tokens in a category the price states no rate for")

// Cost prices the token counts in millionths of a US dollar, rounding any
// fractional micro-dollar up so accounting never understates what is charged
// against a hard ceiling. A count of 0 needs no rate. Cost fails with
// ErrUnpriced for a non-zero count in a category the price states no rate
// for, and fails for a negative count or a cost too large for an int64; it
// never prices a count at 0 because a rate is missing.
func (p Price) Cost(tokens ...Tokens) (int64, error) {
	numerator := new(big.Int)
	for _, t := range tokens {
		if t.Count < 0 {
			return 0, fmt.Errorf("price: negative %s token count", t.Category)
		}
		if t.Count == 0 {
			continue
		}
		rate, ok := p.Rate(t.Category)
		if !ok {
			return 0, fmt.Errorf("%w: %s", ErrUnpriced, t.Category)
		}
		numerator.Add(numerator, new(big.Int).Mul(big.NewInt(t.Count), big.NewInt(rate)))
	}
	quotient, remainder := new(big.Int), new(big.Int)
	quotient.QuoRem(numerator, big.NewInt(tokensPerMillion), remainder)
	if remainder.Sign() > 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	if !quotient.IsInt64() {
		return 0, errors.New("price: cost overflow")
	}
	return quotient.Int64(), nil
}
