package model

import (
	"bytes"
	"fmt"
	"net/http"
	"slices"
	"strings"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/endpoints/model/price"
)

func validOpenAIOperation(r *http.Request) bool {
	if r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.RawPath != "" {
		return false
	}
	switch r.URL.Path {
	case modelsPath:
		return r.Method == http.MethodGet
	case responsesPath, chatCompletionsPath:
		return r.Method == http.MethodPost
	default:
		return false
	}
}

// prepareOpenAI checks price availability before cost-capped inference. This
// token-rate table does not price hosted tools or establish a provider spend cap.
func (h *Handler) prepareOpenAI(r *http.Request, body []byte, limits api.EndpointBudget) ([]byte, error) {
	if r.URL.Path == modelsPath || limits.MaxCostMicros == 0 {
		return body, nil
	}
	if !isObject(body) {
		return nil, fmt.Errorf("invalid OpenAI request")
	}
	model := modelField(body)
	if strings.TrimSpace(model) == "" {
		return nil, fmt.Errorf("OpenAI model is required for cost-capped inference")
	}
	if h.Config.Pricing == nil {
		return nil, errPricingUnavailable
	}
	modelPrice, priced := h.Config.Pricing.Models[model]
	if !priced {
		return nil, errPricingUnavailable
	}
	for _, category := range []price.Category{price.Input, price.CachedInput, price.Output} {
		if _, ok := modelPrice.Rate(category); !ok {
			return nil, errPricingUnavailable
		}
	}
	if raw, present := member(body, serviceTierField); present {
		if tier, _ := text(raw); tier != "default" {
			return nil, fmt.Errorf("OpenAI cost-capped inference requires the default service tier")
		}
	}
	// Omission defaults to the project's configured tier upstream. The retained
	// table supplies standard token prices, so select the standard tier explicitly.
	return withServiceTier(body, "default"), nil
}

// withServiceTier states tier in a request that omits service_tier. A
// request that carries the field is returned as it is: the caller has
// checked that it names the same tier.
func withServiceTier(body []byte, tier string) []byte {
	if _, present := member(body, serviceTierField); present {
		return body
	}
	members := bytes.IndexByte(body, '{') + 1
	return slices.Concat(body[:members], []byte(`"`+serviceTierField+`":"`+tier+`",`), body[members:])
}
