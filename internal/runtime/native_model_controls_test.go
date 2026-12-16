package runtime

import (
	"encoding/json"
	"slices"
	"testing"

	sdk "github.com/helpin-ai/agent-runtime-go"
	"github.com/helpin-ai/agent-runtime/internal/agentcore"
)

func TestRunControlsReplaceLegacyEvenWhenEmpty(t *testing.T) {
	legacy := json.RawMessage(`{"reasoning_effort":"high","service_tier":"fast","max_tool_steps":42,"native_context":{"enabled":true},"openrouter":{"provider":{"quantizations":["fp8"]}}}`)
	exec := &ExecutionContext{Agent: &agentcore.Agent{ExecutionConfig: legacy}, Run: &agentcore.AgentRun{}}
	effort, tier, err := nativeModelControls(exec, "openai")
	if err == nil {
		t.Fatal("legacy OpenRouter controls on openai must be rejected")
	}
	exec.Run.Input.Model = &sdk.RunModel{Provider: "openai", Model: "custom", Controls: &sdk.ModelControls{}}
	effort, tier, err = nativeModelControls(exec, "openai")
	fields, fieldsErr := openRouterExtraFields(exec)
	if err != nil || effort != nil || tier != nil || fieldsErr != nil || fields != nil {
		t.Fatalf("empty override inherited controls: %v %v %v", effort, tier, err)
	}
	if string(exec.Agent.ExecutionConfig) != string(legacy) {
		t.Fatal("model override modified agent execution settings")
	}
	low := "low"
	exec.Run.Input.Model.Controls = &sdk.ModelControls{ReasoningEffort: &low}
	effort, tier, err = nativeModelControls(exec, "openai")
	if err != nil || effort == nil || string(effort.Effort) != "low" || tier != nil {
		t.Fatalf("explicit controls=%v %v %v", effort, tier, err)
	}
}

func TestChatGPTDoesNotAdvertiseLosslessReplay(t *testing.T) {
	found := false
	for _, provider := range NativeProviderCapabilities() {
		if provider.Name == "openai_chatgpt" {
			found = true
			if provider.LosslessResponseReplay {
				t.Fatal("ChatGPT inherited OpenAI response replay")
			}
		}
	}
	if !found {
		t.Fatal("ChatGPT capability missing")
	}
}

func TestOpenRouterPriceLimitSurvivesEmptyControls(t *testing.T) {
	advertised := false
	for _, provider := range NativeProviderCapabilities() {
		if slices.Contains(provider.Controls, agentcore.OpenRouterMaxPriceKey) {
			if provider.Name != "openrouter" {
				t.Fatalf("unexpected price control on %s", provider.Name)
			}
			advertised = true
		}
	}
	if !advertised {
		t.Fatal("OpenRouter price capability missing")
	}
	x := contextTestExec(t)
	x.Agent.ExecutionConfig = json.RawMessage(`{"openrouter":{"provider":{"quantizations":["fp8"]}}}`)
	x.Run.Input.Model = &sdk.RunModel{Provider: "openrouter_responses", Model: "test", Controls: &sdk.ModelControls{}}
	x.Run.Input.Metadata = map[string]any{agentcore.OpenRouterMaxPriceKey: map[string]any{"prompt": 0.5, "completion": 2}}
	fields, err := openRouterExtraFields(x)
	if err != nil {
		t.Fatal(err)
	}
	provider, _ := fields["provider"].(map[string]any)
	price, _ := provider["max_price"].(map[string]float64)
	if len(provider) != 1 || price["prompt"] != 0.5 || price["completion"] != 2 {
		t.Fatalf("unexpected provider options: %v", provider)
	}
	x.Run.Input.Metadata[agentcore.OpenRouterMaxPriceKey] = map[string]any{"prompt": 1}
	if _, err := openRouterExtraFields(x); err == nil {
		t.Fatal("incomplete persisted price must fail closed")
	}
}
