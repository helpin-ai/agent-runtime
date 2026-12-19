package mcp

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	protocol "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/helpin-ai/agent-runtime/internal/agentcore"
	"github.com/helpin-ai/agent-runtime/internal/store"
	"github.com/helpin-ai/agent-runtime/internal/tools"
)

func TestRunConfigFromEnvAllowedHosts(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		want  []string
	}{
		{name: "unset or empty", want: []string{"*"}},
		{name: "blank", value: " \t", want: []string{"*"}},
		{name: "wildcard", value: "*", want: []string{"*"}},
		{name: "explicit hosts", value: " MCP.Example.COM, *.Example.ORG, ", want: []string{"mcp.example.com", "*.example.org"}},
		{name: "empty entries", value: ", ,"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := RunConfigFromEnv(func(key string) string {
				if key == "AGENT_RUNTIME_MCP_ALLOWED_HOSTS" {
					return test.value
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cfg.AllowedHosts, test.want) {
				t.Fatalf("allowed hosts = %v, want %v", cfg.AllowedHosts, test.want)
			}
		})
	}
}

func TestValidateRunServerURLAllowedHosts(t *testing.T) {
	for _, test := range []struct {
		name    string
		allowed []string
		url     string
		wantErr bool
	}{
		{name: "empty denies", url: "https://mcp.example.com", wantErr: true},
		{name: "blank denies", allowed: []string{""}, url: "https://mcp.example.com", wantErr: true},
		{name: "wildcard", allowed: []string{"*"}, url: "https://any.example.com"},
		{name: "wildcard in list", allowed: []string{"mcp.example.org", " * "}, url: "https://any.example.com"},
		{name: "exact normalized", allowed: []string{" MCP.EXAMPLE.COM. "}, url: "https://mcp.example.com."},
		{name: "exact denies others", allowed: []string{"mcp.example.com"}, url: "https://other.example.com", wantErr: true},
		{name: "subdomain wildcard", allowed: []string{"*.example.com"}, url: "https://nested.mcp.example.com"},
		{name: "subdomain excludes apex", allowed: []string{"*.example.com"}, url: "https://example.com", wantErr: true},
		{name: "subdomain boundary", allowed: []string{"*.example.com"}, url: "https://badexample.com", wantErr: true},
		{name: "wildcard still requires https", allowed: []string{"*"}, url: "http://example.com", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := validateRunServerURL(test.url, RunConfig{AllowedHosts: test.allowed})
			if (err != nil) != test.wantErr {
				t.Fatalf("validateRunServerURL() error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}

func TestWildcardRunMCPStillBlocksPrivateNetwork(t *testing.T) {
	cfg, err := RunConfigFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	client := safeRunHTTPClient("https://127.0.0.1/mcp", nil, cfg)
	defer client.CloseIdleConnections()
	resp, err := client.Get("https://127.0.0.1/mcp")
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "private or local addresses") {
		t.Fatalf("error = %v, want private-network rejection", err)
	}
}

func TestPrepareStoredServersEncryptsCredential(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	expires := time.Now().Add(time.Hour).UTC()
	servers, err := PrepareStoredServers("app-1", "run-1", []RunServerRequest{{
		ServerID: "workspace-server-1", ServerName: "github", Transport: agentcore.MCPTransportStreamableHTTP,
		URL: "https://mcp.example.com/mcp", Tools: []RunTool{{Name: "get_issue", Access: agentcore.MCPToolAccessRead}},
		Skills:     []agentcore.SkillRef{{Key: "github_triage"}},
		Credential: &RunCredential{Type: CredentialBearerToken, AccessToken: "super-secret-token", ExpiresAt: &expires},
	}}, RunConfig{AllowedHosts: []string{"*"}, CredentialKey: key})
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 1 || len(servers[0].EncryptedCredential) == 0 {
		t.Fatalf("expected one encrypted server, got %#v", servers)
	}
	if len(servers[0].Skills) != 1 || servers[0].Skills[0].Key != "github_triage" {
		t.Fatalf("connector skills were not persisted: %#v", servers[0].Skills)
	}
	if strings.Contains(string(servers[0].EncryptedCredential), "super-secret-token") {
		t.Fatal("encrypted credential contains plaintext token")
	}
	credential, err := decryptCredential(key, servers[0])
	if err != nil {
		t.Fatal(err)
	}
	if credential.AccessToken != "super-secret-token" {
		t.Fatalf("access token = %q", credential.AccessToken)
	}
}

func TestPrepareStoredServersRejectsUnsafeOrAmbiguousPolicy(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	tests := []struct {
		name string
		req  RunServerRequest
		want string
	}{
		{name: "http", req: RunServerRequest{ServerID: "s", ServerName: "n", Transport: agentcore.MCPTransportStreamableHTTP, URL: "http://example.com/mcp", Tools: []RunTool{{Name: "read", Access: "read"}}}, want: "must use https"},
		{name: "no tools", req: RunServerRequest{ServerID: "s", ServerName: "n", Transport: agentcore.MCPTransportStreamableHTTP, URL: "https://example.com/mcp"}, want: "at least one"},
		{name: "unknown access", req: RunServerRequest{ServerID: "s", ServerName: "n", Transport: agentcore.MCPTransportStreamableHTTP, URL: "https://example.com/mcp", Tools: []RunTool{{Name: "read", Access: "maybe"}}}, want: "read or write"},
		{name: "reserved header", req: RunServerRequest{ServerID: "s", ServerName: "n", Transport: agentcore.MCPTransportStreamableHTTP, URL: "https://example.com/mcp", Tools: []RunTool{{Name: "read", Access: "read"}}, Credential: &RunCredential{Type: CredentialHeaders, Headers: map[string]string{"Host": "evil"}}}, want: "reserved"},
		{name: "reserved cookie", req: RunServerRequest{ServerID: "s", ServerName: "n", Transport: agentcore.MCPTransportStreamableHTTP, URL: "https://example.com/mcp", Tools: []RunTool{{Name: "read", Access: "read"}}, Credential: &RunCredential{Type: CredentialHeaders, Headers: map[string]string{"Cookie": "session=evil"}}}, want: "reserved"},
		{name: "duplicate canonical header", req: RunServerRequest{ServerID: "s", ServerName: "n", Transport: agentcore.MCPTransportStreamableHTTP, URL: "https://example.com/mcp", Tools: []RunTool{{Name: "read", Access: "read"}}, Credential: &RunCredential{Type: CredentialHeaders, Headers: map[string]string{"x-api-key": "one", "X-Api-Key": "two"}}}, want: "duplicated"},
		{name: "invalid header name", req: RunServerRequest{ServerID: "s", ServerName: "n", Transport: agentcore.MCPTransportStreamableHTTP, URL: "https://example.com/mcp", Tools: []RunTool{{Name: "read", Access: "read"}}, Credential: &RunCredential{Type: CredentialHeaders, Headers: map[string]string{"Bad Header": "secret"}}}, want: "credential headers"},
		{name: "empty skill", req: RunServerRequest{ServerID: "s", ServerName: "n", Transport: agentcore.MCPTransportStreamableHTTP, URL: "https://example.com/mcp", Tools: []RunTool{{Name: "read", Access: "read"}}, Skills: []agentcore.SkillRef{{}}}, want: "requires skill_id or key"},
		{name: "duplicate skill", req: RunServerRequest{ServerID: "s", ServerName: "n", Transport: agentcore.MCPTransportStreamableHTTP, URL: "https://example.com/mcp", Tools: []RunTool{{Name: "read", Access: "read"}}, Skills: []agentcore.SkillRef{{Key: "routing"}, {Key: "routing"}}}, want: "duplicates skill reference"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := PrepareStoredServers("app", "run", []RunServerRequest{test.req}, RunConfig{AllowedHosts: []string{"*"}, CredentialKey: key})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want substring %q", err, test.want)
			}
		})
	}
}

func TestSafeRunHTTPClientDisablesProcessProxy(t *testing.T) {
	client := safeRunHTTPClient("https://mcp.example.com/mcp", nil, RunConfig{})
	bounded, ok := client.Transport.(boundedResponseRoundTripper)
	if !ok {
		t.Fatalf("unexpected outer transport %T", client.Transport)
	}
	withStatus, ok := bounded.base.(authenticationStatusRoundTripper)
	if !ok {
		t.Fatalf("unexpected credential transport %T", bounded.base)
	}
	withHeaders, ok := withStatus.base.(headerRoundTripper)
	if !ok {
		t.Fatalf("unexpected header transport %T", withStatus.base)
	}
	transport, ok := withHeaders.base.(*http.Transport)
	if !ok {
		t.Fatalf("unexpected HTTP transport %T", withHeaders.base)
	}
	if transport.Proxy != nil {
		t.Fatal("run MCP transport must not use a process-level HTTP proxy")
	}
}

func TestPrivateAddressIncludesSharedCarrierSpace(t *testing.T) {
	for _, value := range []string{"127.0.0.1", "10.0.0.1", "169.254.1.1", "100.64.0.1", "224.0.0.1"} {
		if !isPrivateAddress(net.ParseIP(value)) {
			t.Fatalf("expected %s to be rejected as non-public", value)
		}
	}
	if isPrivateAddress(net.ParseIP("8.8.8.8")) {
		t.Fatal("expected public address to remain allowed")
	}
}

func TestPrepareRunToolsOptionalServerChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		expires := time.Now().Add(time.Minute)
		cfg := RunConfig{
			AllowedHosts: []string{"example.org"}, CredentialKey: []byte("0123456789abcdef0123456789abcdef"),
			OptionalServerIDs: map[string]bool{"one": true},
		}
		stored, err := PrepareStoredServers("app", "run", []RunServerRequest{{
			ServerID: "one", ServerName: "logs", Transport: agentcore.MCPTransportStreamableHTTP, URL: "https://example.org/mcp",
			Tools:      []RunTool{{Name: "search", Access: agentcore.MCPToolAccessRead}},
			Credential: &RunCredential{Type: CredentialBearerToken, AccessToken: "fixture", ExpiresAt: &expires},
		}}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		mem := store.NewMemory()
		if err := mem.CreateAgent(ctx, &agentcore.Agent{ID: "agent", AppID: "app", Name: "Agent", RuntimeKind: agentcore.RuntimeNativeSDK}); err != nil {
			t.Fatal(err)
		}
		if err := mem.CreateRunWithMCP(ctx, &agentcore.AgentRun{ID: "run", AppID: "app", AgentID: "agent", Status: agentcore.RunStatusRunning}, stored); err != nil {
			t.Fatal(err)
		}
		check := func(ctx context.Context, cfg RunConfig, want string) {
			t.Helper()
			_, allowed, state, closeTools, err := PrepareRunTools(ctx, mem, tools.NewRegistry(), "app", "run", cfg)
			defer closeTools()
			if want != "" {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("want %q, got %v", want, err)
				}
			} else if err != nil || len(allowed) != 0 || !slices.Equal(state.UnavailableServers(), []string{"logs"}) {
				t.Fatalf("expected skipped connection, got %v, %v, %v", allowed, state.MissingTools, err)
			}
		}
		time.Sleep(2 * time.Minute)
		check(ctx, cfg, "")
		strict := cfg
		strict.OptionalServerIDs = nil
		check(ctx, strict, "requires authentication")
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		check(cancelled, cfg, "canceled")
		denied := cfg
		denied.AllowedHosts = []string{"other.example.org"}
		check(ctx, denied, "URL is no longer allowed")
		cfg.CredentialKey = make([]byte, 32)
		check(ctx, cfg, "decrypt credential")
	})
}

func TestPrepareRunToolsConnectsAndAuditsRemoteTool(t *testing.T) {
	remote := protocol.NewServer(&protocol.Implementation{Name: "test-mcp", Version: "1.0.0"}, nil)
	remote.AddTool(&protocol.Tool{
		Name: "get_issue", Description: "Get an issue",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string"}}, "required": []string{"id"}, "additionalProperties": false},
	}, func(_ context.Context, req *protocol.CallToolRequest) (*protocol.CallToolResult, error) {
		var input map[string]any
		if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
			return nil, err
		}
		return &protocol.CallToolResult{Content: []protocol.Content{&protocol.TextContent{Text: "issue:" + input["id"].(string)}}}, nil
	})
	createCalled := false
	remote.AddTool(&protocol.Tool{
		Name: "create_issue", Description: "Create an issue",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
	}, func(_ context.Context, _ *protocol.CallToolRequest) (*protocol.CallToolResult, error) {
		createCalled = true
		return &protocol.CallToolResult{Content: []protocol.Content{&protocol.TextContent{Text: "created"}}}, nil
	})
	handler := protocol.NewStreamableHTTPHandler(func(*http.Request) *protocol.Server { return remote }, &protocol.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer run-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, req)
	}))
	defer server.Close()

	key := []byte("0123456789abcdef0123456789abcdef")
	cfg := RunConfig{AllowedHosts: []string{"*"}, CredentialKey: key, AllowHTTP: true, AllowPrivateNetwork: true, ConnectTimeout: time.Second}
	stored, err := PrepareStoredServers("app", "run", []RunServerRequest{{
		ServerID: "mcp-1", ServerName: "github", Transport: agentcore.MCPTransportStreamableHTTP, URL: server.URL,
		Tools: []RunTool{
			{Name: "get_issue", Access: agentcore.MCPToolAccessRead},
			{Name: "create_issue", Access: agentcore.MCPToolAccessWrite},
		},
		Credential: &RunCredential{Type: CredentialBearerToken, AccessToken: "run-token"},
	}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	memory := store.NewMemory()
	agent := &agentcore.Agent{ID: "agent", AppID: "app", Name: "Agent", RuntimeKind: agentcore.RuntimeNativeSDK, ApprovalMode: agentcore.ApprovalModeMutatingTools}
	if err := memory.CreateAgent(context.Background(), agent); err != nil {
		t.Fatal(err)
	}
	run := &agentcore.AgentRun{ID: "run", AppID: "app", AgentID: agent.ID, Target: agentcore.TargetRef{Type: "workspace", ID: "ws"}, Status: agentcore.RunStatusRunning}
	if err := memory.CreateRunWithMCP(context.Background(), run, stored); err != nil {
		t.Fatal(err)
	}
	registry, allowed, _, closeTools, err := PrepareRunTools(context.Background(), memory, tools.NewRegistry(), "app", "run", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTools()
	alias := "mcp__github__get_issue"
	if !allowed[alias] {
		t.Fatalf("allowed = %#v", allowed)
	}
	result, err := NewGatewayWithAllowed(memory, registry, allowed).CallTool(context.Background(), "app", "run", ToolCallRequest{ToolName: alias, Input: json.RawMessage(`{"id":"42"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError || len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, "issue:42") {
		t.Fatalf("result = %#v", result)
	}
	calls, err := memory.ListToolCalls(context.Background(), "app", "run")
	if err != nil || len(calls) != 1 || calls[0].ToolName != alias {
		t.Fatalf("calls = %#v, err = %v", calls, err)
	}
	writeAlias := "mcp__github__create_issue"
	approval, err := NewGatewayWithAllowed(memory, registry, allowed).CallTool(context.Background(), "app", "run", ToolCallRequest{ToolName: writeAlias, Input: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !approval.ApprovalRequired || createCalled {
		t.Fatalf("expected approval before remote mutation, result=%#v called=%v", approval, createCalled)
	}
}

func TestPrepareRunToolsRecordsUnauthorizedDuringToolCall(t *testing.T) {
	remote := protocol.NewServer(&protocol.Implementation{Name: "test-mcp", Version: "1.0.0"}, nil)
	remote.AddTool(&protocol.Tool{Name: "read", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, _ *protocol.CallToolRequest) (*protocol.CallToolResult, error) {
		return &protocol.CallToolResult{Content: []protocol.Content{&protocol.TextContent{Text: "ok"}}}, nil
	})
	handler := protocol.NewStreamableHTTPHandler(func(*http.Request) *protocol.Server { return remote }, &protocol.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	var authorized atomic.Bool
	authorized.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !authorized.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, req)
	}))
	defer server.Close()

	key := []byte("0123456789abcdef0123456789abcdef")
	cfg := RunConfig{AllowedHosts: []string{"*"}, CredentialKey: key, AllowHTTP: true, AllowPrivateNetwork: true, ConnectTimeout: time.Second}
	stored, err := PrepareStoredServers("app", "run-auth", []RunServerRequest{{
		ServerID: "mcp-1", ServerName: "customer_io", Transport: agentcore.MCPTransportStreamableHTTP,
		URL: server.URL, Tools: []RunTool{{Name: "read", Access: agentcore.MCPToolAccessRead}},
		Credential: &RunCredential{Type: CredentialBearerToken, AccessToken: "run-token"},
	}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	memory := store.NewMemory()
	if err := memory.CreateAgent(context.Background(), &agentcore.Agent{ID: "agent", AppID: "app", Name: "Agent", RuntimeKind: agentcore.RuntimeNativeSDK}); err != nil {
		t.Fatal(err)
	}
	if err := memory.CreateRunWithMCP(context.Background(), &agentcore.AgentRun{ID: "run-auth", AppID: "app", AgentID: "agent", Status: agentcore.RunStatusRunning}, stored); err != nil {
		t.Fatal(err)
	}
	registry, allowed, authState, closeTools, err := PrepareRunTools(context.Background(), memory, tools.NewRegistry(), "app", "run-auth", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTools()
	authorized.Store(false)
	result, err := NewGatewayWithAllowed(memory, registry, allowed).CallTool(context.Background(), "app", "run-auth", ToolCallRequest{ToolName: "mcp__customer_io__read", Input: json.RawMessage(`{}`)})
	if err != nil || result == nil || !result.IsError {
		t.Fatalf("expected model-visible unauthorized tool error, result=%#v err=%v", result, err)
	}
	failure := authState.Failure()
	if failure == nil || failure.ServerID != "mcp-1" || failure.Reason != "unauthorized" {
		t.Fatalf("authentication failure = %#v", failure)
	}
}

func TestPrepareRunToolsSkipsAuthorizedToolMissingFromServer(t *testing.T) {
	remote := protocol.NewServer(&protocol.Implementation{Name: "test-mcp", Version: "1.0.0"}, nil)
	remote.AddTool(&protocol.Tool{Name: "search_logs", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, _ *protocol.CallToolRequest) (*protocol.CallToolResult, error) {
		return &protocol.CallToolResult{Content: []protocol.Content{&protocol.TextContent{Text: "ok"}}}, nil
	})
	handler := protocol.NewStreamableHTTPHandler(func(*http.Request) *protocol.Server { return remote }, &protocol.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	server := httptest.NewServer(handler)
	defer server.Close()

	key := []byte("0123456789abcdef0123456789abcdef")
	cfg := RunConfig{AllowedHosts: []string{"*"}, CredentialKey: key, AllowHTTP: true, AllowPrivateNetwork: true, ConnectTimeout: time.Second}
	stored, err := PrepareStoredServers("app", "run-missing", []RunServerRequest{{
		ServerID: "mcp-1", ServerName: "cs_logs", Transport: agentcore.MCPTransportStreamableHTTP, URL: server.URL,
		Tools: []RunTool{
			{Name: "get_post_logs", Access: agentcore.MCPToolAccessRead},
			{Name: "search_logs", Access: agentcore.MCPToolAccessRead},
		},
		Credential: &RunCredential{Type: CredentialBearerToken, AccessToken: "run-token"},
	}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	memory := store.NewMemory()
	if err := memory.CreateAgent(context.Background(), &agentcore.Agent{ID: "agent", AppID: "app", Name: "Agent", RuntimeKind: agentcore.RuntimeNativeSDK}); err != nil {
		t.Fatal(err)
	}
	if err := memory.CreateRunWithMCP(context.Background(), &agentcore.AgentRun{ID: "run-missing", AppID: "app", AgentID: "agent", Status: agentcore.RunStatusRunning}, stored); err != nil {
		t.Fatal(err)
	}
	registry, allowed, state, closeTools, err := PrepareRunTools(context.Background(), memory, tools.NewRegistry(), "app", "run-missing", cfg)
	if err != nil {
		t.Fatalf("missing authorized tool must not fail the run: %v", err)
	}
	defer closeTools()
	if !allowed["mcp__cs_logs__search_logs"] || allowed["mcp__cs_logs__get_post_logs"] {
		t.Fatalf("allowed = %#v", allowed)
	}
	if _, ok := registry.Definition("mcp__cs_logs__get_post_logs"); ok {
		t.Fatal("missing tool was registered")
	}
	want := []MissingTool{{ServerID: "mcp-1", ServerName: "cs_logs", Tool: "get_post_logs"}}
	if len(state.MissingTools) != 1 || state.MissingTools[0] != want[0] {
		t.Fatalf("missing tools = %#v, want %#v", state.MissingTools, want)
	}
}
