package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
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

// costAnthropic prices disjoint usage categories, each part of the usage at
// the rates of the model that used it. Optional cache-write rates become
// required only when the provider reports consumption in that category, and
// another model's price only when the provider reports consumption by it.
func (p PricingTable) costAnthropic(model string, usage anthropicUsage) (int64, error) {
	if _, ok := p.Models[model]; !ok {
		return 0, fmt.Errorf("modelgateway: no administrator pricing for model %q", model)
	}
	var total int64
	for _, part := range usage.byModel(model) {
		// A model without a row has a zero price, which states no rate.
		cost, err := p.Models[part.model].Cost(anthropicTokens(part.usage)...)
		if err != nil {
			return 0, fmt.Errorf("modelgateway: invalid trusted model usage or missing administrator rate: %w", err)
		}
		if cost > math.MaxInt64-total {
			return 0, errors.New("modelgateway: model usage cost overflow")
		}
		total += cost
	}
	return total, nil
}

// byModel splits the usage by the model whose rates bill it, the requested
// model's part first.
func (u anthropicUsage) byModel(requested string) []anthropicModelUsage {
	parts := []anthropicModelUsage{{requested, u}}
	if u.others == nil {
		return parts
	}
	own := &parts[0].usage
	for _, other := range *u.others {
		own.Input -= other.usage.Input
		own.CacheRead -= other.usage.CacheRead
		own.CacheWrite5m -= other.usage.CacheWrite5m
		own.CacheWrite1h -= other.usage.CacheWrite1h
		own.Output -= other.usage.Output
	}
	return append(parts, *u.others...)
}

// anthropicTokens is Anthropic usage by category.
func anthropicTokens(usage anthropicUsage) []price.Tokens {
	return []price.Tokens{
		{Category: price.Input, Count: usage.Input},
		{Category: price.CachedInput, Count: usage.CacheRead},
		{Category: price.CacheWrite5m, Count: usage.CacheWrite5m},
		{Category: price.CacheWrite1h, Count: usage.CacheWrite1h},
		{Category: price.Output, Count: usage.Output},
	}
}
