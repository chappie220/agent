package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/provider"
	"github.com/local/new-agent/internal/store"
)

const MaxToolOutputBytes = 32 * 1024

type ToolContext struct {
	SessionID string
	TaskID    string
	RunID     string
	StepID    string
	ActionID  string
	Store     *store.Store
	WorkDir   string
}

type ToolResult struct {
	Output      string   `json:"output"`
	ArtifactIDs []string `json:"artifact_ids,omitempty"`
	Verified    bool     `json:"verified,omitempty"`
	Heavy       bool     `json:"heavy,omitempty"`
	SubtaskID   string   `json:"subtask_id,omitempty"`
}

type Tool interface {
	Definition() provider.ToolDef
	IsHeavy() bool
	Execute(ctx context.Context, tc ToolContext, argsJSON string) (ToolResult, error)
}

type Runner struct {
	store          *store.Store
	workspaceDir   string
	mu             sync.RWMutex
	tools          map[string]Tool
	heavySemaphore chan struct{}
}

func NewRunner(st *store.Store, workspaceDir string, maxHeavy int) (*Runner, error) {
	if maxHeavy <= 0 {
		maxHeavy = 1
	}
	absWs, err := filepath.Abs(workspaceDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absWs, 0o750); err != nil {
		return nil, err
	}
	r := &Runner{
		store:          st,
		workspaceDir:   absWs,
		tools:          make(map[string]Tool),
		heavySemaphore: make(chan struct{}, maxHeavy),
	}
	r.Register(&fileReadTool{ws: absWs})
	r.Register(&fileWriteTool{ws: absWs})
	r.Register(&fileSearchTool{ws: absWs})
	r.Register(&execCmdTool{ws: absWs})
	r.Register(&httpFetchTool{})
	r.Register(&verifyFileTool{ws: absWs})
	return r, nil
}

func (r *Runner) Register(t Tool) {
	def := t.Definition()
	r.mu.Lock()
	r.tools[def.Name] = t
	r.mu.Unlock()
}

func (r *Runner) UnregisterPrefix(prefix string) {
	r.mu.Lock()
	for name := range r.tools {
		if strings.HasPrefix(name, prefix) {
			delete(r.tools, name)
		}
	}
	r.mu.Unlock()
}

func (r *Runner) Definitions() []provider.ToolDef {
	r.mu.RLock()
	defs := make([]provider.ToolDef, 0, len(r.tools))
	for _, t := range r.tools {
		defs = append(defs, t.Definition())
	}
	r.mu.RUnlock()
	sort.Slice(defs, func(i, j int) bool {
		return defs[i].Name < defs[j].Name
	})
	return defs
}

func (r *Runner) WorkspaceDir() string { return r.workspaceDir }

func (r *Runner) Run(ctx context.Context, tc ToolContext, actionID, toolName, argsJSON string) (domain.ToolInvocation, ToolResult, error) {
	r.mu.RLock()
	t, ok := r.tools[toolName]
	r.mu.RUnlock()
	if !ok {
		return domain.ToolInvocation{}, ToolResult{}, fmt.Errorf("unknown tool %q", toolName)
	}
	tc.ActionID = actionID
	tc.Store = r.store
	tc.WorkDir = r.workspaceDir

	inv, existing, err := r.store.RecordInvocationIntent(ctx, domain.ToolInvocation{
		ActionID:  actionID,
		TaskID:    tc.TaskID,
		RunID:     tc.RunID,
		StepID:    tc.StepID,
		ToolName:  toolName,
		ArgsJSON:  argsJSON,
	})
	if err != nil {
		return domain.ToolInvocation{}, ToolResult{}, err
	}
	if existing != nil {
		if existing.Status == domain.InvocationSucceeded {
			var res ToolResult
			_ = json.Unmarshal([]byte(existing.ResultJSON), &res)
			return *existing, res, nil
		}
		return *existing, ToolResult{}, fmt.Errorf("invocation %s requires reconciliation (status=%s)", existing.ActionID, existing.Status)
	}

	if t.IsHeavy() {
		select {
		case r.heavySemaphore <- struct{}{}:
			defer func() { <-r.heavySemaphore }()
		case <-ctx.Done():
			_ = r.store.CompleteInvocation(context.Background(), inv.ID, domain.InvocationCancelled, "", ctx.Err().Error(), nil)
			return inv, ToolResult{}, ctx.Err()
		}
	}

	execCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	res, execErr := t.Execute(execCtx, tc, argsJSON)
	if len(res.Output) > MaxToolOutputBytes {
		res.Output = res.Output[:MaxToolOutputBytes] + "\n...[truncated]"
	}
	rawRes, _ := json.Marshal(res)
	if execErr != nil {
		status := domain.InvocationFailed
		if errors.Is(execErr, context.Canceled) {
			status = domain.InvocationCancelled
		}
		_ = r.store.CompleteInvocation(context.Background(), inv.ID, status, string(rawRes), execErr.Error(), res.ArtifactIDs)
		inv.Status = status
		inv.Error = execErr.Error()
		return inv, res, execErr
	}

	if err := r.store.CompleteInvocation(context.Background(), inv.ID, domain.InvocationSucceeded, string(rawRes), "", res.ArtifactIDs); err != nil {
		return inv, res, err
	}
	inv.Status = domain.InvocationSucceeded
	inv.ResultJSON = string(rawRes)
	inv.ArtifactIDs = res.ArtifactIDs
	return inv, res, nil
}

func resolveSafePath(ws, rel string) (string, error) {
	if rel == "" {
		return ws, nil
	}
	clean := filepath.Clean(rel)
	var target string
	if filepath.IsAbs(clean) {
		target = clean
	} else {
		target = filepath.Join(ws, clean)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	relToWs, err := filepath.Rel(ws, absTarget)
	if err != nil || relToWs == ".." || strings.HasPrefix(relToWs, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes workspace %q", rel, ws)
	}
	return absTarget, nil
}

type fileReadTool struct{ ws string }

func (t *fileReadTool) IsHeavy() bool { return false }
func (t *fileReadTool) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name:        "file_read",
		Description: "Read a UTF-8 text file inside the workspace.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Relative path inside workspace"},
			},
			"required": []string{"path"},
		},
	}
}
func (t *fileReadTool) Execute(_ context.Context, _ ToolContext, argsJSON string) (ToolResult, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	p, err := resolveSafePath(t.ws, args.Path)
	if err != nil {
		return ToolResult{}, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ToolResult{}, err
	}
	return ToolResult{Output: string(b)}, nil
}

type fileWriteTool struct{ ws string }

func (t *fileWriteTool) IsHeavy() bool { return false }
func (t *fileWriteTool) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name:        "file_write",
		Description: "Write a file inside the workspace and register it as a task artifact.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string", "description": "Relative path inside workspace"},
				"content": map[string]any{"type": "string", "description": "File contents"},
			},
			"required": []string{"path", "content"},
		},
	}
}
func (t *fileWriteTool) Execute(ctx context.Context, tc ToolContext, argsJSON string) (ToolResult, error) {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	p, err := resolveSafePath(t.ws, args.Path)
	if err != nil {
		return ToolResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return ToolResult{}, err
	}
	data := []byte(args.Content)
	if err := os.WriteFile(p, data, 0o640); err != nil {
		return ToolResult{}, err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	var artIDs []string
	if tc.Store != nil {
		art, err := tc.Store.RegisterExistingArtifact(ctx, tc.TaskID, tc.RunID, "", filepath.Base(p), "file", p, digest, int64(len(data)), "text/plain; charset=utf-8", false)
		if err == nil {
			artIDs = append(artIDs, art.ID)
		}
	}
	return ToolResult{
		Output:      fmt.Sprintf("wrote %d bytes to %s (sha256=%s)", len(data), args.Path, digest[:12]),
		ArtifactIDs: artIDs,
	}, nil
}

type fileSearchTool struct{ ws string }

func (t *fileSearchTool) IsHeavy() bool { return false }
func (t *fileSearchTool) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name:        "file_search",
		Description: "Search file names and text occurrences inside the workspace.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Substring to search for"},
			},
			"required": []string{"query"},
		},
	}
}
func (t *fileSearchTool) Execute(ctx context.Context, _ ToolContext, argsJSON string) (ToolResult, error) {
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	var matches []string
	err := filepath.WalkDir(t.ws, func(path string, d os.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(t.ws, path)
		if strings.Contains(rel, args.Query) {
			matches = append(matches, rel)
		}
		info, ierr := d.Info()
		if ierr == nil && info.Size() <= 256*1024 {
			if b, rerr := os.ReadFile(path); rerr == nil && strings.Contains(string(b), args.Query) {
				matches = append(matches, fmt.Sprintf("%s (content match)", rel))
			}
		}
		if len(matches) >= 50 {
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return ToolResult{}, err
	}
	if len(matches) == 0 {
		return ToolResult{Output: "no matches found"}, nil
	}
	return ToolResult{Output: strings.Join(matches, "\n")}, nil
}

type execCmdTool struct{ ws string }

func (t *execCmdTool) IsHeavy() bool { return true }
func (t *execCmdTool) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name:        "exec_cmd",
		Description: "Run a controlled command inside the workspace with timeout and output limits (not an OS sandbox).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{"type": "string", "description": "Command binary name"},
				"args":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
			"required": []string{"command"},
		},
	}
}
func (t *execCmdTool) Execute(ctx context.Context, tc ToolContext, argsJSON string) (ToolResult, error) {
	var args struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	if strings.TrimSpace(args.Command) == "" {
		return ToolResult{}, fmt.Errorf("empty command")
	}
	cmd := exec.CommandContext(ctx, args.Command, args.Args...)
	cmd.Dir = t.ws
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	out := buf.String()
	var artIDs []string
	if tc.Store != nil && len(out) > 0 {
		if art, aerr := tc.Store.SaveArtifactBytes(ctx, tc.TaskID, tc.RunID, "exec.log", "command_log", "text/plain", []byte(out), err == nil); aerr == nil {
			artIDs = append(artIDs, art.ID)
		}
	}
	if err != nil {
		return ToolResult{Output: out, ArtifactIDs: artIDs, Heavy: true}, fmt.Errorf("command failed: %w\n%s", err, out)
	}
	return ToolResult{Output: out, ArtifactIDs: artIDs, Verified: true, Heavy: true}, nil
}

type httpFetchTool struct{}

func (t *httpFetchTool) IsHeavy() bool { return false }
func (t *httpFetchTool) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name:        "http_fetch",
		Description: "Fetch an HTTP/HTTPS URL (GET) and return bounded text content.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url": map[string]any{"type": "string"},
			},
			"required": []string{"url"},
		},
	}
}
func (t *httpFetchTool) Execute(ctx context.Context, _ ToolContext, argsJSON string) (ToolResult, error) {
	var args struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	if !strings.HasPrefix(args.URL, "http://") && !strings.HasPrefix(args.URL, "https://") {
		return ToolResult{}, fmt.Errorf("only http/https URLs are supported")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, args.URL, nil)
	if err != nil {
		return ToolResult{}, err
	}
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return ToolResult{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxToolOutputBytes))
	if err != nil {
		return ToolResult{}, err
	}
	return ToolResult{Output: fmt.Sprintf("HTTP %d\n%s", resp.StatusCode, string(body))}, nil
}

type verifyFileTool struct{ ws string }

func (t *verifyFileTool) IsHeavy() bool { return false }
func (t *verifyFileTool) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name:        "verify_file",
		Description: "Verify that a workspace file exists, is non-empty, optionally contains required substring, and record verified artifact evidence.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":     map[string]any{"type": "string"},
				"contains": map[string]any{"type": "string"},
			},
			"required": []string{"path"},
		},
	}
}
func (t *verifyFileTool) Execute(ctx context.Context, tc ToolContext, argsJSON string) (ToolResult, error) {
	var args struct {
		Path     string `json:"path"`
		Contains string `json:"contains"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	p, err := resolveSafePath(t.ws, args.Path)
	if err != nil {
		return ToolResult{}, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ToolResult{}, fmt.Errorf("verification failed: %w", err)
	}
	if len(b) == 0 {
		return ToolResult{}, fmt.Errorf("verification failed: %s is empty", args.Path)
	}
	if args.Contains != "" && !strings.Contains(string(b), args.Contains) {
		return ToolResult{}, fmt.Errorf("verification failed: %s does not contain %q", args.Path, args.Contains)
	}
	sum := sha256.Sum256(b)
	digest := hex.EncodeToString(sum[:])
	var artIDs []string
	if tc.Store != nil {
		art, aerr := tc.Store.RegisterExistingArtifact(ctx, tc.TaskID, tc.RunID, "", filepath.Base(p), "verification", p, digest, int64(len(b)), "text/plain; charset=utf-8", true)
		if aerr == nil {
			artIDs = append(artIDs, art.ID)
		}
	}
	return ToolResult{
		Output:      fmt.Sprintf("VERIFIED %s (%d bytes, sha256=%s)", args.Path, len(b), digest[:12]),
		ArtifactIDs: artIDs,
		Verified:    true,
	}, nil
}
