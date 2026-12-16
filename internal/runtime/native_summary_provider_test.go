package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	sdk "github.com/helpin-ai/agent-runtime-go"
	"github.com/helpin-ai/agent-runtime/internal/agentcore"
	"github.com/helpin-ai/agent-runtime/internal/tools"
)

// Exercise the actual Eino serializers and response metadata, without paid calls.
func TestNativeSummaryProviderWireContract(t *testing.T) {
	for _, provider := range []string{"anthropic", "openai", "openrouter"} {
		t.Run(provider, func(t *testing.T) {
			var requests []map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				requests = append(requests, body)
				if body["stream"] == true {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(`event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"test","output":[],"usage":{"input_tokens":31,"output_tokens":7,"total_tokens":38}}}

`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if provider == "anthropic" {
					_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"test","content":[{"type":"text","text":"summary"}],"stop_reason":"end_turn","usage":{"input_tokens":31,"output_tokens":7}}`))
				} else {
					_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"test","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"summary","annotations":[]}]}],"usage":{"input_tokens":31,"output_tokens":7,"total_tokens":38}}`))
				}
			}))
			defer server.Close()
			x := contextTestExec(t)
			x.Agent.Provider = provider
			x.Agent.Model = "test"
			if provider == "openrouter" {
				x.Run.Input.Model = &sdk.RunModel{Provider: "openrouter", Model: "test/model:nitro", Controls: &sdk.ModelControls{
					OpenRouter: &sdk.OpenRouterModelControls{Provider: &sdk.OpenRouterProviderPreferences{Quantizations: []string{"fp8"}}},
				}}
				x.Run.Input.Metadata = map[string]any{agentcore.OpenRouterMaxPriceKey: map[string]any{"prompt": 0.5, "completion": 2.0}}
			}
			factory := EinoProviderFactory{AnthropicAPIKey: "test", OpenAIAPIKey: "test", OpenRouterAPIKey: "test", AnthropicBaseURL: server.URL, OpenAIBaseURL: server.URL, OpenRouterBaseURL: server.URL}
			definitions := []tools.Definition{{Name: "write_probe", Description: "write", Mutating: true, InputSchema: map[string]any{"type": "object", "properties": map[string]any{}}}}
			model, err := factory.ResolveNativeModel(context.Background(), x, definitions)
			if err != nil {
				t.Fatal(err)
			}
			response, err := model.(NativeSummaryModel).Summarize(context.Background(), "Summarize historical work", 500)
			if err != nil || response.Incomplete || response.Usage.InputTokens != 31 || response.Usage.OutputTokens != 7 {
				t.Fatalf("summary response: %+v %v", response, err)
			}
			if len(requests) != 1 {
				t.Fatalf("requests: %d", len(requests))
			}
			body := requests[0]
			if wireTools, ok := body["tools"].([]any); ok && len(wireTools) > 0 {
				t.Fatalf("tools exposed to summarizer: %v", wireTools)
			}
			maxKey := "max_output_tokens"
			if provider == "anthropic" {
				maxKey = "max_tokens"
			}
			if body[maxKey] != float64(500) {
				t.Fatalf("summary output not bounded: %v", body[maxKey])
			}
			if _, err := model.Generate(context.Background(), NativeModelRequest{Messages: []NativeMessage{{Role: "user", Content: "continue"}}, Tools: definitions}); err != nil {
				t.Fatal(err)
			}
			if len(requests) != 2 {
				t.Fatal("missing normal request")
			}
			if provider == "openrouter" {
				stream, err := model.(NativeStreamingModel).Stream(context.Background(), NativeModelRequest{Messages: []NativeMessage{{Role: "user", Content: "stream"}}, Tools: definitions})
				if err != nil {
					t.Fatal(err)
				}
				stream.Close()
				if len(requests) != 3 || requests[2]["stream"] != true {
					t.Fatal("missing OpenRouter streaming request")
				}
				for _, request := range requests {
					options, _ := request["provider"].(map[string]any)
					price, _ := options["max_price"].(map[string]any)
					quants, _ := options["quantizations"].([]any)
					if request["model"] != "test/model:nitro" || price["prompt"] != 0.5 || price["completion"] != 2.0 || len(quants) != 1 || quants[0] != "fp8" {
						t.Fatalf("OpenRouter request lost routing constraints: %v", request)
					}
				}
			}
			wireTools, _ := requests[1]["tools"].([]any)
			if len(wireTools) != 1 {
				t.Fatalf("summary removed normal agent tools: %v", requests[1])
			}
		})
	}
}
