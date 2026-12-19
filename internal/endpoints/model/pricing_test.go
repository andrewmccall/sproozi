package model_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	modelgateway "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/endpoints/model/price"
)

const (
	testResponsesPath = "/v1/responses"
)

func TestPricingTableAccountsInputCachedInputAndOutput(t *testing.T) {
	p := modelgateway.PricingTable{Models: map[string]price.Price{
		"admin-model": price.New(price.Rates{
			InputMicrosPerMillionTokens:       2_000_000,
			CachedInputMicrosPerMillionTokens: 1_000_000,
			OutputMicrosPerMillionTokens:      5_000_000,
		}),
	}}
	got, err := p.Cost("admin-model", 100, 40, 20)
	if err != nil {
		t.Fatal(err)
	}
	if got != 260 {
		t.Fatalf("cost = %d micros, want 260", got)
	}
}

func TestLoadPricingTableAcceptsAdministratorOwnedModelPrices(t *testing.T) {
	pricing, err := modelgateway.LoadPricingTable(strings.NewReader(`{
		"models": {
			"gpt-5.3-codex": {
				"inputMicrosPerMillionTokens": 1750000,
				"cachedInputMicrosPerMillionTokens": 175000,
				"outputMicrosPerMillionTokens": 14000000
			}
		}
	}`))
	if err != nil {
		t.Fatalf("LoadPricingTable: %v", err)
	}

	got, err := pricing.Cost("gpt-5.3-codex", 1_000_000, 100_000, 10_000)
	if err != nil {
		t.Fatalf("Cost: %v", err)
	}
	if got != 1_732_500 {
		t.Fatalf("cost = %d micros, want 1732500", got)
	}
}

func TestLoadPricingTableRejectsInvalidOrAmbiguousConfiguration(t *testing.T) {
	cases := map[string]string{
		"empty models":               `{"models":{}}`,
		"unknown field":              `{"models":{"demo":{"inputMicrosPerMillionTokens":1,"cachedInputMicrosPerMillionTokens":1,"outputMicrosPerMillionTokens":1,"secret":"no"}}}`,
		"zero input price":           `{"models":{"demo":{"inputMicrosPerMillionTokens":0,"cachedInputMicrosPerMillionTokens":1,"outputMicrosPerMillionTokens":1}}}`,
		"zero cached price":          `{"models":{"demo":{"inputMicrosPerMillionTokens":1,"cachedInputMicrosPerMillionTokens":0,"outputMicrosPerMillionTokens":1}}}`,
		"zero output price":          `{"models":{"demo":{"inputMicrosPerMillionTokens":1,"cachedInputMicrosPerMillionTokens":1,"outputMicrosPerMillionTokens":0}}}`,
		"negative short cache write": `{"models":{"demo":{"inputMicrosPerMillionTokens":1,"cachedInputMicrosPerMillionTokens":1,"outputMicrosPerMillionTokens":1,"cacheWrite5mMicrosPerMillionTokens":-1}}}`,
		"negative long cache write":  `{"models":{"demo":{"inputMicrosPerMillionTokens":1,"cachedInputMicrosPerMillionTokens":1,"outputMicrosPerMillionTokens":1,"cacheWrite1hMicrosPerMillionTokens":-1}}}`,
		"multiple documents":         `{"models":{"demo":{"inputMicrosPerMillionTokens":1,"cachedInputMicrosPerMillionTokens":1,"outputMicrosPerMillionTokens":1}}} {}`,
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := modelgateway.LoadPricingTable(strings.NewReader(input)); err == nil {
				t.Fatal("expected invalid pricing configuration to fail closed")
			}
		})
	}
}

func TestLoadPricingTableAcceptsOptionalCacheWriteRates(t *testing.T) {
	pricing, err := modelgateway.LoadPricingTable(strings.NewReader(`{"models":{"claude-test":{
		"inputMicrosPerMillionTokens":1,"cachedInputMicrosPerMillionTokens":1,"outputMicrosPerMillionTokens":1,
		"cacheWrite5mMicrosPerMillionTokens":2,"cacheWrite1hMicrosPerMillionTokens":3
	}}}`))
	if err != nil {
		t.Fatal(err)
	}
	rates := pricing.Models["claude-test"]
	fiveMinutes, _ := rates.Rate(price.CacheWrite5m)
	oneHour, _ := rates.Rate(price.CacheWrite1h)
	if fiveMinutes != 2 || oneHour != 3 {
		t.Fatalf("cache write rates = %d and %d", fiveMinutes, oneHour)
	}
}

func TestPricingTableFailsClosedForUnknownModel(t *testing.T) {
	_, err := (modelgateway.PricingTable{}).Cost("unpriced", 1, 0, 1)
	if err == nil {
		t.Fatal("expected missing administrator pricing error")
	}
}

// A stock harness example whose model has no installed price row would be
// refused under any cost-capped policy, so every example model must be priced.
func TestInstalledPricingCoversStockHarnessExampleModels(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	raw, err := os.ReadFile(filepath.Join(root, "config", "manager", "model-pricing.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var configMap struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(raw, &configMap); err != nil {
		t.Fatal(err)
	}
	table, err := modelgateway.LoadPricingTable(strings.NewReader(configMap.Data["pricing.json"]))
	if err != nil {
		t.Fatal(err)
	}
	examples, err := filepath.Glob(filepath.Join(root, "examples", "harnesses", "agentruntime-*.yaml"))
	if err != nil || len(examples) == 0 {
		t.Fatalf("no stock harness examples found: %v", err)
	}
	modelValue := regexp.MustCompile(`(?m)- name: SPROOZI_MODEL\s+value: (\S+)`)
	for _, example := range examples {
		data, err := os.ReadFile(example)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range modelValue.FindAllStringSubmatch(string(data), -1) {
			if _, err := table.Cost(match[1], 1, 0, 1); err != nil {
				t.Errorf("%s: model %s has no installed price row: %v", filepath.Base(example), match[1], err)
			}
		}
	}
	sonnet := table.Models["claude-sonnet-5-5"]
	for category, want := range map[price.Category]int64{price.Input: 2_000_000, price.Output: 10_000_000,
		price.CachedInput: 100_000, price.CacheWrite5m: 2_500_000, price.CacheWrite1h: 4_000_000} {
		if got, _ := sonnet.Rate(category); got != want {
			t.Errorf("Claude Sonnet 5.5 list price %s rate = %d, want %d", category, got, want)
		}
	}
}
