package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	protocol "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/helpin-ai/agent-runtime/internal/agentcore"
	"github.com/helpin-ai/agent-runtime/internal/host"
	"github.com/helpin-ai/agent-runtime/internal/mcp"
	"github.com/helpin-ai/agent-runtime/internal/runtime"
	"github.com/helpin-ai/agent-runtime/internal/store"
	"github.com/helpin-ai/agent-runtime/internal/tools"
)

func TestOptionalMCPStartup(t *testing.T) {
	ctx := context.Background()
	remote := protocol.NewServer(&protocol.Implementation{Name: "fixture", Version: "1"}, nil)
	remote.AddTool(&protocol.Tool{Name: "read", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *protocol.CallToolRequest) (*protocol.CallToolResult, error) {
		return &protocol.CallToolResult{Content: []protocol.Content{&protocol.TextContent{Text: "ok"}}}, nil
	})
	handler := protocol.NewStreamableHTTPHandler(func(*http.Request) *protocol.Server { return remote }, &protocol.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	good := httptest.NewServer(handler)
	defer good.Close()
	for _, tc := range []struct {
		name        string
		policy      any
		failList    bool
		wantFailure bool
	}{
		{"optional connection", []any{"logs", "repo"}, false, false},
		{"optional discovery", []string{"logs", "repo"}, true, false},
		{"required by default", nil, false, true},
		{"other server optional", []string{"repo"}, false, true},
		{"malformed policy", []any{"logs", true}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var listed atomic.Bool
			broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.failList {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						return
					}
					if bytes.Contains(body, []byte("tools/list")) {
						listed.Store(true)
						http.Error(w, "private details", http.StatusUnauthorized)
						return
					}
					r.Body = io.NopCloser(bytes.NewReader(body))
					handler.ServeHTTP(w, r)
					return
				}
				http.Error(w, "private details", http.StatusForbidden)
			}))
			defer broken.Close()
			mem := store.NewMemory()
			agent := &agentcore.Agent{
				ID: "agent", AppID: "app", Name: "Agent", RuntimeKind: agentcore.RuntimeNativeSDK,
				AllowedTargets: []string{"workspace"}, AllowedTools: []string{"mcp__logs__read", "list_commits"},
			}
			if err := mem.CreateAgent(ctx, agent); err != nil {
				t.Fatal(err)
			}
			cfg := mcp.RunConfig{AllowedHosts: []string{"*"}, AllowHTTP: true, AllowPrivateNetwork: true}
			var req []mcp.RunServerRequest
			for _, s := range []struct{ name, url string }{{"repo", good.URL}, {"logs", broken.URL}} {
				req = append(req, mcp.RunServerRequest{
					ServerID: s.name, ServerName: s.name, Transport: agentcore.MCPTransportStreamableHTTP,
					URL: s.url, Tools: []mcp.RunTool{{Name: "read", Access: agentcore.MCPToolAccessRead}},
				})
			}
			events := &recordingEngineEventSink{}
			adapter := &completionPolicyTestAdapter{onCall: func(_ int, ec *runtime.ExecutionContext) (*runtime.Result, error) {
				if ec.AllowedTools["mcp__logs__read"] || !ec.AllowedTools["list_commits"] || !ec.AllowedTools["mcp__repo__read"] || !reflect.DeepEqual(ec.UnavailableMCPServers, []string{"logs"}) {
					t.Fatalf("tools %v, unavailable %v", ec.AllowedTools, ec.UnavailableMCPServers)
				}
				gateway := mcp.NewGatewayWithAllowed(mem, ec.Tools, ec.AllowedTools)
				result, err := gateway.CallTool(ctx, ec.Run.AppID, ec.Run.ID, mcp.ToolCallRequest{
					ToolName: "mcp__repo__read", Input: json.RawMessage("{}"),
				})
				if err != nil || result == nil || result.IsError || len(result.Content) == 0 || result.Content[0].Text != `{"text":"ok"}` {
					t.Fatalf("healthy server: %#v %v", result, err)
				}
				return &runtime.Result{AssistantMessage: "Done"}, nil
			}}
			eng := New(Config{
				Store: mem, Tools: tools.NewRegistry(), Targets: host.NewStaticContextProvider(),
				RunMCP: cfg, EventSink: events, Runtimes: runtime.NewRegistry(adapter), ManualLightweightExecution: true,
			})
			run, err := eng.StartRun(ctx, StartRunRequest{
				AppID: agent.AppID, AgentID: agent.ID, ExecutionMode: ExecutionModeLightweight,
				Target: agentcore.TargetRef{Type: "workspace", ID: "ws"}, Instructions: "List merged PRs",
				AllowedTools: agent.AllowedTools, MCPServers: req, Metadata: map[string]any{"optional_mcp_server_ids": tc.policy},
			})
			if err != nil {
				t.Fatal(err)
			}
			if !tc.wantFailure {
				gateway, closeGateway, err := eng.RunToolGateway(ctx, run.AppID, run.ID)
				if err != nil || gateway == nil {
					t.Fatalf("gateway startup: %v", err)
				}
				closeGateway()
			}
			_, err = eng.ExecuteRunOnce(ctx, run.AppID, run.ID)
			if tc.failList && !listed.Load() {
				t.Fatal("expected tool discovery to be attempted")
			}
			saved, lookupErr := mem.GetRun(ctx, run.AppID, run.ID)
			if lookupErr != nil {
				t.Fatal(lookupErr)
			}
			if tc.wantFailure {
				if err == nil || !strings.Contains(err.Error(), "Forbidden") || saved.Status != agentcore.RunStatusFailed || adapter.calls != 0 {
					t.Fatalf("required server: status %s calls %d error %v", saved.Status, adapter.calls, err)
				}
				return
			}
			if err != nil || saved.Status != agentcore.RunStatusCompleted || adapter.calls != 1 {
				t.Fatalf("optional server: status %s calls %d error %v", saved.Status, adapter.calls, err)
			}
			event := waitForEventType(t, events, "mcp.tools_unavailable")
			want := []map[string]any{{"server_id": "logs", "server_name": "logs", "tools": []string{"read"}, "reason": "server_unavailable"}}
			if !reflect.DeepEqual(event.Data["servers"], want) {
				t.Fatalf("unexpected warning: %#v", event.Data)
			}
		})
	}
}
