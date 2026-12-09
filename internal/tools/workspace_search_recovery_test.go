package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceRecoveryArgumentsAreAdvertised(t *testing.T) {
	registry := NewRegistry()
	search, ok := registry.Definition("repository_search")
	if !ok {
		t.Fatal("repository_search missing")
	}
	props := search.InputSchema.(map[string]any)["properties"].(map[string]any)
	contextLines := props["context_lines"].(map[string]any)
	if contextLines["minimum"] != 0 || contextLines["maximum"] != nil || props["limit"] == nil {
		t.Fatalf("provider would reject recoverable search input: %#v", props)
	}
	read, ok := registry.Definition("read_files")
	if !ok || read.InputSchema.(map[string]any)["properties"].(map[string]any)["repository"] == nil {
		t.Fatal("read_files must advertise the shared repository")
	}
}

func TestRepositorySearchRecoversWithAndWithoutRipgrep(t *testing.T) {
	for _, backend := range []string{"ripgrep", "built-in"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "built-in" {
				t.Setenv("PATH", t.TempDir())
			} else {
				if _, err := exec.LookPath("rg"); err != nil {
					t.Skip("ripgrep unavailable")
				}
				// Exercise installations without a useful built-in Vue type.
				config := filepath.Join(t.TempDir(), "ripgreprc")
				if err := os.WriteFile(config, []byte("--type-clear=vue\n"), 0600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("RIPGREP_CONFIG_PATH", config)
			}
			registry, callCtx := workspaceToolTestRegistry(t)
			writeWorkspaceFixture(t, callCtx, "src/card.vue", "too early\n"+strings.Repeat("before\n", 5)+"needle\n"+strings.Repeat("after\n", 5)+"too late\n")
			writeWorkspaceFixture(t, callCtx, "src/card.txt", "needle outside type\n")
			writeWorkspaceFixture(t, callCtx, "src/other.vue", "needle outside glob\n")
			search := func(input string) map[string]any {
				t.Helper()
				raw, err := registry.Execute(context.Background(), callCtx, "repository_search", json.RawMessage(input))
				var result map[string]any
				if err != nil {
					t.Fatalf("%s: %v", input, err)
				}
				if err := json.Unmarshal(raw, &result); err != nil {
					t.Fatal(err)
				}
				return result
			}
			result := search(`{"query":"needle","glob":"card.*","file_type":"vue","context_lines":30}`)
			if result["count"] != float64(11) || result["applied_context_lines"] != float64(5) || result["requested_context_lines"] != float64(30) {
				t.Fatalf("context limits: %#v", result)
			}
			for _, match := range result["matches"].([]any) {
				line := match.(string)
				if !strings.HasPrefix(line, "src/card.vue") || strings.Contains(line, "too ") {
					t.Fatalf("match outside scope: %q", line)
				}
			}
			if got := search(`{"query":"needle","file_type":"vue","limit":1}`); got["count"] != float64(1) || got["truncated"] != true {
				t.Fatalf("alias: %#v", got)
			}
			if got := search(`{"query":"needle","file_type":"vue","path":"src/card.txt"}`); got["count"] != float64(0) {
				t.Fatalf("explicit file outside Vue filter: %#v", got)
			}
			if got := search(`{"query":"absent","max_results":2,"limit":2,"context_lines":30}`); got["count"] != float64(0) || got["applied_context_lines"] != float64(5) {
				t.Fatalf("empty search: %#v", got)
			}
			if got := search(`{"glob":"**/card.*","file_type":"vue"}`); got["count"] != float64(1) || got["matches"].([]any)[0] != "src/card.vue" {
				t.Fatalf("path search: %#v", got)
			}
			for input, want := range map[string]string{
				`{"query":"needle","max_results":1,"limit":2}`: `"max_results":20`,
				`{"query":"needle","context_lines":-1}`:        "context_lines",
				`{"query":"needle","limit":201}`:               "between 1 and 200",
				`{"query":"needle","limits":2}`:                "unknown field",
			} {
				if _, err := registry.Execute(context.Background(), callCtx, "repository_search", json.RawMessage(input)); err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("%s: want %q, got %v", input, want, err)
				}
			}
		})
	}
}

func TestWorkspaceRecoveryStaysWithinSelectedCheckout(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	extra := t.TempDir()
	writeWorkspaceFixture(t, callCtx, "private-primary.txt", "primary only\n")
	for _, path := range []string{"src/handlers/keep", "src/helpers/keep", "src/another/keep", "src/fourth/keep", "src/.git/keep", "README.md"} {
		path = filepath.Join(extra, path)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("secondary content\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(callCtx.Run.WorkspaceLease.RootPath, filepath.Join(extra, "src", "handler-link")); err != nil {
		t.Fatal(err)
	}
	callCtx.Run.WorkspaceLease.Metadata = map[string]any{
		"repo_alias":            "main",
		"clone_url":             "https://example.invalid/repo",
		"repository_workspaces": map[string]any{"api": map[string]any{"root_path": extra, "repo_full_name": "org/api"}},
	}
	execute := func(tool, input string) (string, error) {
		raw, err := registry.Execute(context.Background(), callCtx, tool, json.RawMessage(input))
		return string(raw), err
	}
	for tool, input := range map[string]string{
		"repository_search": `{"glob":"*.go","path":"src/handler/deep","repository":"api"}`,
		"list_directory":    `{"path":"src/handler/deep","repository":"api"}`,
	} {
		_, err := execute(tool, input)
		if err == nil || !strings.Contains(err.Error(), `Nearest existing directory: "src"`) || !strings.Contains(err.Error(), `Nearby paths: "src/handlers"`) {
			t.Fatalf("%s missing path: %v", tool, err)
		}
		for _, hidden := range []string{extra, "private-primary", ".git", "handler-link", "src/fourth"} {
			if strings.Contains(err.Error(), hidden) {
				t.Fatalf("unexpected suggestion %q in %v", hidden, err)
			}
		}
	}
	for _, path := range []string{"../outside", "src/handler-link/private-primary.txt"} {
		input, _ := json.Marshal(map[string]string{"query": "marker", "repository": "api", "path": path})
		if _, err := execute("repository_search", string(input)); err == nil || strings.Contains(err.Error(), "Nearby paths") {
			t.Fatalf("%s: %v", path, err)
		}
	}
	for _, selector := range []string{"missing", "/"} {
		input, _ := json.Marshal(map[string]string{"path": ".", "repository": selector})
		_, err := execute("list_directory", string(input))
		if err == nil || !strings.Contains(err.Error(), `"api", "main"`) || strings.Contains(err.Error(), "example.invalid") || strings.Contains(err.Error(), extra) {
			t.Fatalf("selector guidance: %v", err)
		}
	}
	for _, input := range []string{
		`{"repository":"api","files":[{"path":"README.md"}]}`,
		`{"repository":"api","files":[{"path":"README.md","repository":"org/api"}]}`,
		`{"files":[{"path":"private-primary.txt","repository":"main"},{"path":"README.md","repository":"api"}]}`,
	} {
		out, err := execute("read_files", input)
		if err != nil || !strings.Contains(out, "secondary content") {
			t.Fatalf("%s: %q, %v", input, out, err)
		}
	}
	if _, err := execute("read_files", `{"repository":"api","files":[{"path":"private-primary.txt","repository":"main"}]}`); err == nil || !strings.Contains(err.Error(), `{"files":[`) {
		t.Fatalf("repository conflict: %v", err)
	}
}
