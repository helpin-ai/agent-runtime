package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const symbolFixtureGo = `package sample

import "fmt"

// Config holds runner settings.
// It spans two comment lines on purpose.
type Config struct {
	Name string
}

// New builds a Config.
func New(name string) *Config {
	local := name
	fmt.Println(local)
	return &Config{Name: name}
}

func (c *Config) Describe() string {
	return c.Name
}
`

func writeWorkspaceFixture(t *testing.T, callCtx CallContext, name, content string) string {
	t.Helper()
	path := filepath.Join(callCtx.Run.WorkspaceLease.RootPath, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir fixture: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

func execSymbolTool(t *testing.T, registry *Registry, callCtx CallContext, tool, input string) (string, error) {
	t.Helper()
	raw, err := registry.Execute(context.Background(), callCtx, tool, json.RawMessage(input))
	if err != nil {
		return "", err
	}
	return workspaceToolString(t, raw), nil
}

func TestReadSymbolReturnsWholeDeclaration(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	writeWorkspaceFixture(t, callCtx, "sample.go", symbolFixtureGo)

	out, err := execSymbolTool(t, registry, callCtx, "read_symbol", `{"path":"sample.go","symbol":"New"}`)
	if err != nil {
		t.Fatalf("read_symbol: %v", err)
	}
	if !strings.Contains(out, "function New in") {
		t.Errorf("missing symbol header:\n%s", out)
	}
	// The declaration runs 12..16 with the doc comment at 11.
	for _, want := range []string{"// New builds a Config.", "func New(name string) *Config {", "return &Config{Name: name}"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	// The next declaration must not bleed in.
	if strings.Contains(out, "func (c *Config) Describe()") {
		t.Errorf("read past the end of the symbol:\n%s", out)
	}
}

func TestReadSymbolIncludesDocstringByDefaultAndCanSkipIt(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	writeWorkspaceFixture(t, callCtx, "sample.go", symbolFixtureGo)

	withDoc, err := execSymbolTool(t, registry, callCtx, "read_symbol", `{"path":"sample.go","symbol":"Config"}`)
	if err != nil {
		t.Fatalf("read_symbol: %v", err)
	}
	if !strings.Contains(withDoc, "// Config holds runner settings.") {
		t.Errorf("doc comment not included by default:\n%s", withDoc)
	}
	if !strings.Contains(withDoc, "// It spans two comment lines on purpose.") {
		t.Errorf("multi-line doc comment truncated:\n%s", withDoc)
	}

	withoutDoc, err := execSymbolTool(t, registry, callCtx, "read_symbol",
		`{"path":"sample.go","symbol":"Config","include_docstring":false}`)
	if err != nil {
		t.Fatalf("read_symbol: %v", err)
	}
	if strings.Contains(withoutDoc, "// Config holds runner settings.") {
		t.Errorf("doc comment leaked when disabled:\n%s", withoutDoc)
	}
	if !strings.Contains(withoutDoc, "type Config struct {") {
		t.Errorf("declaration missing:\n%s", withoutDoc)
	}
}

func TestReadSymbolMethodByName(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	writeWorkspaceFixture(t, callCtx, "sample.go", symbolFixtureGo)

	out, err := execSymbolTool(t, registry, callCtx, "read_symbol", `{"path":"sample.go","symbol":"Describe"}`)
	if err != nil {
		t.Fatalf("read_symbol: %v", err)
	}
	if !strings.Contains(out, "method Describe in") {
		t.Errorf("expected method header:\n%s", out)
	}
	if !strings.Contains(out, "return c.Name") {
		t.Errorf("method body missing:\n%s", out)
	}
}

// A declaration longer than the per-call cap must behave exactly like a
// truncated read_file: return the head and say where to resume.
func TestReadSymbolLongerThanLineCapAdvertisesContinuation(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	var body strings.Builder
	body.WriteString("package sample\n\nfunc Huge() {\n")
	for i := 0; i < maxReadFileLimitLines+80; i++ {
		body.WriteString(fmt.Sprintf("\tprintln(%d)\n", i))
	}
	body.WriteString("}\n")
	writeWorkspaceFixture(t, callCtx, "huge.go", body.String())

	out, err := execSymbolTool(t, registry, callCtx, "read_symbol", `{"path":"huge.go","symbol":"Huge"}`)
	if err != nil {
		t.Fatalf("read_symbol: %v", err)
	}
	if !strings.Contains(out, "start_line=") {
		t.Errorf("expected a continuation hint:\n%s", out)
	}
	if !strings.Contains(out, "func Huge() {") {
		t.Errorf("expected the head of the declaration:\n%s", out)
	}
}

func TestReadSymbolReportsDuplicateNames(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	writeWorkspaceFixture(t, callCtx, "dup.go", "package p\n\nfunc Dup() {}\n\ntype Dup struct{}\n")

	out, err := registry.Execute(context.Background(), callCtx, "read_symbol", json.RawMessage(`{"path":"dup.go","symbol":"Dup"}`))
	if err != nil {
		t.Fatalf("read_symbol: %v", err)
	}
	if !strings.Contains(string(out), `"ambiguous":true`) {
		t.Errorf("ambiguity not reported:\n%s", out)
	}
}

func TestReadSymbolAmbiguityDoesNotReadBodies(t *testing.T) {
	for _, withPath := range []bool{false, true} {
		t.Run(fmt.Sprint("with_path=", withPath), func(t *testing.T) {
			registry, callCtx := workspaceToolTestRegistry(t)
			writeWorkspaceFixture(t, callCtx, "classes.py", "class First:\n    def save(self):\n        return 'first body'\n\nclass Second:\n    def save(self):\n        return 'second body'\n")
			input := `{"symbol":"save"}`
			if withPath {
				input = `{"path":"classes.py","symbol":"save"}`
			}
			out, err := registry.Execute(context.Background(), callCtx, "read_symbol", json.RawMessage(input))
			if err != nil {
				t.Fatal(err)
			}
			var result struct {
				Ambiguous  bool                  `json:"ambiguous"`
				Count      int                   `json:"count"`
				Candidates []symbolReadCandidate `json:"candidates"`
				Hint       string                `json:"hint"`
			}
			if err := json.Unmarshal(out, &result); err != nil {
				t.Fatal(err)
			}
			if !result.Ambiguous || result.Count != 2 || len(result.Candidates) != 2 || !strings.Contains(result.Hint, "read_files") {
				t.Fatalf("unexpected ambiguity response: %s", out)
			}
			for i, candidate := range result.Candidates {
				if candidate.Path != "classes.py" || candidate.Kind != "method" || candidate.StartLine != 2+4*i || candidate.EndLine != 3+4*i {
					t.Fatalf("incorrect candidate: %+v", candidate)
				}
			}
			if strings.Contains(string(out), "first body") || strings.Contains(string(out), "second body") {
				t.Fatalf("ambiguous result exposed a body: %s", out)
			}
			edit := json.RawMessage(`{"path":"classes.py","old_string":"first body","new_string":"updated"}`)
			if _, err := registry.Execute(context.Background(), callCtx, "edit_file", edit); err == nil || !strings.Contains(err.Error(), "must read") {
				t.Fatalf("ambiguity must not count as a read: %v", err)
			}
			if _, err := registry.Execute(context.Background(), callCtx, "read_files", json.RawMessage(`{"files":[{"path":"classes.py","start_line":2,"limit_lines":2}]}`)); err != nil {
				t.Fatal(err)
			}
			if _, err := registry.Execute(context.Background(), callCtx, "edit_file", edit); err != nil {
				t.Fatalf("cannot edit after reading chosen candidate: %v", err)
			}
		})
	}
}

func TestReadSymbolCapsAmbiguousCandidates(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	var source strings.Builder
	for i := 0; i < maxSymbolMatchesReported+2; i++ {
		fmt.Fprintf(&source, "class C%d:\n    def save(self):\n        pass\n", i)
	}
	writeWorkspaceFixture(t, callCtx, "classes.py", source.String())
	for _, input := range []string{`{"path":"classes.py","symbol":"save"}`, `{"symbol":"save"}`} {
		out, err := registry.Execute(context.Background(), callCtx, "read_symbol", json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			Count      int                   `json:"count"`
			Truncated  bool                  `json:"truncated"`
			Candidates []symbolReadCandidate `json:"candidates"`
		}
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatal(err)
		}
		if !result.Truncated || result.Count != maxSymbolMatchesReported+2 || len(result.Candidates) != maxSymbolMatchesReported {
			t.Fatalf("unbounded or misleading ambiguity: %s", out)
		}
	}
}

func TestReadSymbolUnknownNameSuggestsAlternatives(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	writeWorkspaceFixture(t, callCtx, "sample.go", symbolFixtureGo)

	_, err := execSymbolTool(t, registry, callCtx, "read_symbol", `{"path":"sample.go","symbol":"Describ"}`)
	if err == nil {
		t.Fatal("expected an error for an unknown symbol")
	}
	if !strings.Contains(err.Error(), "Describe") {
		t.Errorf("error should suggest the near match, got: %v", err)
	}
}

func TestReadSymbolReturnsBoundedLiteralMatchesInUnsupportedFormats(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	for _, path := range []string{"page.php", "script.gs", "component.vue"} {
		t.Run(path, func(t *testing.T) {
			line := strings.Repeat("x", 300) + "literal.name()"
			writeWorkspaceFixture(t, callCtx, path, "literalXname()\n"+strings.Repeat(line+"\n", 12))
			out, err := execSymbolTool(t, registry, callCtx, "read_symbol", fmt.Sprintf(`{"path":%q,"symbol":"literal.name"}`, path))
			if err != nil || !strings.Contains(out, "Text matches") || !strings.Contains(out, "2 | ...literal.name()") ||
				strings.Contains(out, "literalXname") || strings.Contains(out, "12 |") || !strings.Contains(out, "More matching lines") {
				t.Fatalf("read_symbol = %q, %v", out, err)
			}
			out, err = execSymbolTool(t, registry, callCtx, "read_symbol", fmt.Sprintf(`{"path":%q,"symbol":"absent"}`, path))
			if err != nil || !strings.Contains(out, "No matching lines") {
				t.Fatalf("no matches = %q, %v", out, err)
			}
		})
	}
}

// read_symbol must satisfy the write tools' prior-read requirement for the
// range it actually returned, exactly as read_file does.
func TestReadSymbolRecordsTheReadForLaterEdits(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	writeWorkspaceFixture(t, callCtx, "sample.go", symbolFixtureGo)

	if _, err := execSymbolTool(t, registry, callCtx, "read_symbol", `{"path":"sample.go","symbol":"Describe"}`); err != nil {
		t.Fatalf("read_symbol: %v", err)
	}
	_, err := registry.Execute(context.Background(), callCtx, "edit_file",
		json.RawMessage(`{"path":"sample.go","old_string":"return c.Name","new_string":"return c.Name + \"!\""}`))
	if err != nil {
		t.Fatalf("edit after read_symbol should be allowed, got: %v", err)
	}
}

func TestReadSymbolRejectsPathEscape(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	outside := filepath.Join(filepath.Dir(callCtx.Run.WorkspaceLease.RootPath), "outside.go")
	if err := os.WriteFile(outside, []byte("package p\nfunc Secret() {}\n"), 0o644); err != nil {
		t.Fatalf("write outside fixture: %v", err)
	}
	for _, path := range []string{"../outside.go", "/etc/passwd"} {
		if _, err := execSymbolTool(t, registry, callCtx, "read_symbol",
			fmt.Sprintf(`{"path":%q,"symbol":"Secret"}`, path)); err == nil {
			t.Errorf("expected %s to be rejected", path)
		}
	}
}

func TestReadSymbolRejectsUnknownFields(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	writeWorkspaceFixture(t, callCtx, "sample.go", symbolFixtureGo)

	_, err := execSymbolTool(t, registry, callCtx, "read_symbol",
		`{"path":"sample.go","symbol":"New","offset_line":2}`)
	if err == nil {
		t.Fatal("expected strict decoding to reject an unknown field")
	}
}

func TestReadSymbolRequiresSymbol(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	writeWorkspaceFixture(t, callCtx, "sample.go", symbolFixtureGo)

	if _, err := execSymbolTool(t, registry, callCtx, "read_symbol", `{"path":"sample.go","symbol":"  "}`); err == nil {
		t.Fatal("expected a blank symbol to be rejected")
	}
}

func TestListSymbolsReportsKindsAndRanges(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	writeWorkspaceFixture(t, callCtx, "sample.go", symbolFixtureGo)

	out, err := execSymbolTool(t, registry, callCtx, "list_symbols", `{"path":"sample.go"}`)
	if err != nil {
		t.Fatalf("list_symbols: %v", err)
	}
	// The legacy "%4d | <source line>" shape is preserved.
	if !strings.Contains(out, "| type Config struct {") {
		t.Errorf("legacy outline shape lost:\n%s", out)
	}
	if !strings.Contains(out, "[type Config, lines") {
		t.Errorf("kind and range annotation missing:\n%s", out)
	}
	if !strings.Contains(out, "[method Describe, lines") {
		t.Errorf("method not reported:\n%s", out)
	}
	// Function-local bindings must not appear.
	if strings.Contains(out, "local :=") {
		t.Errorf("function-local binding leaked into the outline:\n%s", out)
	}
}

func TestListSymbolsReturnsBoundedExcerptForUnsupportedFormat(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	writeWorkspaceFixture(t, callCtx, "page.php", strings.Repeat("sample();\n", 20)+"outsideExcerpt();\n")
	out, err := execSymbolTool(t, registry, callCtx, "list_symbols", `{"path":"page.php"}`)
	if err != nil || !strings.Contains(out, "File excerpt") || !strings.Contains(out, "20 | sample();") ||
		strings.Contains(out, "outsideExcerpt") || !strings.Contains(out, "21") {
		t.Fatalf("list_symbols = %q, %v", out, err)
	}
	writeWorkspaceFixture(t, callCtx, "binary.php", "nul\x00byte")
	for tool, input := range map[string]string{
		"list_symbols": `{"path":"binary.php"}`,
		"read_symbol":  `{"path":"binary.php","symbol":"byte"}`,
	} {
		if _, err := execSymbolTool(t, registry, callCtx, tool, input); err == nil || !strings.Contains(err.Error(), "binary") {
			t.Fatalf("%s binary error = %v", tool, err)
		}
	}
}

func TestListSymbolsEmptyFile(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	writeWorkspaceFixture(t, callCtx, "empty.go", "package p\n")

	out, err := execSymbolTool(t, registry, callCtx, "list_symbols", `{"path":"empty.go"}`)
	if err != nil {
		t.Fatalf("list_symbols: %v", err)
	}
	if !strings.Contains(out, "No symbols found.") {
		t.Errorf("unexpected output: %s", out)
	}
}

func TestListSymbolsRejectsBinaryFile(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	writeWorkspaceFixture(t, callCtx, "blob.go", "package p\x00\x00binary")

	if _, err := execSymbolTool(t, registry, callCtx, "list_symbols", `{"path":"blob.go"}`); err == nil {
		t.Fatal("expected binary content to be rejected")
	}
}

func TestSymbolToolsResolveRepositoryAlias(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	// An unknown alias must fail rather than silently reading the default root.
	writeWorkspaceFixture(t, callCtx, "sample.go", symbolFixtureGo)

	if _, err := execSymbolTool(t, registry, callCtx, "read_symbol",
		`{"path":"sample.go","symbol":"New","repo_alias":"nope"}`); err == nil {
		t.Fatal("expected an unknown repo alias to be rejected")
	}
}

func TestSymbolToolsRegistered(t *testing.T) {
	registry, _ := workspaceToolTestRegistry(t)
	for _, name := range []string{"read_symbol", "list_symbols"} {
		def, ok := registry.Definition(name)
		if !ok {
			t.Fatalf("expected %s to be registered", name)
		}
		if def.Mutating {
			t.Errorf("%s must not be mutating", name)
		}
		schema, _ := def.InputSchema.(map[string]interface{})
		if schema["additionalProperties"] != false {
			t.Errorf("%s schema should forbid additional properties", name)
		}
	}
}

// read_file_range shares read_file's per-call ceiling. It previously carried
// its own literal (250), so a 241-250 line request succeeded on one read tool
// and failed on the other with no visible reason.
func TestReadFileRangeSharesReadFileLineCeiling(t *testing.T) {
	registry, callCtx := workspaceToolTestRegistry(t)
	var body strings.Builder
	body.WriteString("package sample\n")
	for i := 0; i < 400; i++ {
		body.WriteString(fmt.Sprintf("// line %d\n", i))
	}
	writeWorkspaceFixture(t, callCtx, "long.go", body.String())

	overLimit := fmt.Sprintf(`{"path":"long.go","start_line":1,"end_line":%d}`, maxReadFileLimitLines+1)
	_, err := execSymbolTool(t, registry, callCtx, "read_file_range", overLimit)
	if err == nil {
		t.Fatalf("expected a range of %d lines to be rejected", maxReadFileLimitLines+1)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("max %d lines", maxReadFileLimitLines)) {
		t.Errorf("error should quote the shared ceiling, got: %v", err)
	}

	atLimit := fmt.Sprintf(`{"path":"long.go","start_line":1,"end_line":%d}`, maxReadFileLimitLines)
	if _, err := execSymbolTool(t, registry, callCtx, "read_file_range", atLimit); err != nil {
		t.Errorf("a range of exactly %d lines should be accepted: %v", maxReadFileLimitLines, err)
	}
}
