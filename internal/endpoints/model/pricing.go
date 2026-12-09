package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/andrewmccall/sproozi/internal/endpoints/model/price"
)

// PricingTable contains the exact model identifiers an administrator permits
// the gateway to cost. A model absent from this table is denied. A model's
// rates are read only through price.Price, which never reads an omitted rate
// as 0.
type PricingTable struct {
	Models map[string]price.Price `json:"models"`
}

// LoadPricingTable decodes and validates one strict administrator-owned JSON
// pricing document.
func LoadPricingTable(r io.Reader) (*PricingTable, error) {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	var table PricingTable
	if err := decoder.Decode(&table); err != nil {
		return nil, fmt.Errorf("modelgateway: decode administrator pricing: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("modelgateway: pricing must contain exactly one JSON document")
		}
		return nil, fmt.Errorf("modelgateway: decode administrator pricing: %w", err)
	}
	if len(table.Models) == 0 {
		return nil, fmt.Errorf("modelgateway: administrator pricing must contain at least one model")
	}
	for model, modelPrice := range table.Models {
		if strings.TrimSpace(model) == "" {
			return nil, fmt.Errorf("modelgateway: administrator pricing contains an empty model identifier")
		}
		switch err := modelPrice.Validate(); {
		case errors.Is(err, price.ErrRequiredRate):
			return nil, fmt.Errorf("modelgateway: administrator pricing for model %q must contain positive rates", model)
		case errors.Is(err, price.ErrNegativeRate):
			return nil, fmt.Errorf("modelgateway: administrator cache-write pricing for model %q must not be negative", model)
		case err != nil:
			return nil, fmt.Errorf("modelgateway: administrator pricing for model %q: %w", model, err)
		}
	}
	return &table, nil
}

// Cost prices OpenAI usage: input other than cached input, cached input and
// output. It fails for a model the table does not price and for usage the
// model's price cannot price.
func (p PricingTable) Cost(model string, input, cachedInput, output int64) (int64, error) {
	modelPrice, ok := p.Models[model]
	if !ok {
		return 0, fmt.Errorf("modelgateway: no administrator pricing for model %q", model)
	}
	if input < 0 || cachedInput < 0 || output < 0 || cachedInput > input {
		return 0, fmt.Errorf("modelgateway: invalid trusted model usage")
	}
	cost, err := modelPrice.Cost(price.Tokens{Category: price.Input, Count: input - cachedInput},
		price.Tokens{Category: price.CachedInput, Count: cachedInput},
		price.Tokens{Category: price.Output, Count: output})
	if err != nil {
		return 0, fmt.Errorf("modelgateway: invalid trusted model usage or missing administrator rate: %w", err)
	}
	return cost, nil
}

// costAnthropic prices disjoint usage categories. Optional cache-write rates
// become required only when the provider reports consumption in that category.
func (p PricingTable) costAnthropic(model string, usage anthropicUsage) (int64, error) {
	modelPrice, ok := p.Models[model]
	if !ok {
		return 0, fmt.Errorf("modelgateway: no administrator pricing for model %q", model)
	}
	cost, err := modelPrice.Cost(anthropicTokens(usage, usage.Output)...)
	if err != nil {
		return 0, fmt.Errorf("modelgateway: invalid trusted model usage or missing administrator rate: %w", err)
	}
	return cost, nil
}

// anthropicTokens is Anthropic usage by category, with the given output.
func anthropicTokens(usage anthropicUsage, output int64) []price.Tokens {
	return []price.Tokens{
		{Category: price.Input, Count: usage.Input},
		{Category: price.CachedInput, Count: usage.CacheRead},
		{Category: price.CacheWrite5m, Count: usage.CacheWrite5m},
		{Category: price.CacheWrite1h, Count: usage.CacheWrite1h},
		{Category: price.Output, Count: output},
	}
}
