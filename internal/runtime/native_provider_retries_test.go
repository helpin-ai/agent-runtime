package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/helpin-ai/agent-runtime/internal/agentcore"
	"github.com/helpin-ai/agent-runtime/internal/mcp"
	"github.com/helpin-ai/agent-runtime/internal/store"
	"github.com/helpin-ai/agent-runtime/internal/tools"
)

type retryTestProvider struct {
	invalid, valid, temporary atomic.Int32
}

func (*retryTestProvider) ListTools(context.Context) ([]mcp.Tool, error) {
	return []mcp.Tool{{Name: "lookup", InputSchema: json.RawMessage(`{"type":"object"}`)}}, nil
}

func (p *retryTestProvider) CallTool(_ context.Context, _ string, input json.RawMessage, _ tools.CommandExecutionContext) (*mcp.CallResult, error) {
	switch {
	case strings.Contains(string(input), "invalid"):
		p.invalid.Add(1)
		return &mcp.CallResult{
			IsError:           true,
			StructuredContent: json.RawMessage(`{"error_code":"invalid_tool_arguments"}`),
			Content:           []mcp.ContentItem{{Type: "text", Text: "Pass a valid reference."}},
		}, nil
	case strings.Contains(string(input), "temporary"):
		if p.temporary.Add(1) == 1 {
			return &mcp.CallResult{IsError: true, Content: []mcp.ContentItem{{Type: "text", Text: "Service unavailable."}}}, nil
		}
	default:
		p.valid.Add(1)
	}
	return &mcp.CallResult{StructuredContent: json.RawMessage(`{"found":true}`)}, nil
}

func TestNativeProviderSkipsOnlyUnchangedInvalidArguments(t *testing.T) {
	registry := tools.NewRegistry()
	provider := new(retryTestProvider)
	if _, err := mcp.RegisterProviderTools(context.Background(), registry, provider, ""); err != nil {
		t.Fatal(err)
	}
	invalid := `{"ref":"invalid","page":9007199254740992}`
	reordered := `{ "page":9007199254740992, "ref":"invalid" }`
	for i, runID := range []string{"first", "second"} {
		model := &fakeNativeModel{}
		for _, round := range [][]string{
			{invalid, reordered},
			{`{"ref":"valid"}`},
			{reordered, `{"ref":"invalid","page":9007199254740993}`},
			{`{"ref":"temporary"}`}, {`{"ref":"temporary"}`},
		} {
			var blocks []NativeBlock
			for _, input := range round {
				blocks = append(blocks, NativeBlock{
					Type: nativeBlockTypeToolCall, ToolName: "lookup",
					ToolCallID: fmt.Sprintf("call-%d-%d", len(model.responses), len(blocks)),
					Input:      json.RawMessage(input),
				})
			}
			model.responses = append(model.responses, NativeModelResponse{Message: NativeMessage{Role: "assistant", Blocks: blocks}})
		}
		model.responses = append(model.responses, NativeModelResponse{Message: NativeMessage{Role: "assistant", Content: "done"}})
		run := &agentcore.AgentRun{
			ID: runID, AppID: "test", RuntimeKind: agentcore.RuntimeNativeSDK,
			Target: agentcore.TargetRef{Type: "ticket", ID: "example"},
			Input:  agentcore.RunInput{Instructions: "inspect"},
		}
		adapter := NewNativeAdapterWithConfig(NativeConfig{ModelFactory: fakeNativeFactory{model: model}})
		result, err := adapter.Execute(&ExecutionContext{
			Context: context.Background(), AppID: run.AppID, Run: run, Store: store.NewMemory(),
			Agent: &agentcore.Agent{Name: "Native", RuntimeKind: agentcore.RuntimeNativeSDK, AllowedTools: []string{"lookup"}},
			Tools: registry, AllowedTools: map[string]bool{"lookup": true},
		})
		if err != nil || result == nil || result.AssistantMessage != "done" {
			t.Fatalf("run %s: %v, %v", runID, result, err)
		}
		if n := int32(i + 1); provider.invalid.Load() != 2*n || provider.valid.Load() != n || provider.temporary.Load() != 2*n {
			t.Fatalf("unexpected dispatch counts after %s: invalid=%d valid=%d temporary=%d", runID, provider.invalid.Load(), provider.valid.Load(), provider.temporary.Load())
		}
		skipped := 0
		for _, msg := range model.requests[len(model.requests)-1].Messages {
			for _, block := range msg.Blocks {
				if strings.Contains(block.Output, "Skipped an unchanged call") && strings.Contains(block.Output, "Pass a valid reference.") {
					skipped++
				}
			}
		}
		if skipped != 2 {
			t.Fatalf("expected two model-visible corrections, got %d", skipped)
		}
	}
}
