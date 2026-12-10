package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/provider"
	"github.com/local/new-agent/internal/store"
)

const (
	defaultExecTimeout       = 30 * time.Second
	defaultExecCaptureBytes  = 64 * 1024
	defaultExecDrainLimit    = 256 * 1024
	defaultExecArtifactBytes = 64 * 1024
	maxToolErrorBytes        = 4 * 1024
)

type execCmdTool struct {
	ws               string
	mu               sync.RWMutex
	timeout          time.Duration
	maxCaptureBytes  int
	maxDrainBytes    int
	maxArtifactBytes int
}

func newExecCmdTool(ws string) *execCmdTool {
	return &execCmdTool{
		ws:               ws,
		timeout:          defaultExecTimeout,
		maxCaptureBytes:  defaultExecCaptureBytes,
		maxDrainBytes:    defaultExecDrainLimit,
		maxArtifactBytes: defaultExecArtifactBytes,
	}
}

func (t *execCmdTool) setLimits(timeout time.Duration, maxCapture, maxDrain int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if timeout > 0 {
		t.timeout = timeout
	}
	if maxCapture > 0 {
		t.maxCaptureBytes = maxCapture
		if t.maxArtifactBytes > maxCapture {
			t.maxArtifactBytes = maxCapture
		}
	}
	if maxDrain > 0 {
		t.maxDrainBytes = maxDrain
	}
}

func (t *execCmdTool) limits() (time.Duration, int, int, int) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	timeout := t.timeout
	if timeout <= 0 {
		timeout = defaultExecTimeout
	}
	capBytes := t.maxCaptureBytes
	if capBytes <= 0 {
		capBytes = defaultExecCaptureBytes
	}
	drainBytes := t.maxDrainBytes
	if drainBytes <= 0 {
		drainBytes = defaultExecDrainLimit
	}
	artBytes := t.maxArtifactBytes
	if artBytes <= 0 {
		artBytes = defaultExecArtifactBytes
	}
	return timeout, capBytes, drainBytes, artBytes
}

func (t *execCmdTool) IsHeavy() bool { return true }

func (t *execCmdTool) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name:        "exec_cmd",
		Description: "Run a controlled command inside the workspace with strict timeout, output caps, process-group cleanup, and minimal environment (not an OS sandbox).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command":   map[string]any{"type": "string", "description": "Command binary name"},
				"args":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"criterion": map[string]any{"type": "string", "description": "Optional exact test_result acceptance criterion; the command must exactly match its server-side target"},
			},
			"required": []string{"command"},
		},
	}
}

// boundedDrainWriter captures up to captureCap bytes while continuing to drain
// incoming pipe data so child processes never deadlock on full pipes. When total
// written bytes across the shared counter exceed drainLimit, onOverLimit fires once.
type boundedDrainWriter struct {
	mu           *sync.Mutex
	buf          bytes.Buffer
	captureCap   int
	truncated    bool
	totalDrained *int64
	drainLimit   int64
	overLimit    *bool
	onOverLimit  func()
}

func (w *boundedDrainWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if len(p) == 0 {
		return 0, nil
	}

	remaining := w.captureCap - w.buf.Len()
	if remaining > 0 {
		if len(p) <= remaining {
			_, _ = w.buf.Write(p)
		} else {
			_, _ = w.buf.Write(p[:remaining])
			w.truncated = true
		}
	} else {
		w.truncated = true
	}

	*w.totalDrained += int64(len(p))
	if *w.totalDrained > w.drainLimit && !*w.overLimit {
		*w.overLimit = true
		if w.onOverLimit != nil {
			go w.onOverLimit()
		}
	}
	return len(p), nil
}

func (w *boundedDrainWriter) snapshot() (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String(), w.truncated
}

// minimalExecEnv builds a strictly allowlisted child environment for exec_cmd.
// API keys, proxy credentials, pairing codes, auth secrets, and Telegram tokens
// are NEVER inherited by child processes.
func minimalExecEnv(ws string) []string {
	pathVal := os.Getenv("PATH")
	if strings.TrimSpace(pathVal) == "" {
		pathVal = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	env := []string{
		"PATH=" + pathVal,
		"HOME=" + ws,
		"PWD=" + ws,
		"TERM=dumb",
	}
	for _, k := range []string{"TMPDIR", "LANG", "LC_ALL", "TZ"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

func truncateBytesWithMarker(s string, maxBytes int, marker string) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes - len(marker)
	if cut < 0 {
		cut = 0
	}
	return s[:cut] + marker
}

func (t *execCmdTool) Execute(ctx context.Context, tc ToolContext, argsJSON string) (ToolResult, error) {
	var args struct {
		Command   string   `json:"command"`
		Args      []string `json:"args"`
		Criterion string   `json:"criterion"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	if strings.TrimSpace(args.Command) == "" {
		return ToolResult{}, fmt.Errorf("empty command")
	}
	var testRule *domain.AcceptanceRule
	if strings.TrimSpace(args.Criterion) != "" {
		if tc.Store == nil || strings.TrimSpace(tc.TaskID) == "" {
			return ToolResult{}, fmt.Errorf("test_result verification requires a task store context")
		}
		rules, err := tc.Store.ListAcceptanceRules(ctx, tc.TaskID)
		if err != nil {
			return ToolResult{}, fmt.Errorf("load server-side acceptance rules: %w", err)
		}
		rule, ok := domain.MatchAcceptanceRule(rules, args.Criterion)
		if !ok || rule.Kind != domain.RuleTestResult {
			return ToolResult{}, fmt.Errorf("criterion must exactly match a server-side test_result acceptance rule")
		}
		argv := append([]string{args.Command}, args.Args...)
		for _, arg := range argv {
			if strings.ContainsAny(arg, " \t\r\n") {
				return ToolResult{}, fmt.Errorf("test_result command arguments must be individual whitespace-free tokens")
			}
		}
		if strings.Join(argv, " ") != rule.ExpectedValue {
			return ToolResult{}, fmt.Errorf("executed command does not match server-side test_result target %q", rule.ExpectedValue)
		}
		testRule = &rule
	}

	timeout, capBytes, drainBytes, artBytes := t.limits()
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.Command(args.Command, args.Args...)
	cmd.Dir = t.ws
	cmd.Env = minimalExecEnv(t.ws)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var (
		sharedMu      sync.Mutex
		totalDrained  int64
		overLimit     bool
		killOnce      sync.Once
		startFinished = make(chan struct{})
	)

	terminate := func() {
		killOnce.Do(func() {
			cancel()
			// os/exec may start its stdout/stderr copy goroutines before Start returns.
			// Wait until Start has published cmd.Process so an immediate output-limit hit
			// cannot consume killOnce before the child can actually be signalled.
			<-startFinished
			killProcessGroup(cmd)
		})
	}

	stdoutW := &boundedDrainWriter{
		mu:           &sharedMu,
		captureCap:   capBytes,
		totalDrained: &totalDrained,
		drainLimit:   int64(drainBytes),
		overLimit:    &overLimit,
		onOverLimit:  terminate,
	}
	stderrW := &boundedDrainWriter{
		mu:           &sharedMu,
		captureCap:   capBytes,
		totalDrained: &totalDrained,
		drainLimit:   int64(drainBytes),
		overLimit:    &overLimit,
		onOverLimit:  terminate,
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	if err := cmd.Start(); err != nil {
		return ToolResult{Heavy: true}, fmt.Errorf("command start failed: %s", truncateBytesWithMarker(err.Error(), maxToolErrorBytes, "...[truncated]"))
	}
	close(startFinished)

	doneWatch := make(chan struct{})
	go func() {
		select {
		case <-cmdCtx.Done():
			terminate()
		case <-doneWatch:
		}
	}()

	waitErr := cmd.Wait()
	close(doneWatch)
	// Ensure no surviving background grandchildren remain in the process group.
	killProcessGroup(cmd)

	outStr, outTrunc := stdoutW.snapshot()
	errStr, errTrunc := stderrW.snapshot()

	sharedMu.Lock()
	hitOverLimit := overLimit
	drainedTotal := totalDrained
	sharedMu.Unlock()

	var combined strings.Builder
	if outStr != "" {
		combined.WriteString(outStr)
		if outTrunc {
			combined.WriteString("\n...[stdout truncated]")
		}
	}
	if errStr != "" {
		if combined.Len() > 0 && !strings.HasSuffix(combined.String(), "\n") {
			combined.WriteString("\n")
		}
		combined.WriteString(errStr)
		if errTrunc {
			combined.WriteString("\n...[stderr truncated]")
		}
	}

	boundedCombined := truncateBytesWithMarker(combined.String(), capBytes, "\n...[output truncated]")
	toolOut := truncateBytesWithMarker(boundedCombined, MaxToolOutputBytes, "\n...[truncated]")

	var artIDs []string
	if tc.Store != nil && len(boundedCombined) > 0 {
		artData := []byte(truncateBytesWithMarker(boundedCombined, artBytes, "\n...[log truncated]"))
		if art, aerr := tc.Store.SaveArtifactBytes(context.Background(), tc.TaskID, tc.RunID, "exec.log", "command_log", "text/plain", artData, false); aerr == nil {
			artIDs = append(artIDs, art.ID)
		}
	}

	if hitOverLimit {
		msg := fmt.Sprintf("command output limit exceeded (drained %d bytes > limit %d bytes); process group terminated", drainedTotal, drainBytes)
		return ToolResult{Output: toolOut, ArtifactIDs: artIDs, Heavy: true}, errors.New(truncateBytesWithMarker(msg, maxToolErrorBytes, "...[truncated]"))
	}
	if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) {
		msg := fmt.Sprintf("command timed out after %s; process group terminated", timeout)
		return ToolResult{Output: toolOut, ArtifactIDs: artIDs, Heavy: true}, errors.New(truncateBytesWithMarker(msg, maxToolErrorBytes, "...[truncated]"))
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return ToolResult{Output: toolOut, ArtifactIDs: artIDs, Heavy: true}, context.Canceled
	}
	if waitErr != nil {
		errMsg := fmt.Sprintf("command failed: %v", waitErr)
		if boundedCombined != "" {
			errMsg += "\n" + boundedCombined
		}
		return ToolResult{Output: toolOut, ArtifactIDs: artIDs, Heavy: true}, errors.New(truncateBytesWithMarker(errMsg, maxToolErrorBytes, "...[truncated]"))
	}
	if testRule != nil {
		outputSum := sha256.Sum256([]byte(boundedCombined))
		art, _, recordErr := tc.Store.RecordTestResultEvidence(ctx, testRule.RawText, store.TestResultPayload{
			TaskID:       tc.TaskID,
			RunID:        tc.RunID,
			Target:       testRule.ExpectedValue,
			Command:      args.Command,
			Args:         append([]string(nil), args.Args...),
			ExitCode:     0,
			Passed:       true,
			OutputSHA256: hex.EncodeToString(outputSum[:]),
			VerifiedAt:   time.Now().UTC(),
		})
		if recordErr != nil {
			return ToolResult{Output: toolOut, ArtifactIDs: artIDs, Heavy: true}, fmt.Errorf("test command passed but server-side evidence recording failed: %w", recordErr)
		}
		artIDs = append(artIDs, art.ID)
		toolOut = truncateBytesWithMarker(toolOut+"\nTEST PASSED; result bound to server-side criterion "+testRule.RawText, MaxToolOutputBytes, "\n...[truncated]")
	}
	return ToolResult{Output: toolOut, ArtifactIDs: artIDs, Heavy: true}, nil
}
