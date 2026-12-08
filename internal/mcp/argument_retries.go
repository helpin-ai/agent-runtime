package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/helpin-ai/agent-runtime/internal/tools"
)

type argumentRetriesKey struct{}

// WithArgumentRetryGuard scopes provider-reported argument rejections to one
// model execution. A fresh turn can use the same tool and arguments again.
func WithArgumentRetryGuard(ctx context.Context) context.Context {
	return context.WithValue(ctx, argumentRetriesKey{}, new(sync.Map))
}

type argumentAttempt struct {
	mu        sync.Mutex
	rejection string
}

func callProviderTool(ctx context.Context, provider ToolProvider, exposedName, remoteName string, input json.RawMessage, meta tools.CommandExecutionContext) (*CallResult, error) {
	attempts, guarded := ctx.Value(argumentRetriesKey{}).(*sync.Map)
	if !guarded {
		return provider.CallTool(ctx, remoteName, input, meta)
	}
	key := struct {
		tool string
		args [sha256.Size]byte
	}{exposedName, argumentDigest(input)}
	entry, _ := attempts.LoadOrStore(key, new(argumentAttempt))
	attempt := entry.(*argumentAttempt)
	// Parallel calls with identical arguments must observe the first rejection.
	// Other calls use independent locks, and successful calls are never replayed.
	attempt.mu.Lock()
	defer attempt.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if attempt.rejection != "" {
		return nil, fmt.Errorf("Skipped an unchanged call. Correct the arguments before retrying. %s", attempt.rejection)
	}
	result, err := provider.CallTool(ctx, remoteName, input, meta)
	if err == nil && result != nil && result.IsError {
		var details struct {
			Code string `json:"error_code"`
		}
		if json.Unmarshal(result.StructuredContent, &details) == nil && details.Code == "invalid_tool_arguments" {
			attempt.rejection = joinContentText(result.Content)
			if attempt.rejection == "" {
				attempt.rejection = "The provider rejected the arguments."
			}
		}
	}
	return result, err
}

func argumentDigest(input json.RawMessage) [sha256.Size]byte {
	// Normalize object key order and whitespace without rounding large integers.
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	var value any
	if json.Valid(input) && decoder.Decode(&value) == nil {
		input, _ = json.Marshal(value)
	}
	return sha256.Sum256(input)
}
