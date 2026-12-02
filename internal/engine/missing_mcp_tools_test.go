package engine

import (
	"context"
	"reflect"
	"testing"

	"github.com/helpin-ai/agent-runtime/internal/agentcore"
	"github.com/helpin-ai/agent-runtime/internal/mcp"
)

func TestEmitMissingMCPToolsGroupsByServer(t *testing.T) {
	events := &recordingEngineEventSink{}
	eng := New(Config{EventSink: events})
	run := &agentcore.AgentRun{ID: "run", AppID: "app"}

	eng.emitMissingMCPTools(context.Background(), run, &mcp.AuthenticationState{})
	if got := events.snapshot(); len(got) != 0 {
		t.Fatalf("no missing tools must emit nothing, got %#v", got)
	}

	eng.emitMissingMCPTools(context.Background(), run, &mcp.AuthenticationState{MissingTools: []mcp.MissingTool{
		{ServerID: "s1", ServerName: "cs_logs", Tool: "get_post_logs"},
		{ServerID: "s2", ServerName: "github", Tool: "get_issue"},
		{ServerID: "s1", ServerName: "cs_logs", Tool: "summarize_post_logs"},
	}})
	got := events.snapshot()
	if len(got) != 1 || got[0].Type != "mcp.tools_unavailable" || got[0].RunID != "run" {
		t.Fatalf("events = %#v", got)
	}
	want := []map[string]interface{}{
		{"server_id": "s1", "server_name": "cs_logs", "tools": []string{"get_post_logs", "summarize_post_logs"}},
		{"server_id": "s2", "server_name": "github", "tools": []string{"get_issue"}},
	}
	if !reflect.DeepEqual(got[0].Data["servers"], want) {
		t.Fatalf("servers = %#v", got[0].Data["servers"])
	}
}
