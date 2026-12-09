package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/helpin-ai/agent-runtime/internal/agentcore"
)

const (
	maxSearchContextLines      = 5
	defaultReadFileLimitLines  = 120
	maxReadFileLimitLines      = 240
	defaultReadFilesLimitLines = 60
	maxReadFilesPerCall        = 4
	maxReadFilesLimitLines     = maxReadFileLimitLines
	maxReadFilesTotalLines     = 480
)

// RegisterWorkspaceTools registers in-process tools that operate
// on the current run's WorkspaceLease.RootPath.
func RegisterWorkspaceTools(r *Registry) {
	if r == nil {
		return
	}
	pack := newWorkspaceToolPack()
	r.Register(runPythonDefinition(), pack.runPython)
	r.RegisterRunCloser(pack)
	for _, item := range []struct {
		def     Definition
		handler Handler
	}{
		{workspaceToolDefinition("read_files", "Read bounded numbered excerpts from one to four known files in one call. Files share a content budget (normally 2,100 characters; 8,192 with native context management), so limit_lines is only a ceiling. When has_more is true, continue exactly from next_start_line; do not restart the range or increase limit_lines. Prefer repository_search or list_symbols before reading when you do not know the exact files or declarations.", false, map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"repository": map[string]interface{}{"type": "string", "description": "Optional shared repository for all files. For different repositories, omit this and set repository on each file."},
				"files": map[string]interface{}{
					"type":        "array",
					"description": "Files to read. Max 4 files per call.",
					"minItems":    1,
					"maxItems":    maxReadFilesPerCall,
					"items": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"path":        map[string]interface{}{"type": "string", "description": "File path relative to the workspace root"},
							"repository":  map[string]interface{}{"type": "string", "description": "Optional repository alias/full name/id when multiple repositories are checked out."},
							"start_line":  map[string]interface{}{"type": "integer", "minimum": 1, "description": "Optional 1-based line number to start reading from. Defaults to 1."},
							"limit_lines": map[string]interface{}{"type": "integer", "minimum": 1, "maximum": maxReadFilesLimitLines, "description": "Optional line ceiling for this file. Defaults to 60, max 240. The shared output budget may return fewer lines; follow next_start_line when has_more is true."},
						},
						"required":             []string{"path"},
						"additionalProperties": false,
					},
				},
			},
			"required":             []string{"files"},
			"additionalProperties": false,
		}), pack.readFiles},
		{workspaceToolDefinition("write_file", "Write content to a file at the given path (relative to the workspace root). Use this for new files or full rewrites only after reading the complete current file; use edit_file/apply_patch after a partial read. Creates directories as needed.", true, map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path":    map[string]interface{}{"type": "string", "description": "File path relative to the workspace root"},
				"content": map[string]interface{}{"type": "string", "description": "The content to write"},
			},
			"required": []string{"path", "content"},
		}), pack.writeFile},
		{workspaceToolDefinition("edit_file", "Edit an existing text file by replacing exactly one matching string. Read the file first and include enough surrounding context in old_string so the match is unique. old_string and new_string must differ; do not use this tool to confirm unchanged text.", true, map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path":       map[string]interface{}{"type": "string", "description": "File path relative to the workspace root"},
				"old_string": map[string]interface{}{"type": "string", "description": "Exact text to replace. Must match exactly once in the file, including whitespace."},
				"new_string": map[string]interface{}{"type": "string", "description": "Replacement text. Use an empty string to delete the matched content."},
			},
			"required": []string{"path", "old_string", "new_string"},
		}), pack.editFile},
		{workspaceToolDefinition("apply_patch", "Apply coordinated multi-file edits using the structured *** Begin Patch format. Read each existing file first, and use exact context lines so each hunk matches uniquely.", true, map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"patch": map[string]interface{}{"type": "string", "description": "Patch text in the *** Begin Patch / *** End Patch format."},
			},
			"required": []string{"patch"},
		}), pack.applyPatch},
		{workspaceToolDefinition("run_command", "Run an allowlisted command in the workspace directory. Prefer program + args; shell syntax is not supported. Dependency caches may be shared with other runs of this repository: do not clear or edit shared caches directly, and keep outputs in the workspace.", true, map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"program": map[string]interface{}{"type": "string", "description": "The executable name, for example go, npm, git"},
				"args": map[string]interface{}{
					"type":        "array",
					"description": "Command arguments as a JSON string array",
					"items":       map[string]interface{}{"type": "string"},
				},
				"working_directory": map[string]interface{}{"type": "string", "description": "Existing directory relative to the workspace root; defaults to the root. Absolute paths, traversal, and symlinks are rejected."},
				"timeout_seconds":   map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 900, "description": "Execution timeout in seconds; defaults to 120."},
				"private_cache":     map[string]interface{}{"type": "boolean", "description": "Use private run-local tool caches for this command only. For a shared-cache I/O failure, retry the dependency operation once with this enabled and normal online downloads. Does not delete shared caches or automatically retry commands."},
				"command":           map[string]interface{}{"type": "string", "description": "Deprecated compatibility field. Plain commands only; shell operators are rejected."},
			},
		}), pack.runCommand},
		{workspaceToolDefinition("list_commits", "Read commit history from the checked-out repository (read-only git log). Use for changelogs, release notes, or summarizing recent changes. Filter with branch, since/until dates, path, and limit.", false, map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"branch":     map[string]interface{}{"type": "string", "description": "Branch to read. Defaults to the checked-out branch."},
				"since":      map[string]interface{}{"type": "string", "description": "Only commits after this date, for example 2026-05-05 or 1 month ago."},
				"until":      map[string]interface{}{"type": "string", "description": "Only commits before this date."},
				"path":       map[string]interface{}{"type": "string", "description": "Optional path filter."},
				"limit":      map[string]interface{}{"type": "integer", "description": "Max commits to return, default 50, max 200."},
				"repository": map[string]interface{}{"type": "string", "description": "Optional repository alias/full name/id when multiple repositories are checked out."},
			},
			"additionalProperties": false,
		}), pack.listCommits},
		{workspaceToolDefinition("create_branch", "Create a new git branch and switch to it.", true, map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "description": "Branch name"},
			},
			"required": []string{"name"},
		}), pack.createBranch},
		{workspaceToolDefinition("commit_and_push", "Stage all changes, commit with the given message, and push the current branch to origin.", true, map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"message": map[string]interface{}{"type": "string", "description": "Commit message"},
			},
			"required": []string{"message"},
		}), pack.commitAndPush},
		{workspaceToolDefinition("list_directory", "List files and directories at the given path.", false, map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path":       map[string]interface{}{"type": "string", "description": "Directory path relative to the workspace root (empty string for root)"},
				"repository": map[string]interface{}{"type": "string", "description": "Optional repository alias/full name/id when multiple repositories are checked out."},
			},
			"required":             []string{"path"},
			"additionalProperties": false,
		}), pack.listDirectory},
		{workspaceToolDefinition("repository_search", "Search repository file paths or contents. Provide query for content search, glob for path discovery, or both to restrict content search. Uses ripgrep when available and a built-in fallback otherwise.", false, map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"query":            map[string]interface{}{"type": "string", "description": "Optional content pattern. At least query or glob is required."},
				"glob":             map[string]interface{}{"type": "string", "description": "Optional file glob such as **/*.go. Without query, lists matching paths."},
				"path":             map[string]interface{}{"type": "string", "description": "Optional subdirectory to search within."},
				"repository":       map[string]interface{}{"type": "string", "description": "Optional repository alias/full name/id when multiple repositories are checked out."},
				"file_type":        map[string]interface{}{"type": "string", "description": "Optional ripgrep file type such as go, ts, py, rust, java, or vue."},
				"match_mode":       map[string]interface{}{"type": "string", "enum": []string{"regex", "literal"}, "description": "Content match mode. Defaults to regex."},
				"case_insensitive": map[string]interface{}{"type": "boolean", "description": "Use case-insensitive content matching."},
				"context_lines":    map[string]interface{}{"type": "integer", "minimum": 0, "description": "Context lines around content matches. Requests above 5 use 5."},
				"limit":            map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 200, "description": "Alias for max_results. Supply one result limit."},
				"max_results":      map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 200, "description": "Maximum result lines or paths. Defaults to 50."},
			},
			"required":             []string{},
			"additionalProperties": false,
		}), pack.repositorySearch},
		{workspaceToolDefinition("list_symbols", "Outline a source file: every function, method, type, and class declaration with its name, kind, and exact start-end line range. Use this to find a declaration, then read_symbol to read it. Other text formats return a numbered file excerpt.", false, map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path":       map[string]interface{}{"type": "string", "description": "File path relative to the workspace root"},
				"repository": map[string]interface{}{"type": "string", "description": "Optional repository alias/full name/id when multiple repositories are checked out."},
			},
			"required":             []string{"path"},
			"additionalProperties": false,
		}), pack.listSymbols},
		{workspaceToolDefinition("read_symbol", "Locate and read a named declaration. Omit path to search the repository: a unique match is read immediately and ambiguous matches return exact candidate paths and ranges. An explicit path in another text format returns numbered literal text matches. Supports .go, .ts, .tsx, .js, .jsx, .mjs, .cjs, .py, .pyi, .rs, .java.", false, map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path":              map[string]interface{}{"type": "string", "description": "Optional file path relative to the workspace root. Omit to locate the declaration."},
				"symbol":            map[string]interface{}{"type": "string", "description": "Declaration name, e.g. a function, method, type, or class name. Match is case-sensitive first."},
				"repository":        map[string]interface{}{"type": "string", "description": "Optional repository alias/full name/id when multiple repositories are checked out."},
				"kind":              map[string]interface{}{"type": "string", "enum": []string{"function", "method", "type", "class", "interface", "constructor", "constant", "variable", "module"}, "description": "Optional declaration-kind filter when path is omitted."},
				"include_docstring": map[string]interface{}{"type": "boolean", "description": "Include the comment block immediately above the declaration. Defaults to true."},
			},
			"required":             []string{"symbol"},
			"additionalProperties": false,
		}), pack.readSymbol},
		{workspaceToolDefinition("trace_symbol", "Trace where a function or method is called, what it calls, or both. Matching is by name rather than type; pass path to disambiguate callees when needed.", false, map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"symbol":     map[string]interface{}{"type": "string", "description": "Function or method name to trace."},
				"direction":  map[string]interface{}{"type": "string", "enum": []string{"callers", "callees", "both"}, "description": "Trace incoming calls, outgoing calls, or both."},
				"path":       map[string]interface{}{"type": "string", "description": "Optional declaration path for callee tracing."},
				"repository": map[string]interface{}{"type": "string", "description": "Optional repository alias/full name/id when multiple repositories are checked out."},
			},
			"required":             []string{"symbol", "direction"},
			"additionalProperties": false,
		}), pack.traceSymbol},
	} {
		r.Register(item.def, item.handler)
	}
}

func workspaceToolDefinition(name string, description string, mutating bool, schema map[string]interface{}) Definition {
	return Definition{Name: name, Description: description, Category: "Workspace", InputSchema: schema, Mutating: mutating}
}

type workspaceToolPack struct {
	mu     sync.Mutex
	states map[string]*workspaceToolFileState
}

func newWorkspaceToolPack() *workspaceToolPack {
	return &workspaceToolPack{states: map[string]*workspaceToolFileState{}}
}

type workspaceToolFileObservation struct {
	LastReadAt     time.Time
	FileInfo       os.FileInfo
	ContentSHA256  string
	Complete       bool
	RawComplete    bool
	SeenRanges     []workspaceReadLineRange
	BoundarySHA256 map[int]string
	TotalLines     int
	TotalKnown     bool
	ReadVia        string
}

type workspaceToolFileState struct {
	mu    sync.Mutex
	reads map[string]workspaceToolFileObservation
}

func newWorkspaceToolFileState() *workspaceToolFileState {
	return &workspaceToolFileState{reads: map[string]workspaceToolFileObservation{}}
}

func (p *workspaceToolPack) fileState(callCtx CallContext) *workspaceToolFileState {
	if p == nil {
		return nil
	}
	appID, runID := callCtx.AppID, callCtx.RunID
	if strings.TrimSpace(appID) == "" && callCtx.Run != nil {
		appID = callCtx.Run.AppID
	}
	if strings.TrimSpace(runID) == "" && callCtx.Run != nil {
		runID = callCtx.Run.ID
	}
	key := workspaceToolStateKey(appID, runID)
	p.mu.Lock()
	defer p.mu.Unlock()
	state := p.states[key]
	if state == nil {
		state = newWorkspaceToolFileState()
		p.states[key] = state
	}
	return state
}

func (p *workspaceToolPack) CloseRun(_ context.Context, appID, runID string) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	delete(p.states, workspaceToolStateKey(appID, runID))
	p.mu.Unlock()
	return nil
}

func workspaceToolStateKey(appID, runID string) string {
	return strings.TrimSpace(appID) + "/" + strings.TrimSpace(runID)
}

// readFile is no longer registered in RegisterWorkspaceTools; a single-entry
// read_files call is the replacement and is not a downgrade, because
// readFilesContentBudget hands one file the whole maxReadFileContentRunes
// budget. Kept because it is still the narrowest way to exercise
// readTextFileWindow's single-file path in tests, and because the historical
// read_file name is still classified in engine.go, store/gorm.go, and
// native_model_visibility.go for stored tool-call records. Do not re-register it
// without also removing it from helpin's CanonicalToolName alias map, which
// folds read_file onto read_files.
func (p *workspaceToolPack) readFile(ctx context.Context, callCtx CallContext, input json.RawMessage) (json.RawMessage, error) {
	var params struct {
		workspaceRepoSelector
		Path       string `json:"path"`
		OffsetLine *int   `json:"offset_line"`
		LimitLines *int   `json:"limit_lines"`
		Offset     *int   `json:"offset"`
		Limit      *int   `json:"limit"`
	}
	if err := decodeStrictWorkspaceInput(input, &params); err != nil {
		return nil, err
	}
	if strings.TrimSpace(params.Path) == "" {
		return nil, fmt.Errorf("path is required")
	}
	startLine, limitLines, err := normalizeReadFileWindow(params.OffsetLine, params.LimitLines, params.Offset, params.Limit)
	if err != nil {
		return nil, err
	}
	window, err := p.readTextFileWindow(ctx, callCtx, params.repoSelector(), params.Path, startLine, limitLines, "read_file", maxReadFileContentRunes)
	if err != nil {
		return nil, err
	}
	output := workspaceToolText(formatReadFileWindow(window))
	p.recordFileReads(callCtx, window)
	return output, nil
}

func (p *workspaceToolPack) readFiles(ctx context.Context, callCtx CallContext, input json.RawMessage) (json.RawMessage, error) {
	var params struct {
		workspaceRepoSelector
		Files []struct {
			workspaceRepoSelector
			Path       string `json:"path"`
			StartLine  *int   `json:"start_line"`
			LimitLines *int   `json:"limit_lines"`
		} `json:"files"`
	}
	if err := decodeStrictWorkspaceInput(input, &params); err != nil {
		return nil, err
	}
	if len(params.Files) == 0 {
		return nil, fmt.Errorf("files is required")
	}
	if len(params.Files) > maxReadFilesPerCall {
		return nil, fmt.Errorf("too many files: max %d per call", maxReadFilesPerCall)
	}
	totalLines := 0
	contentBudget := workspaceReadContentBudget(callCtx) / len(params.Files)
	windows := make([]*readFileWindow, 0, len(params.Files))
	sharedRepo := params.repoSelector()
	var sharedRoot string
	if sharedRepo != "" {
		var err error
		sharedRoot, err = requireWorkspaceRootForRepository(callCtx, "read_files", sharedRepo)
		if err != nil {
			return nil, err
		}
	}
	for _, file := range params.Files {
		if err := contextReadError(ctx); err != nil {
			return nil, err
		}
		if strings.TrimSpace(file.Path) == "" {
			return nil, fmt.Errorf("each file entry must include path")
		}
		startLine := 1
		if file.StartLine != nil {
			startLine = *file.StartLine
		}
		if startLine < 1 {
			return nil, fmt.Errorf("start_line must be >= 1 for %s", file.Path)
		}
		limitLines := defaultReadFilesLimitLines
		if file.LimitLines != nil {
			limitLines = *file.LimitLines
			if limitLines < 1 {
				return nil, fmt.Errorf("limit_lines must be >= 1 for %s", file.Path)
			}
		}
		if limitLines > maxReadFilesLimitLines {
			return nil, fmt.Errorf("limit_lines too large for %s: max %d lines per file", file.Path, maxReadFilesLimitLines)
		}
		totalLines += limitLines
		if totalLines > maxReadFilesTotalLines {
			return nil, fmt.Errorf("requested too many total lines across files: max %d", maxReadFilesTotalLines)
		}
		repo := file.repoSelector()
		if repo == "" {
			repo = sharedRepo
		} else if sharedRepo != "" && repo != sharedRepo {
			fileRoot, err := requireWorkspaceRootForRepository(callCtx, "read_files", repo)
			if err != nil {
				return nil, err
			}
			if fileRoot != sharedRoot {
				return nil, fmt.Errorf(`conflicting repository values for %q. For multiple checkouts omit the top-level repository and use {"files":[{"path":"README.md","repository":%q}]}`, file.Path, repo)
			}
		}
		window, err := p.readTextFileWindow(ctx, callCtx, repo, file.Path, startLine, limitLines, "read_files", contentBudget)
		if err != nil {
			return nil, err
		}
		windows = append(windows, window)
	}
	type fileResult struct {
		Path               string `json:"path"`
		StartLine          int    `json:"start_line"`
		EndLine            int    `json:"end_line"`
		Content            string `json:"content"`
		HasMore            bool   `json:"has_more"`
		NextStartLine      int    `json:"next_start_line,omitempty"`
		ContinuationReason string `json:"continuation_reason,omitempty"`
		TotalLines         int    `json:"total_lines,omitempty"`
	}
	results := make([]fileResult, 0, len(windows))
	for _, window := range windows {
		endLine := window.StartLine + len(window.Lines) - 1
		if len(window.Lines) == 0 {
			endLine = window.StartLine - 1
		}
		result := fileResult{
			Path: window.Path, StartLine: window.StartLine, EndLine: endLine,
			Content: formatReadFileWindow(window), HasMore: window.HasMore,
		}
		if window.HasMore {
			result.NextStartLine = window.NextOffsetLine
			result.ContinuationReason = "line_limit"
			if window.TruncatedByBudget {
				result.ContinuationReason = "output_limit"
			}
		}
		if window.TotalLinesKnown {
			result.TotalLines = window.TotalLines
		}
		results = append(results, result)
	}
	output, _ := json.Marshal(map[string]interface{}{"count": len(results), "files": results})
	p.recordFileReads(callCtx, windows...)
	return output, nil
}

// readFilesContentBudget splits one call's content allowance across the files it
// requests. This is what made retiring read_file safe: read_files previously gave
// every file a flat 500 runes, so a one-file call returned a quarter of what
// read_file did and consolidating onto it would have been a regression. Dividing
// the full read_file budget instead means a single-file call is exactly
// equivalent, and only genuine multi-file calls pay for the batching.
func readFilesContentBudget(fileCount int) int {
	if fileCount < 1 {
		return maxReadFilesTotalContentRunes
	}
	return maxReadFilesTotalContentRunes / fileCount
}

func (p *workspaceToolPack) writeFile(ctx context.Context, callCtx CallContext, input json.RawMessage) (json.RawMessage, error) {
	var params struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}
	if err := json.Unmarshal(input, &params); err != nil {
		return nil, fmt.Errorf("parse input: %w", err)
	}
	if params.Content == nil {
		return nil, fmt.Errorf("content is required")
	}
	root, err := requireWorkspaceRoot(callCtx, "write_file")
	if err != nil {
		return nil, err
	}
	absPath, err := safeWorkspacePath(root, params.Path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0755); err != nil {
		return nil, fmt.Errorf("create directories: %w", err)
	}
	mode := os.FileMode(0644)
	if info, statErr := os.Stat(absPath); statErr == nil {
		if info.IsDir() {
			return nil, fmt.Errorf("path is a directory, not a file: %s", params.Path)
		}
		if err := p.validateFileMutation(ctx, callCtx, root, absPath, true); err != nil {
			return nil, err
		}
		mode = info.Mode().Perm()
	} else if !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("stat file before write: %w", statErr)
	}
	if err := os.WriteFile(absPath, []byte(*params.Content), mode); err != nil {
		return nil, fmt.Errorf("write file: %w", err)
	}
	p.recordFileWrite(ctx, callCtx, absPath, "write_file")
	return workspaceToolText(fmt.Sprintf("Wrote %d bytes to %s", len(*params.Content), params.Path)), nil
}

func (p *workspaceToolPack) editFile(ctx context.Context, callCtx CallContext, input json.RawMessage) (json.RawMessage, error) {
	var params struct {
		Path      string  `json:"path"`
		OldString string  `json:"old_string"`
		NewString *string `json:"new_string"`
	}
	if err := json.Unmarshal(input, &params); err != nil {
		return nil, fmt.Errorf("parse input: %w", err)
	}
	if strings.TrimSpace(params.Path) == "" {
		return nil, fmt.Errorf("path is required")
	}
	if params.OldString == "" {
		return nil, fmt.Errorf("old_string is required and must not be empty")
	}
	if params.NewString == nil {
		return nil, fmt.Errorf("new_string is required")
	}
	if params.OldString == *params.NewString {
		return nil, fmt.Errorf("old_string and new_string must differ; no edit was made")
	}
	root, err := requireWorkspaceRoot(callCtx, "edit_file")
	if err != nil {
		return nil, err
	}
	absPath, err := safeWorkspacePath(root, params.Path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("file does not exist: %s", params.Path)
		}
		return nil, fmt.Errorf("stat file before edit: %w", err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("path is a directory, not a file: %s", params.Path)
	}
	if err := p.validateFileMutation(ctx, callCtx, root, absPath, false); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("read file for edit: %w", err)
	}
	if isBinaryContent(data) {
		return nil, fmt.Errorf("file appears to be binary, cannot edit: %s", params.Path)
	}
	bom, content := splitWorkspaceBOM(string(data))
	newString := *params.NewString
	// Match LF tool inputs against uniformly CRLF files without rewriting other bytes.
	if workspaceUniformCRLF(content) {
		params.OldString = strings.ReplaceAll(strings.ReplaceAll(params.OldString, "\r\n", "\n"), "\n", "\r\n")
		newString = strings.ReplaceAll(strings.ReplaceAll(newString, "\r\n", "\n"), "\n", "\r\n")
	}
	matchCount := strings.Count(content, params.OldString)
	switch {
	case matchCount == 0:
		return nil, fmt.Errorf("old_string did not match any content in %s; re-read the file and include more exact surrounding context", params.Path)
	case matchCount > 1:
		return nil, fmt.Errorf("old_string matched %d locations in %s; include more surrounding context so the match is unique", matchCount, params.Path)
	}
	updated := strings.Replace(content, params.OldString, newString, 1)
	if updated == content {
		return nil, fmt.Errorf("replacement would not change %s; choose a different edit or continue without editing", params.Path)
	}
	if err := os.WriteFile(absPath, []byte(bom+updated), info.Mode().Perm()); err != nil {
		return nil, fmt.Errorf("write edited file: %w", err)
	}
	p.recordFileWrite(ctx, callCtx, absPath, "edit_file")
	line := strings.Count(content[:strings.Index(content, params.OldString)], "\n") + 1
	return workspaceToolText(fmt.Sprintf("Edited %s at line %d by replacing 1 occurrence.\n%s", params.Path, line, workspaceEditDiff(content, updated))), nil
}

func (p *workspaceToolPack) listDirectory(_ context.Context, callCtx CallContext, input json.RawMessage) (json.RawMessage, error) {
	var params struct {
		workspaceRepoSelector
		Path string `json:"path"`
	}
	if err := json.Unmarshal(input, &params); err != nil {
		return nil, fmt.Errorf("parse input: %w", err)
	}
	root, err := requireWorkspaceRootForRepository(callCtx, "list_directory", params.repoSelector())
	if err != nil {
		return nil, err
	}
	dirPath := root
	if params.Path != "" {
		dirPath, err = existingRepositoryPath(root, params.Path, true)
		if err != nil {
			return nil, err
		}
	}
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return nil, fmt.Errorf("list directory: %w", err)
	}
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			name += "/"
		}
		lines = append(lines, name)
	}
	sort.Strings(lines)
	if len(lines) == 0 {
		return workspaceToolText("Directory is empty."), nil
	}
	return workspaceToolText(strings.Join(lines, "\n")), nil
}

// searchFiles is unregistered; repository_search covers it via the glob
// parameter. Retained under the same terms as readFile above.
func (p *workspaceToolPack) searchFiles(_ context.Context, callCtx CallContext, input json.RawMessage) (json.RawMessage, error) {
	var params struct {
		workspaceRepoSelector
		Pattern string `json:"pattern"`
		Query   string `json:"query"`
	}
	if err := json.Unmarshal(input, &params); err != nil {
		return nil, fmt.Errorf("parse input: %w", err)
	}
	root, err := requireWorkspaceRootForRepository(callCtx, "search_files", params.repoSelector())
	if err != nil {
		return nil, err
	}
	matches, err := filepath.Glob(filepath.Join(root, params.Pattern))
	if err != nil {
		return nil, fmt.Errorf("glob: %w", err)
	}
	if params.Query == "" {
		results := make([]string, 0, len(matches))
		for _, match := range matches {
			rel, _ := filepath.Rel(root, match)
			results = append(results, rel)
		}
		sort.Strings(results)
		if len(results) > 200 {
			results = append(results[:200], "... (truncated)")
		}
		if len(results) == 0 {
			return workspaceToolText("No matches found."), nil
		}
		return workspaceToolText(strings.Join(results, "\n")), nil
	}
	var results []string
	for _, match := range matches {
		info, err := os.Stat(match)
		if err != nil || info.IsDir() || info.Size() > 2*1024*1024 {
			continue
		}
		data, err := os.ReadFile(match)
		if err != nil || isBinaryContent(data) {
			continue
		}
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			if strings.Contains(line, params.Query) {
				rel, _ := filepath.Rel(root, match)
				results = append(results, fmt.Sprintf("%s:%d: %s", rel, i+1, line))
				if len(results) >= 100 {
					results = append(results, "... (truncated)")
					return workspaceToolText(strings.Join(results, "\n")), nil
				}
			}
		}
	}
	if len(results) == 0 {
		return workspaceToolText("No matches found."), nil
	}
	return workspaceToolText(strings.Join(results, "\n")), nil
}

// readFileRange is unregistered; a read_files entry with start_line and
// limit_lines expresses the same request. Retained under the same terms as
// readFile above.
func (p *workspaceToolPack) readFileRange(ctx context.Context, callCtx CallContext, input json.RawMessage) (json.RawMessage, error) {
	var params struct {
		workspaceRepoSelector
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := decodeStrictWorkspaceInput(input, &params); err != nil {
		return nil, err
	}
	if strings.TrimSpace(params.Path) == "" {
		return nil, fmt.Errorf("path is required")
	}
	if params.StartLine < 1 || params.EndLine < 1 {
		return nil, fmt.Errorf("start_line and end_line must be >= 1")
	}
	if params.EndLine < params.StartLine {
		return nil, fmt.Errorf("end_line must be >= start_line")
	}
	// Share read_file's ceiling rather than carrying a separate literal: this
	// was the one read path with its own bound, so a request of 241-250 lines
	// succeeded here and failed on read_file for no reason a caller could see.
	if params.EndLine-params.StartLine+1 > maxReadFileLimitLines {
		return nil, fmt.Errorf(
			"range too large: max %d lines per call (requested %d)",
			maxReadFileLimitLines,
			params.EndLine-params.StartLine+1,
		)
	}
	window, err := p.readTextFileWindow(
		ctx,
		callCtx,
		params.repoSelector(),
		params.Path,
		params.StartLine,
		params.EndLine-params.StartLine+1,
		"read_file_range",
		maxReadFileContentRunes,
	)
	if err != nil {
		return nil, err
	}
	output := workspaceToolText(formatReadFileWindow(window))
	p.recordFileReads(callCtx, window)
	return output, nil
}

// ripgrep is unregistered; repositorySearch carries its own rg invocation and
// non-rg fallback, so this is not a dependency of the live path. Retained under
// the same terms as readFile above.
func (p *workspaceToolPack) ripgrep(ctx context.Context, callCtx CallContext, input json.RawMessage) (json.RawMessage, error) {
	var params struct {
		workspaceRepoSelector
		Pattern         string `json:"pattern"`
		Path            string `json:"path"`
		FileType        string `json:"file_type"`
		ContextLines    int    `json:"context_lines"`
		MaxResults      int    `json:"max_results"`
		CaseInsensitive bool   `json:"case_insensitive"`
		FixedStrings    bool   `json:"fixed_strings"`
	}
	if err := json.Unmarshal(input, &params); err != nil {
		return nil, fmt.Errorf("parse input: %w", err)
	}
	if params.Pattern == "" {
		return nil, fmt.Errorf("pattern is required")
	}
	root, err := requireWorkspaceRootForRepository(callCtx, "ripgrep", params.repoSelector())
	if err != nil {
		return nil, err
	}
	if params.MaxResults <= 0 {
		params.MaxResults = 50
	}
	if params.MaxResults > 200 {
		params.MaxResults = 200
	}
	if params.ContextLines < 0 {
		params.ContextLines = 0
	}
	if params.ContextLines > 5 {
		params.ContextLines = 5
	}
	rgPath, err := exec.LookPath("rg")
	if err != nil {
		return nil, fmt.Errorf("ripgrep (rg) not found in PATH; use the 'grep' tool as a fallback")
	}
	searchDir := root
	if params.Path != "" {
		searchDir, err = safeWorkspacePath(root, params.Path)
		if err != nil {
			return nil, err
		}
	}
	args := []string{"--no-heading", "--line-number", "--color", "never", "--max-columns", "500", "--max-columns-preview", "--glob", "!.git", "--glob", "!node_modules", "--glob", "!vendor", "--glob", "!dist", "--glob", "!__pycache__"}
	if params.FileType != "" {
		args = append(args, "--type", params.FileType)
	}
	if params.ContextLines > 0 {
		args = append(args, "-C", strconv.Itoa(params.ContextLines))
	}
	if params.CaseInsensitive {
		args = append(args, "-i")
	}
	if params.FixedStrings {
		args = append(args, "-F")
	}
	args = append(args, "--", params.Pattern, searchDir)
	timeout, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(timeout, rgPath, args...)
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return workspaceToolText("No matches found."), nil
		}
		if timeout.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("ripgrep timed out after 30s")
		}
		return nil, fmt.Errorf("ripgrep error: %w", err)
	}
	result := strings.ReplaceAll(string(out), root+string(os.PathSeparator), "")
	outputLines := strings.Split(strings.TrimRight(result, "\n"), "\n")
	if len(outputLines) == 1 && outputLines[0] == "" {
		return workspaceToolText("No matches found."), nil
	}
	if len(outputLines) > params.MaxResults {
		outputLines = append(outputLines[:params.MaxResults], fmt.Sprintf("... (%d+ results, truncated)", params.MaxResults))
	}
	return workspaceToolText(strings.Join(outputLines, "\n")), nil
}

var excludedWorkspaceDirs = map[string]bool{".git": true, "node_modules": true, "vendor": true, "dist": true, "__pycache__": true}

// grep is unregistered; it was the Go-native fallback for when rg is absent, a
// role repositorySearch now fills inline. Retained under the same terms as
// readFile above.
func (p *workspaceToolPack) grep(_ context.Context, callCtx CallContext, input json.RawMessage) (json.RawMessage, error) {
	var params struct {
		workspaceRepoSelector
		Pattern    string `json:"pattern"`
		Path       string `json:"path"`
		Include    string `json:"include"`
		MaxResults int    `json:"max_results"`
	}
	if err := json.Unmarshal(input, &params); err != nil {
		return nil, fmt.Errorf("parse input: %w", err)
	}
	if params.Pattern == "" {
		return nil, fmt.Errorf("pattern is required")
	}
	root, err := requireWorkspaceRootForRepository(callCtx, "grep", params.repoSelector())
	if err != nil {
		return nil, err
	}
	if params.MaxResults <= 0 {
		params.MaxResults = 50
	}
	re, err := regexp.Compile(params.Pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid regex pattern: %w", err)
	}
	searchDir := root
	if params.Path != "" {
		searchDir, err = safeWorkspacePath(root, params.Path)
		if err != nil {
			return nil, err
		}
	}
	var results []string
	limitReached := false
	walkErr := filepath.WalkDir(searchDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if excludedWorkspaceDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if params.Include != "" {
			matched, _ := filepath.Match(params.Include, d.Name())
			if !matched {
				return nil
			}
		}
		info, err := d.Info()
		if err != nil || info.Size() > 2*1024*1024 {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil || isBinaryContent(data) {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			if re.MatchString(line) {
				results = append(results, fmt.Sprintf("%s:%d: %s", rel, i+1, line))
				if len(results) >= params.MaxResults {
					limitReached = true
					return filepath.SkipAll
				}
			}
		}
		return nil
	})
	if walkErr != nil {
		return nil, fmt.Errorf("search error: %w", walkErr)
	}
	if len(results) == 0 {
		return workspaceToolText("No matches found."), nil
	}
	if limitReached {
		results = append(results, fmt.Sprintf("... (truncated at %d results)", params.MaxResults))
	}
	return workspaceToolText(strings.Join(results, "\n")), nil
}

type repositorySearchInput struct {
	workspaceRepoSelector
	Query           string `json:"query"`
	Glob            string `json:"glob"`
	Path            string `json:"path"`
	FileType        string `json:"file_type"`
	MatchMode       string `json:"match_mode"`
	CaseInsensitive bool   `json:"case_insensitive"`
	ContextLines    int    `json:"context_lines"`
	Limit           *int   `json:"limit"`
	MaxResults      *int   `json:"max_results"`
}

func (p *workspaceToolPack) repositorySearch(ctx context.Context, callCtx CallContext, input json.RawMessage) (json.RawMessage, error) {
	var params repositorySearchInput
	if err := decodeStrictWorkspaceInput(input, &params); err != nil {
		return nil, err
	}
	params.Query = strings.TrimSpace(params.Query)
	params.Glob = strings.TrimSpace(params.Glob)
	if params.Query == "" && params.Glob == "" {
		return nil, fmt.Errorf("query or glob is required")
	}
	if params.MatchMode == "" {
		params.MatchMode = "regex"
	}
	if params.MatchMode != "regex" && params.MatchMode != "literal" {
		return nil, fmt.Errorf("match_mode must be regex or literal")
	}
	if params.ContextLines < 0 {
		return nil, fmt.Errorf("context_lines must be nonnegative")
	}
	contextLines := min(params.ContextLines, maxSearchContextLines)
	if params.Limit != nil && params.MaxResults != nil && *params.Limit != *params.MaxResults {
		return nil, fmt.Errorf(`limit and max_results disagree. Supply one limit, for example {"query":"handler","max_results":20}`)
	}
	maxResults := 50
	if params.MaxResults != nil {
		maxResults = *params.MaxResults
	} else if params.Limit != nil {
		maxResults = *params.Limit
	}
	if maxResults == 0 {
		maxResults = 50
	}
	if maxResults < 1 || maxResults > 200 {
		return nil, fmt.Errorf("max_results must be between 1 and 200")
	}
	root, err := requireWorkspaceRootForRepository(callCtx, "repository_search", params.repoSelector())
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	searchRoot := root
	if strings.TrimSpace(params.Path) != "" {
		searchRoot, err = existingRepositoryPath(root, params.Path, false)
		if err != nil {
			return nil, err
		}
	}
	if params.Query == "" {
		return repositoryPathSearch(root, searchRoot, params.Glob, params.FileType, maxResults)
	}
	if rgPath, lookupErr := exec.LookPath("rg"); lookupErr == nil {
		args := []string{"--no-heading", "--line-number", "--color", "never", "--max-columns", "500", "--max-columns-preview",
			"--glob", "!.git", "--glob", "!node_modules", "--glob", "!vendor", "--glob", "!dist", "--glob", "!__pycache__"}
		if params.Glob != "" {
			args = append(args, "--glob", params.Glob)
		}
		if params.FileType == "vue" {
			args = append(args, "--type-add", "vue:*.vue", "--with-filename", "--null", "--no-context-separator")
		}
		if params.FileType != "" {
			args = append(args, "--type", params.FileType)
		}
		if contextLines > 0 {
			args = append(args, "-C", strconv.Itoa(contextLines))
		}
		if params.CaseInsensitive {
			args = append(args, "-i")
		}
		if params.MatchMode == "literal" {
			args = append(args, "-F")
		}
		args = append(args, "--", params.Query, searchRoot)
		timeout, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		out, runErr := exec.CommandContext(timeout, rgPath, args...).CombinedOutput()
		if runErr != nil {
			if exitErr, ok := runErr.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
				return repositorySearchResult("content", nil, false, params.ContextLines), nil
			}
			if timeout.Err() == context.DeadlineExceeded {
				return nil, fmt.Errorf("repository_search timed out after 30s")
			}
			detail := truncateReadRunes(collapseWhitespace(string(out)), maxRipgrepErrorRunes)
			if detail != "" {
				return nil, fmt.Errorf("repository_search failed: %s", detail)
			}
			return nil, fmt.Errorf("repository_search failed: %w", runErr)
		}
		if params.FileType == "vue" {
			lines, truncated := vueSearchLines(root, out, maxResults)
			return repositorySearchResult("content", lines, truncated, params.ContextLines), nil
		}
		textOutput := strings.ReplaceAll(string(out), root+string(os.PathSeparator), "")
		lines := strings.Split(strings.TrimRight(textOutput, "\n"), "\n")
		if len(lines) == 1 && lines[0] == "" {
			lines = nil
		}
		truncated := len(lines) > maxResults
		if truncated {
			lines = lines[:maxResults]
		}
		return repositorySearchResult("content", lines, truncated, params.ContextLines), nil
	}
	return repositoryContentSearch(ctx, root, searchRoot, params, maxResults)
}

// A positive rg --glob or an explicitly named file can override --type.
// Check the NUL-delimited filename before returning a matching or context line.
func vueSearchLines(root string, output []byte, limit int) ([]string, bool) {
	var lines []string
	for len(output) > 0 {
		path, rest, ok := bytes.Cut(output, []byte{0})
		if !ok {
			break
		}
		line, remaining, _ := bytes.Cut(rest, []byte{'\n'})
		output = remaining
		if filepath.Ext(string(path)) != ".vue" {
			continue
		}
		if len(lines) == limit {
			return lines, true
		}
		separator := ":"
		if n := bytes.IndexAny(line, ":-"); n >= 0 && line[n] == '-' {
			separator = "-"
		}
		lines = append(lines, workspaceRelativePath(root, string(path))+separator+string(line))
	}
	return lines, false
}

func repositoryPathSearch(root, searchRoot, glob, fileType string, limit int) (json.RawMessage, error) {
	var matches []string
	truncated := false
	err := filepath.WalkDir(searchRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if entry.IsDir() {
			if excludedWorkspaceDirs[entry.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel := workspaceRelativePath(root, path)
		if (fileType == "vue" && filepath.Ext(rel) != ".vue") || !repositoryGlobMatches(glob, rel) {
			return nil
		}
		matches = append(matches, rel)
		if len(matches) >= limit {
			truncated = true
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("repository_search failed: %w", err)
	}
	sort.Strings(matches)
	return repositorySearchResult("paths", matches, truncated, 0), nil
}

func repositoryContentSearch(ctx context.Context, root, searchRoot string, params repositorySearchInput, limit int) (json.RawMessage, error) {
	contextLines := min(params.ContextLines, maxSearchContextLines)
	pattern := params.Query
	if params.MatchMode == "literal" {
		pattern = regexp.QuoteMeta(pattern)
	}
	if params.CaseInsensitive {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid search pattern: %w", err)
	}
	var results []string
	truncated := false
	err = filepath.WalkDir(searchRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return nil
		}
		if entry.IsDir() {
			if excludedWorkspaceDirs[entry.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel := workspaceRelativePath(root, path)
		if (params.FileType == "vue" && filepath.Ext(rel) != ".vue") || !repositoryGlobMatches(params.Glob, rel) {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil || !info.Mode().IsRegular() || info.Size() > 2*1024*1024 {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil || isBinaryContent(data) {
			return nil
		}
		lines := strings.Split(string(data), "\n")
		for index, line := range lines {
			if !re.MatchString(line) {
				continue
			}
			start, end := index-contextLines, index+contextLines
			if start < 0 {
				start = 0
			}
			if end >= len(lines) {
				end = len(lines) - 1
			}
			for current := start; current <= end; current++ {
				results = append(results, fmt.Sprintf("%s:%d:%s", rel, current+1, lines[current]))
				if len(results) >= limit {
					truncated = true
					return filepath.SkipAll
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("repository_search failed: %w", err)
	}
	return repositorySearchResult("content", results, truncated, params.ContextLines), nil
}

func repositoryGlobMatches(glob, rel string) bool {
	pattern, exclude := strings.CutPrefix(filepath.ToSlash(strings.TrimSpace(glob)), "!")
	return matchRepositoryGlob(pattern, filepath.ToSlash(rel)) != exclude
}

func matchRepositoryGlob(glob, rel string) bool {
	if glob == "" || glob == "**/*" || glob == "*" {
		return true
	}
	if !strings.Contains(glob, "/") {
		matched, _ := filepath.Match(glob, filepath.Base(rel))
		return matched
	}
	quoted := regexp.QuoteMeta(glob)
	quoted = strings.ReplaceAll(quoted, `\*\*`, "__DOUBLE_STAR__")
	quoted = strings.ReplaceAll(quoted, `\*`, `[^/]*`)
	quoted = strings.ReplaceAll(quoted, `\?`, `[^/]`)
	quoted = strings.ReplaceAll(quoted, "__DOUBLE_STAR__/", `(?:.*/)?`)
	quoted = strings.ReplaceAll(quoted, "__DOUBLE_STAR__", `.*`)
	re, err := regexp.Compile("^" + quoted + "$")
	return err == nil && re.MatchString(rel)
}

func repositorySearchResult(kind string, matches []string, truncated bool, requestedContext int) json.RawMessage {
	result := map[string]interface{}{
		"kind": kind, "count": len(matches), "matches": matches, "truncated": truncated,
	}
	if requestedContext > maxSearchContextLines {
		result["requested_context_lines"] = requestedContext
		result["applied_context_lines"] = maxSearchContextLines
	}
	payload, _ := json.Marshal(result)
	return payload
}

type workspaceRepoSelector struct {
	Repository string `json:"repository"`
}

func (s workspaceRepoSelector) repoSelector() string {
	return strings.TrimSpace(s.Repository)
}

func requireWorkspaceRoot(callCtx CallContext, toolName string) (string, error) {
	return requireWorkspaceRootForRepository(callCtx, toolName, "")
}

func requireWorkspaceRootForRepository(callCtx CallContext, toolName, repoSelector string) (string, error) {
	if callCtx.Run == nil || callCtx.Run.WorkspaceLease == nil || strings.TrimSpace(callCtx.Run.WorkspaceLease.RootPath) == "" {
		return "", fmt.Errorf("%s requires a workspace lease with a root path for this run", toolName)
	}
	rootPath := strings.TrimSpace(callCtx.Run.WorkspaceLease.RootPath)
	if strings.TrimSpace(repoSelector) != "" {
		selector := normalizeRepositorySelector(repoSelector)
		selectedRoot, ok := repositoryRootForSelector(callCtx.Run.WorkspaceLease, selector)
		if !ok {
			return "", fmt.Errorf("%s repository %q is not checked out for this run. %s", toolName, strings.TrimSpace(repoSelector), repositorySelectorHint(callCtx.Run.WorkspaceLease))
		}
		rootPath = selectedRoot
	}
	root, err := filepath.Abs(rootPath)
	if err != nil {
		return "", fmt.Errorf("%s workspace path is invalid: %w", toolName, err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", fmt.Errorf("%s workspace is unavailable: %w", toolName, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s workspace path is not a directory", toolName)
	}
	return root, nil
}

func normalizeRepositorySelector(value string) string {
	value = strings.TrimSpace(strings.ToLower(value))
	value = strings.Trim(value, "/")
	return value
}

func repositoryRootForSelector(lease *agentcore.WorkspaceLease, selector string) (string, bool) {
	if lease == nil || selector == "" {
		return "", false
	}
	if repositoryLeaseMatchesSelector(lease, selector) {
		return strings.TrimSpace(lease.RootPath), true
	}
	for key, raw := range repositoryWorkspaceEntries(lease) {
		entry, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if normalizeRepositorySelector(key) == selector || repositoryWorkspaceEntryMatchesSelector(entry, selector) {
			root := stringFromAnyMap(entry, "root_path")
			if root != "" {
				return root, true
			}
		}
	}
	return "", false
}

func repositoryLeaseMatchesSelector(lease *agentcore.WorkspaceLease, selector string) bool {
	if lease == nil {
		return false
	}
	meta := lease.Metadata
	for _, key := range []string{"repo_alias", "repository_id", "repo_full_name", "clone_url"} {
		if normalizeRepositorySelector(stringFromAnyMap(meta, key)) == selector {
			return true
		}
	}
	return false
}

func repositoryWorkspaceEntryMatchesSelector(entry map[string]interface{}, selector string) bool {
	for _, key := range []string{"alias", "repo_alias", "repository_id", "repo_full_name", "clone_url"} {
		if normalizeRepositorySelector(stringFromAnyMap(entry, key)) == selector {
			return true
		}
	}
	if metadata, ok := entry["metadata"].(map[string]interface{}); ok {
		for _, key := range []string{"repo_alias", "repository_id", "repo_full_name", "clone_url"} {
			if normalizeRepositorySelector(stringFromAnyMap(metadata, key)) == selector {
				return true
			}
		}
	}
	return false
}

func repositoryWorkspaceEntries(lease *agentcore.WorkspaceLease) map[string]interface{} {
	if lease == nil || lease.Metadata == nil {
		return nil
	}
	raw, ok := lease.Metadata["repository_workspaces"]
	if !ok {
		return nil
	}
	entries, _ := raw.(map[string]interface{})
	return entries
}

func safeWorkspacePath(root, relPath string) (string, error) {
	root, _, absPath, err := cleanWorkspacePath(root, relPath)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, absPath)
	if err != nil {
		return "", err
	}
	current := root
	if rel != "." {
		for _, component := range strings.Split(rel, string(os.PathSeparator)) {
			current = filepath.Join(current, component)
			info, lstatErr := os.Lstat(current)
			if os.IsNotExist(lstatErr) {
				break
			}
			if lstatErr != nil {
				return "", fmt.Errorf("inspect workspace path %s: %w", relPath, lstatErr)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("workspace mutation path must not contain symlinks: %s", relPath)
			}
		}
	}
	return absPath, nil
}

func cleanWorkspacePath(root, relPath string) (string, string, string, error) {
	displayPath := displayReadPath(relPath, maxReadDisplayedPathRunes)
	if strings.ContainsRune(relPath, 0) {
		return "", "", "", fmt.Errorf("path contains a NUL byte")
	}
	if filepath.IsAbs(relPath) {
		return "", "", "", fmt.Errorf("absolute paths are not allowed: %s", displayPath)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return "", "", "", err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", "", fmt.Errorf("resolve workspace root: %w", err)
	}
	cleanPath := filepath.Clean(relPath)
	absPath, err := filepath.Abs(filepath.Join(root, cleanPath))
	if err != nil {
		return "", "", "", err
	}
	rel, err := filepath.Rel(root, absPath)
	if err != nil {
		return "", "", "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", "", "", fmt.Errorf("path traversal not allowed: %s", displayPath)
	}
	return root, filepath.ToSlash(rel), absPath, nil
}

func (p *workspaceToolPack) recordFileReads(callCtx CallContext, windows ...*readFileWindow) {
	state := p.fileState(callCtx)
	if state == nil || len(windows) == 0 {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	for _, window := range windows {
		if window == nil || window.FileInfo == nil || strings.TrimSpace(window.AbsPath) == "" {
			continue
		}
		candidate := workspaceToolFileObservation{
			LastReadAt:     time.Now().UTC(),
			FileInfo:       window.FileInfo,
			ContentSHA256:  window.ContentSHA256,
			RawComplete:    window.RawComplete,
			SeenRanges:     append([]workspaceReadLineRange(nil), window.SeenRanges...),
			BoundarySHA256: cloneReadBoundaryHashes(window.BoundarySHA256),
			TotalLines:     window.TotalLines,
			TotalKnown:     window.TotalLinesKnown,
			ReadVia:        window.Via,
		}
		state.reads[window.AbsPath] = mergeFileObservation(state.reads[window.AbsPath], candidate)
	}
}

func mergeFileObservation(existing, candidate workspaceToolFileObservation) workspaceToolFileObservation {
	if existing.FileInfo == nil || !sameWorkspaceFileVersion(existing.FileInfo, candidate.FileInfo) {
		candidate.Complete = observationIsComplete(candidate)
		return candidate
	}
	if existing.ContentSHA256 != "" && candidate.ContentSHA256 != "" && existing.ContentSHA256 != candidate.ContentSHA256 {
		candidate.Complete = observationIsComplete(candidate)
		return candidate
	}
	compatible, boundaryCompared := readObservationBoundariesMatch(existing.BoundarySHA256, candidate.BoundarySHA256)
	if !compatible {
		candidate.Complete = observationIsComplete(candidate)
		return candidate
	}
	if !boundaryCompared && existing.Complete && candidate.ContentSHA256 == "" {
		return existing
	}
	if !boundaryCompared && len(existing.SeenRanges) > 0 && len(candidate.SeenRanges) > 0 {
		candidate.Complete = observationIsComplete(candidate)
		return candidate
	}
	merged := existing
	merged.LastReadAt = candidate.LastReadAt
	merged.FileInfo = candidate.FileInfo
	if candidate.ContentSHA256 != "" {
		merged.ContentSHA256 = candidate.ContentSHA256
	}
	merged.RawComplete = existing.RawComplete || candidate.RawComplete
	merged.SeenRanges = mergeReadLineRanges(existing.SeenRanges, candidate.SeenRanges)
	merged.BoundarySHA256 = mergeReadBoundaryHashes(existing.BoundarySHA256, candidate.BoundarySHA256)
	if candidate.TotalKnown {
		merged.TotalKnown = true
		merged.TotalLines = candidate.TotalLines
	}
	if candidate.ReadVia != "" {
		merged.ReadVia = candidate.ReadVia
	}
	merged.Complete = observationIsComplete(merged)
	return merged
}

func cloneReadBoundaryHashes(input map[int]string) map[int]string {
	if len(input) == 0 {
		return nil
	}
	cloned := make(map[int]string, len(input))
	for line, digest := range input {
		cloned[line] = digest
	}
	return cloned
}

func readObservationBoundariesMatch(left, right map[int]string) (compatible, compared bool) {
	for line, leftDigest := range left {
		rightDigest, ok := right[line]
		if !ok {
			continue
		}
		compared = true
		if leftDigest != rightDigest {
			return false, true
		}
	}
	return true, compared
}

func mergeReadBoundaryHashes(left, right map[int]string) map[int]string {
	merged := cloneReadBoundaryHashes(left)
	if merged == nil && len(right) > 0 {
		merged = make(map[int]string, len(right))
	}
	for line, digest := range right {
		merged[line] = digest
	}
	return merged
}

func mergeReadLineRanges(left, right []workspaceReadLineRange) []workspaceReadLineRange {
	all := make([]workspaceReadLineRange, 0, len(left)+len(right))
	all = append(all, left...)
	all = append(all, right...)
	if len(all) == 0 {
		return nil
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Start == all[j].Start {
			return all[i].End < all[j].End
		}
		return all[i].Start < all[j].Start
	})
	merged := make([]workspaceReadLineRange, 0, len(all))
	for _, item := range all {
		merged = appendReadLineRange(merged, item.Start, item.End)
	}
	return merged
}

func observationIsComplete(observation workspaceToolFileObservation) bool {
	if observation.ContentSHA256 == "" {
		return false
	}
	if observation.RawComplete {
		return true
	}
	return observation.TotalKnown && observation.TotalLines > 0 && len(observation.SeenRanges) == 1 &&
		observation.SeenRanges[0].Start == 1 && observation.SeenRanges[0].End >= observation.TotalLines
}

func (p *workspaceToolPack) recordFileWrite(ctx context.Context, callCtx CallContext, absPath, via string) {
	state := p.fileState(callCtx)
	if state == nil {
		return
	}
	info, err := os.Lstat(absPath)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	state.mu.Lock()
	obs := state.reads[absPath]
	complete := obs.Complete
	if obs.FileInfo == nil {
		complete = true
	}
	state.mu.Unlock()
	contentHash := ""
	if complete {
		var hashedInfo os.FileInfo
		contentHash, hashedInfo, err = hashWorkspaceFile(ctx, absPath, info)
		if err != nil {
			complete = false
			contentHash = ""
		} else {
			info = hashedInfo
		}
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	obs.LastReadAt = time.Now().UTC()
	obs.FileInfo = info
	obs.ContentSHA256 = contentHash
	obs.Complete = complete
	obs.RawComplete = complete
	if complete {
		obs.SeenRanges = nil
		obs.BoundarySHA256 = nil
		obs.TotalKnown = false
		obs.TotalLines = 0
	}
	if obs.ReadVia == "" {
		obs.ReadVia = via
	}
	state.reads[absPath] = obs
}

func (p *workspaceToolPack) validateFileMutation(
	ctx context.Context,
	callCtx CallContext,
	root,
	absPath string,
	requireComplete bool,
) error {
	info, err := os.Lstat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat file before edit: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("path is not a regular file: %s", relativeWorkspaceToolPath(root, absPath))
	}
	state := p.fileState(callCtx)
	if state == nil {
		return nil
	}
	state.mu.Lock()
	obs, ok := state.reads[absPath]
	state.mu.Unlock()
	if !ok {
		return fmt.Errorf("must read %s before modifying it; use read_files first", relativeWorkspaceToolPath(root, absPath))
	}
	if requireComplete && !obs.Complete {
		return fmt.Errorf(
			"only part of %s has been read; continue from the reported offset_line before full replacement or deletion, or use edit_file/apply_patch for a targeted change",
			relativeWorkspaceToolPath(root, absPath),
		)
	}
	if !sameWorkspaceFileVersion(obs.FileInfo, info) {
		return fmt.Errorf(
			"refusing to modify %s because it changed since the last %s call; re-read the file and try again",
			relativeWorkspaceToolPath(root, absPath),
			obs.ReadVia,
		)
	}
	if requireComplete && obs.ContentSHA256 != "" {
		currentHash, currentInfo, hashErr := hashWorkspaceFile(ctx, absPath, info)
		if hashErr != nil {
			return fmt.Errorf("fingerprint %s before modification: %w", relativeWorkspaceToolPath(root, absPath), hashErr)
		}
		if currentHash != obs.ContentSHA256 || !sameWorkspaceFileVersion(info, currentInfo) {
			return fmt.Errorf(
				"refusing to modify %s because its content changed since the last %s call; re-read the file and try again",
				relativeWorkspaceToolPath(root, absPath),
				obs.ReadVia,
			)
		}
	}
	return nil
}

func relativeWorkspaceToolPath(root, absPath string) string {
	rel, err := filepath.Rel(root, absPath)
	if err != nil {
		return absPath
	}
	return rel
}

func isBinaryContent(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return true
	}
	sniff := data
	if len(sniff) > 512 {
		sniff = sniff[:512]
	}
	ct := http.DetectContentType(sniff)
	return !strings.HasPrefix(ct, "text/") && ct != "application/json" && ct != "application/xml"
}

func workspaceToolText(text string) json.RawMessage {
	payload, _ := json.Marshal(text)
	return payload
}
