package agentcore

import (
	"encoding/json"
	"errors"
)

// OpenRouterMaxPriceKey is a run-level routing limit independent of the
// optional model controls. It also names the OpenRouter provider capability.
const OpenRouterMaxPriceKey = "openrouter_max_price"

// OpenRouterMaxPrice accepts only nonnegative USD per million prompt and
// completion tokens. Reject partial limits instead of sending uncapped calls.
func OpenRouterMaxPrice(metadata map[string]any) (map[string]float64, error) {
	raw, ok := metadata[OpenRouterMaxPriceKey]
	if !ok {
		return nil, nil
	}
	data, err := json.Marshal(raw)
	var limits map[string]*float64
	if err != nil || json.Unmarshal(data, &limits) != nil || len(limits) != 2 ||
		limits["prompt"] == nil || limits["completion"] == nil || *limits["prompt"] < 0 || *limits["completion"] < 0 {
		return nil, errors.New("openrouter_max_price requires nonnegative numeric prompt and completion limits")
	}
	return map[string]float64{"prompt": *limits["prompt"], "completion": *limits["completion"]}, nil
}
