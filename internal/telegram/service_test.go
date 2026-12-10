package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"
	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/review"
	"github.com/local/new-agent/internal/runtime"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

type sentTelegramMessage struct {
	ChatID    int64
	Text      string
	ParseMode string
}

type fakeTelegramServer struct {
	token string

	mu            sync.Mutex
	queuedUpdates []map[string]any
	sent          []sentTelegramMessage
	paths         []string
	getUpdatesReq int
	failSendLeft  int
	failSendCode  int

	updateSignal chan struct{}
	sentSignal   chan struct{}
	server       *httptest.Server
}

func newFakeTelegramServer(t *testing.T, token string) *fakeTelegramServer {
	t.Helper()
	f := &fakeTelegramServer{
		token:        token,
		updateSignal: make(chan struct{}, 1),
		sentSignal:   make(chan struct{}, 1),
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handleHTTP))
	return f
}

func (f *fakeTelegramServer) URL() string {
	return f.server.URL
}

func (f *fakeTelegramServer) Close() {
	f.server.Close()
}

func (f *fakeTelegramServer) EnqueueUpdate(update map[string]any) {
	f.mu.Lock()
	f.queuedUpdates = append(f.queuedUpdates, update)
	f.mu.Unlock()
	select {
	case f.updateSignal <- struct{}{}:
	default:
	}
}

func (f *fakeTelegramServer) EnqueuePrivateMessage(updateID, chatID int64, text string) {
	f.EnqueueUpdate(map[string]any{
		"update_id": updateID,
		"message": map[string]any{
			"message_id": updateID,
			"date":       time.Now().Unix(),
			"chat": map[string]any{
				"id":   chatID,
				"type": "private",
			},
			"from": map[string]any{
				"id":         chatID,
				"is_bot":     false,
				"first_name": "Tester",
			},
			"text": text,
		},
	})
}

func (f *fakeTelegramServer) SentMessages() []sentTelegramMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]sentTelegramMessage, len(f.sent))
	copy(out, f.sent)
	return out
}

func (f *fakeTelegramServer) SentForChat(chatID int64) []sentTelegramMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sentTelegramMessage
	for _, m := range f.sent {
		if m.ChatID == chatID {
			out = append(out, m)
		}
	}
	return out
}

func (f *fakeTelegramServer) SetSendFailures(count, statusCode int) {
	f.mu.Lock()
	f.failSendLeft = count
	f.failSendCode = statusCode
	f.mu.Unlock()
}

func (f *fakeTelegramServer) handleHTTP(w http.ResponseWriter, r *http.Request) {
	prefix := "/bot" + f.token + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
		return
	}
	method := strings.TrimPrefix(r.URL.Path, prefix)
	f.mu.Lock()
	f.paths = append(f.paths, method)
	f.mu.Unlock()

	params := parseFakeTelegramParams(r)
	w.Header().Set("Content-Type", "application/json")

	switch method {
	case "getUpdates":
		f.mu.Lock()
		f.getUpdatesReq++
		var batch []map[string]any
		if len(f.queuedUpdates) > 0 {
			batch = f.queuedUpdates
			f.queuedUpdates = nil
		}
		f.mu.Unlock()

		if len(batch) == 0 {
			timer := time.NewTimer(40 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-r.Context().Done():
				return
			case <-f.updateSignal:
				f.mu.Lock()
				if len(f.queuedUpdates) > 0 {
					batch = f.queuedUpdates
					f.queuedUpdates = nil
				}
				f.mu.Unlock()
			case <-timer.C:
			}
		}
		if batch == nil {
			batch = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     true,
			"result": batch,
		})

	case "sendMessage":
		f.mu.Lock()
		if f.failSendLeft > 0 {
			f.failSendLeft--
			code := f.failSendCode
			if code == 0 {
				code = http.StatusInternalServerError
			}
			f.mu.Unlock()
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":          false,
				"error_code":  code,
				"description": fmt.Sprintf("simulated telegram error %d", code),
			})
			return
		}
		chatID, _ := strconv.ParseInt(strings.TrimSpace(params["chat_id"]), 10, 64)
		msg := sentTelegramMessage{
			ChatID:    chatID,
			Text:      params["text"],
			ParseMode: params["parse_mode"],
		}
		f.sent = append(f.sent, msg)
		msgID := len(f.sent)
		f.mu.Unlock()

		select {
		case f.sentSignal <- struct{}{}:
		default:
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"result": map[string]any{
				"message_id": msgID,
				"chat": map[string]any{
					"id":   chatID,
					"type": "private",
				},
				"text": msg.Text,
			},
		})

	default:
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":          false,
			"error_code":  404,
			"description": "unexpected method " + method,
		})
	}
}

func parseFakeTelegramParams(r *http.Request) map[string]string {
	out := make(map[string]string)
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	switch {
	case strings.HasPrefix(ct, "multipart/form-data"):
		if err := r.ParseMultipartForm(1 << 20); err == nil && r.MultipartForm != nil {
			for k, vals := range r.MultipartForm.Value {
				if len(vals) > 0 {
					out[k] = vals[0]
				}
			}
		}
	case strings.HasPrefix(ct, "application/json"):
		var raw map[string]any
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		if err := dec.Decode(&raw); err == nil {
			for k, v := range raw {
				switch val := v.(type) {
				case string:
					out[k] = val
				case json.Number:
					out[k] = val.String()
				default:
					if b, merr := json.Marshal(val); merr == nil {
						out[k] = string(b)
					}
				}
			}
		}
	default:
		if err := r.ParseForm(); err == nil {
			for k, vals := range r.Form {
				if len(vals) > 0 {
					out[k] = vals[0]
				}
			}
		}
	}
	return out
}

type tgTestReviewer struct {
	mu       sync.Mutex
	decision review.ReviewDecision
	err      error
}

func (r *tgTestReviewer) Review(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.decision, r.err
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func newTestEnv(t *testing.T, llmURL string) (config.Config, *store.Store, *runtime.Runtime) {
	t.Helper()
	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspace")
	artDir := filepath.Join(dir, "artifacts")
	st, err := store.Open(filepath.Join(dir, "agent.db"), artDir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tr, err := tools.NewRunner(st, wsDir, 1)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	cfg := config.Config{
		AppName:         "new-agent",
		DataDir:         dir,
		WorkspaceDir:    wsDir,
		ArtifactsDir:    artDir,
		MaxAgentTurns:   2,
		MaxHeavyTools:   1,
		DefaultProvider: "openai-compatible",
		DefaultBaseURL:  llmURL,
		DefaultModel:    "fixture-model",
		ToolReviewMode:  review.ModeReview,
		ReviewModel:     review.SupportedDecisionModel,
	}
	rt := runtime.New(cfg, st, tr)
	return cfg, st, rt
}

func TestServiceDisabledWhenUnconfiguredOrInvalid(t *testing.T) {
	cfg, st, rt := newTestEnv(t, "http://127.0.0.1:1")

	// Unconfigured default: disabled cleanly and Start/Stop are non-blocking no-ops.
	svc := NewService(cfg, st, rt, Options{})
	if svc.Enabled() {
		t.Fatalf("expected unconfigured service to be disabled")
	}
	if svc.ConfigError() != "" {
		t.Fatalf("expected empty ConfigError when unconfigured, got %q", svc.ConfigError())
	}
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("disabled Start() returned error: %v", err)
	}
	svc.Stop()

	// Invalid direct config must fail closed without exposing token.
	const secretToken = "123456:SUPER_SECRET_BOT_TOKEN_XYZ"
	badCfg := cfg
	badCfg.TelegramEnabled = true
	badCfg.TelegramBotToken = secretToken
	badCfg.TelegramAllowedChatIDs = []int64{-100999888}
	badSvc := NewService(badCfg, st, rt, Options{})
	if badSvc.Enabled() {
		t.Fatalf("expected negative group chat ID rejected fail-closed")
	}
	if badSvc.ConfigError() == "" {
		t.Fatalf("expected non-empty ConfigError for negative chat ID")
	}
	if strings.Contains(badSvc.ConfigError(), secretToken) {
		t.Fatalf("ConfigError leaked secret token: %q", badSvc.ConfigError())
	}
}

func TestParseHelpersBoundingAndTokenSanitization(t *testing.T) {
	if got := SessionIDForChat(123456); got != "telegram:123456" {
		t.Fatalf("unexpected SessionIDForChat: %q", got)
	}
	if id, ok := ParseChatIDFromSession("telegram:123456"); !ok || id != 123456 {
		t.Fatalf("expected telegram:123456 valid, got id=%d ok=%v", id, ok)
	}
	for _, bad := range []string{"", "default", "telegram:", "telegram:0", "telegram:-123", "telegram:00123", "telegram:abc", "telegram:123:456"} {
		if id, ok := ParseChatIDFromSession(bad); ok {
			t.Fatalf("expected ParseChatIDFromSession(%q) rejected, got %d", bad, id)
		}
	}

	if key := UpdateIdempotencyKey(10001, 42); !strings.Contains(key, "10001") || !strings.Contains(key, "42") {
		t.Fatalf("expected UpdateIdempotencyKey to contain chatID and updateID, got %q", key)
	}

	cases := []struct {
		raw      string
		kind     CommandKind
		targetID string
		arg      string
	}{
		{"   ", CommandEmpty, "", ""},
		{"check logs please", CommandGoal, "", "check logs please"},
		{"/start", CommandStart, "", ""},
		{"/help@my_bot", CommandHelp, "", ""},
		{"/task line one\nline two", CommandTask, "", "line one\nline two"},
		{"/tasks", CommandTasks, "", ""},
		{"/STATUS@my_bot task_abc123", CommandStatus, "task_abc123", ""},
		{"/pause task_abc123", CommandPause, "task_abc123", ""},
		{"/resume task_abc123", CommandResume, "task_abc123", ""},
		{"/resume task_abc123 try step two", CommandResume, "task_abc123", "try step two"},
		{"/cancel task_abc123", CommandCancel, "task_abc123", ""},
		{"/instruct task_abc123 focus on\ntests", CommandInstruct, "task_abc123", "focus on\ntests"},
		{"/approvals", CommandApprovals, "", ""},
		{"/approve apr_12345", CommandApprove, "apr_12345", ""},
		{"/reject apr_12345 too risky", CommandReject, "apr_12345", "too risky"},
		{"/mystery arg", CommandUnknown, "", "arg"},
	}
	for _, tc := range cases {
		got := ParseMessageInput(tc.raw)
		if got.Kind != tc.kind || got.TargetID != tc.targetID || got.Arg != tc.arg {
			t.Fatalf("ParseMessageInput(%q) = %+v, want kind=%s target=%q arg=%q", tc.raw, got, tc.kind, tc.targetID, tc.arg)
		}
	}

	// Verify UTF-16 unit bounding including surrogate-pair emoji (2 UTF-16 units each).
	longEmoji := strings.Repeat("😀", 2500) // 5000 UTF-16 units > 4096
	bounded := BoundTelegramText(longEmoji, MaxTelegramMessageUnits)
	if !utf8.ValidString(bounded) {
		t.Fatalf("BoundTelegramText produced invalid UTF-8")
	}
	if u := utf16UnitLen(bounded); u > MaxTelegramMessageUnits {
		t.Fatalf("expected UTF-16 length <= %d, got %d", MaxTelegramMessageUnits, u)
	}
	if !strings.HasSuffix(bounded, truncatedTag) {
		t.Fatalf("expected truncated suffix on overlong text")
	}

	// Verify token redaction covers exact token, URL paths, and general secret patterns.
	const token = "987654:AAFakeSecretTokenValue_12345"
	rawErr := `Post "https://api.telegram.org/bot987654:AAFakeSecretTokenValue_12345/sendMessage": dial tcp timeout api_key=sk-testsecretvalue123456`
	clean := SanitizeLogText(rawErr, token)
	if strings.Contains(clean, token) || strings.Contains(clean, "AAFakeSecretTokenValue") || strings.Contains(clean, "sk-testsecretvalue123456") {
		t.Fatalf("SanitizeLogText failed to scrub secrets: %q", clean)
	}
}

func TestTelegramLongPollingAuthOwnershipAndIdempotency(t *testing.T) {
	const (
		token     = "111222:FAKE_POLL_TOKEN_ABC"
		chatA     = int64(10001)
		chatB     = int64(20002)
		chatUnreg = int64(99999)
	)

	// Block LLM completion while we test pause/resume/instruct/cancel deterministically.
	llmRelease := make(chan struct{})
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-llmRelease:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]any{"content": "Finished mock goal."},
			}},
		})
	}))
	defer mockLLM.Close()

	cfg, st, rt := newTestEnv(t, mockLLM.URL)
	cfg.TelegramBotToken = token
	cfg.TelegramAllowedChatIDs = []int64{chatA, chatB}
	cfg.TelegramEnabled = true

	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	defer func() {
		close(llmRelease)
		rt.Stop()
	}()

	fakeTG := newFakeTelegramServer(t, token)
	defer fakeTG.Close()

	var logMu sync.Mutex
	var logs []string
	svc := NewService(cfg, st, rt, Options{
		ServerURL:          fakeTG.URL(),
		PollTimeout:        1 * time.Second,
		SendTimeout:        2 * time.Second,
		SendMaxAttempts:    2,
		SendRetryBaseDelay: 10 * time.Millisecond,
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			logMu.Unlock()
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := svc.Start(ctx); err != nil {
		t.Fatalf("start telegram service: %v", err)
	}
	defer svc.Stop()

	// 1. Non-private (group/supergroup/channel), non-allowlisted private, and bot-authored messages must be ignored.
	fakeTG.EnqueueUpdate(map[string]any{
		"update_id": 10,
		"message": map[string]any{
			"message_id": 10,
			"chat":       map[string]any{"id": -100123456, "type": "group"},
			"text":       "group goal should be ignored",
		},
	})
	fakeTG.EnqueueUpdate(map[string]any{
		"update_id": 11,
		"message": map[string]any{
			"message_id": 11,
			"chat":       map[string]any{"id": chatA, "type": "supergroup"},
			"text":       "/task supergroup even with allowed id must be ignored",
		},
	})
	fakeTG.EnqueuePrivateMessage(12, chatUnreg, "unlisted private chat must be ignored")
	fakeTG.EnqueueUpdate(map[string]any{
		"update_id": 13,
		"message": map[string]any{
			"message_id": 13,
			"chat":       map[string]any{"id": chatA, "type": "private"},
			"from":       map[string]any{"id": 555, "is_bot": true},
			"text":       "bot message must be ignored",
		},
	})

	// 2. Allowed chat A sends /start and ordinary text goal.
	fakeTG.EnqueuePrivateMessage(14, chatA, "/start")
	fakeTG.EnqueuePrivateMessage(15, chatA, "Inspect workspace status")

	waitUntil(t, 5*time.Second, "chat A /start and task creation replies", func() bool {
		return len(fakeTG.SentForChat(chatA)) >= 2
	})

	// Assert ignored chats never received replies and no tasks exist outside telegram:10001.
	if got := fakeTG.SentForChat(chatUnreg); len(got) != 0 {
		t.Fatalf("expected 0 replies to non-allowlisted chat, got %d", len(got))
	}
	if got := fakeTG.SentForChat(-100123456); len(got) != 0 {
		t.Fatalf("expected 0 replies to group chat, got %d", len(got))
	}
	allTasks, err := st.ListTasks(context.Background(), "")
	if err != nil {
		t.Fatalf("list all tasks: %v", err)
	}
	if len(allTasks) != 1 {
		t.Fatalf("expected exactly 1 task created, got %d", len(allTasks))
	}
	taskA := allTasks[0]
	if taskA.SessionID != SessionIDForChat(chatA) {
		t.Fatalf("expected task session %q, got %q", SessionIDForChat(chatA), taskA.SessionID)
	}
	if taskA.Mode != domain.TaskModeConversation {
		t.Fatalf("expected plain text Telegram message to create conversation task, got mode=%q", taskA.Mode)
	}
	if taskA.IdempotencyKey != UpdateIdempotencyKey(chatA, 15) {
		t.Fatalf("expected idempotency key %q, got %q", UpdateIdempotencyKey(chatA, 15), taskA.IdempotencyKey)
	}

	// 3. Duplicate update_id delivery must be idempotent (no second task, no duplicate reply).
	beforeRepliesA := len(fakeTG.SentForChat(chatA))
	svc.handleUpdate(ctx, nil, &models.Update{
		ID: 15,
		Message: &models.Message{
			Chat: models.Chat{ID: chatA, Type: models.ChatTypePrivate},
			Text: "Inspect workspace status",
		},
	})
	tasksAfterDup, err := st.ListTasks(context.Background(), SessionIDForChat(chatA))
	if err != nil {
		t.Fatalf("list chat A tasks: %v", err)
	}
	if len(tasksAfterDup) != 1 {
		t.Fatalf("duplicate update created extra task: count=%d", len(tasksAfterDup))
	}
	if got := len(fakeTG.SentForChat(chatA)); got != beforeRepliesA {
		t.Fatalf("expected duplicate update to suppress duplicate reply, before=%d after=%d", beforeRepliesA, got)
	}

	// 4. Chat B cannot read or control Chat A's task.
	fakeTG.EnqueuePrivateMessage(20, chatB, "/tasks")
	fakeTG.EnqueuePrivateMessage(21, chatB, "/status "+taskA.ID)
	fakeTG.EnqueuePrivateMessage(22, chatB, "/pause "+taskA.ID)
	fakeTG.EnqueuePrivateMessage(23, chatB, "/resume "+taskA.ID+" hijack")
	fakeTG.EnqueuePrivateMessage(24, chatB, "/instruct "+taskA.ID+" hijack")
	fakeTG.EnqueuePrivateMessage(25, chatB, "/cancel "+taskA.ID)

	waitUntil(t, 5*time.Second, "chat B isolation replies", func() bool {
		return len(fakeTG.SentForChat(chatB)) >= 6
	})
	msgsB := fakeTG.SentForChat(chatB)
	emptyListReplies := 0
	notFoundReplies := 0
	for _, m := range msgsB {
		if strings.Contains(m.Text, "No tasks in this chat") {
			emptyListReplies++
		}
		if strings.Contains(m.Text, "Task not found in this chat") {
			notFoundReplies++
		}
	}
	if emptyListReplies != 1 || notFoundReplies != 5 {
		t.Fatalf("unexpected chat B isolation replies (empty=%d notFound=%d): %+v", emptyListReplies, notFoundReplies, msgsB)
	}

	// Confirm Chat A's task was NOT cancelled or hijacked by Chat B.
	checkA, err := st.GetTask(context.Background(), taskA.ID)
	if err != nil {
		t.Fatalf("get taskA: %v", err)
	}
	if checkA.Status == domain.TaskCancelled || checkA.Status == domain.TaskPaused || strings.Contains(checkA.Constraints, "hijack") {
		t.Fatalf("chat B mutated chat A task: status=%s constraints=%q", checkA.Status, checkA.Constraints)
	}

	// 5. Chat A controls its own task (/pause, /resume with instruction, /instruct, /status, /cancel) and /task.
	fakeTG.EnqueuePrivateMessage(30, chatA, "/pause "+taskA.ID)
	waitUntil(t, 5*time.Second, "taskA paused", func() bool {
		cur, gerr := st.GetTask(context.Background(), taskA.ID)
		return gerr == nil && cur.Status == domain.TaskPaused
	})

	fakeTG.EnqueuePrivateMessage(31, chatA, "/resume "+taskA.ID+" prioritize summary")
	waitUntil(t, 5*time.Second, "taskA resumed with instruction", func() bool {
		cur, gerr := st.GetTask(context.Background(), taskA.ID)
		return gerr == nil && strings.Contains(cur.Constraints, "prioritize summary")
	})

	fakeTG.EnqueuePrivateMessage(32, chatA, "/instruct "+taskA.ID+" include checklist")
	waitUntil(t, 5*time.Second, "taskA steered with /instruct", func() bool {
		cur, gerr := st.GetTask(context.Background(), taskA.ID)
		return gerr == nil && strings.Contains(cur.Constraints, "include checklist")
	})

	fakeTG.EnqueuePrivateMessage(33, chatA, "/status "+taskA.ID)
	fakeTG.EnqueuePrivateMessage(34, chatA, "/cancel "+taskA.ID)
	fakeTG.EnqueuePrivateMessage(35, chatA, "/task Second explicit task")
	waitUntil(t, 5*time.Second, "taskA cancelled and second task created", func() bool {
		cur, gerr := st.GetTask(context.Background(), taskA.ID)
		if gerr != nil || cur.Status != domain.TaskCancelled {
			return false
		}
		list, lerr := st.ListTasks(context.Background(), SessionIDForChat(chatA))
		return lerr == nil && len(list) == 2
	})
	chatATasks, err := st.ListTasks(context.Background(), SessionIDForChat(chatA))
	if err != nil || len(chatATasks) != 2 {
		t.Fatalf("expected 2 chat A tasks, got %d err=%v", len(chatATasks), err)
	}
	var explicitTask domain.Task
	for _, tk := range chatATasks {
		if tk.ID != taskA.ID {
			explicitTask = tk
		}
	}
	if explicitTask.Mode != domain.TaskModeExecution {
		t.Fatalf("expected /task command to create execution task, got mode=%q (task=%+v)", explicitTask.Mode, explicitTask)
	}

	// All sent messages must be plain text (ParseMode == "") and bounded to Telegram limit.
	for _, m := range fakeTG.SentMessages() {
		if m.ParseMode != "" {
			t.Fatalf("expected plain text message (empty parse_mode), got %q", m.ParseMode)
		}
		if utf16UnitLen(m.Text) > MaxTelegramMessageUnits {
			t.Fatalf("message exceeded Telegram length limit: %d", utf16UnitLen(m.Text))
		}
		if strings.Contains(m.Text, token) {
			t.Fatalf("reply leaked bot token: %q", m.Text)
		}
	}

	// Ensure no webhook methods were invoked and token never appeared in logs.
	fakeTG.mu.Lock()
	for _, method := range fakeTG.paths {
		if strings.Contains(strings.ToLower(method), "webhook") {
			t.Fatalf("unexpected webhook method called: %q", method)
		}
	}
	fakeTG.mu.Unlock()

	logMu.Lock()
	for _, line := range logs {
		if strings.Contains(line, token) {
			t.Fatalf("log leaked bot token: %q", line)
		}
	}
	logMu.Unlock()
}

func TestTelegramApprovalNotificationRoutingBindingAndExecution(t *testing.T) {
	const (
		token = "333444:FAKE_APPROVAL_TOKEN_XYZ"
		chatA = int64(30001)
		chatB = int64(40002)
	)

	var turn atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := turn.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"tool_calls": []map[string]any{{
							"id": "call_tg_exec_1",
							"function": map[string]any{
								"name":      "exec_cmd",
								"arguments": `{"command":"sh","args":["-c","echo tg-approved-ok"]}`,
							},
						}},
					},
				}},
			})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"tool_calls": []map[string]any{{
							"id": "call_tg_write_1",
							"function": map[string]any{
								"name":      "file_write",
								"arguments": `{"path":"tg_approved.txt","content":"tg-approved-ok\n"}`,
							},
						}},
					},
				}},
			})
		case 3:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"tool_calls": []map[string]any{{
							"id": "call_tg_verify_1",
							"function": map[string]any{
								"name":      "verify_file",
								"arguments": `{"path":"tg_approved.txt","contains":"tg-approved-ok"}`,
							},
						}},
					},
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "stop",
					"message":       map[string]any{"content": "Executed approved command cleanly."},
				}},
			})
		}
	}))
	defer mockLLM.Close()

	cfg, st, rt := newTestEnv(t, mockLLM.URL)
	cfg.TelegramBotToken = token
	cfg.TelegramAllowedChatIDs = []int64{chatA, chatB}
	cfg.TelegramEnabled = true

	rt.SetToolReviewer(&tgTestReviewer{
		decision: review.ReviewDecision{
			RiskScore:  85,
			Reason:     "Decisions risk estimate 85.0/100; category: destructive_or_irreversible",
			Model:      review.SupportedDecisionModel,
			ReviewedAt: time.Now().UTC(),
		},
	})
	rt.SetApprovalTimeout(15 * time.Second)

	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	defer rt.Stop()

	fakeTG := newFakeTelegramServer(t, token)
	defer fakeTG.Close()

	svc := NewService(cfg, st, rt, Options{
		ServerURL:          fakeTG.URL(),
		PollTimeout:        1 * time.Second,
		SendTimeout:        2 * time.Second,
		SendMaxAttempts:    2,
		SendRetryBaseDelay: 10 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := svc.Start(ctx); err != nil {
		t.Fatalf("start telegram service: %v", err)
	}
	defer svc.Stop()

	// Create a pending approval in a non-Telegram web session and an unlisted Telegram session:
	// neither must trigger any Telegram notification.
	webTask, _, err := st.CreateTask(context.Background(), store.CreateTaskInput{
		SessionID: "default",
		Goal:      "Web UI task",
	})
	if err != nil {
		t.Fatalf("create web task: %v", err)
	}
	webApr, err := st.CreateToolApproval(context.Background(), store.CreateToolApprovalInput{
		SessionID:    "default",
		TaskID:       webTask.ID,
		ActionID:     "act_web_1",
		ToolName:     "exec_cmd",
		ArgsSHA256:   review.HashArgs(`{"command":"echo","args":["web"]}`),
		ArgsSummary:  `{"command":"echo"}`,
		TaskTitle:    "Web UI task",
		RiskScore:    90,
		ReviewReason: "high risk",
		ExpiresAt:    time.Now().UTC().Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("create web approval: %v", err)
	}

	unlistedTask, _, err := st.CreateTask(context.Background(), store.CreateTaskInput{
		SessionID: SessionIDForChat(999999),
		Goal:      "Unlisted chat task",
	})
	if err != nil {
		t.Fatalf("create unlisted task: %v", err)
	}
	_, err = st.CreateToolApproval(context.Background(), store.CreateToolApprovalInput{
		SessionID:    SessionIDForChat(999999),
		TaskID:       unlistedTask.ID,
		ActionID:     "act_unlisted_1",
		ToolName:     "exec_cmd",
		ArgsSHA256:   review.HashArgs(`{"command":"echo","args":["unlisted"]}`),
		ArgsSummary:  `{"command":"echo"}`,
		TaskTitle:    "Unlisted chat task",
		RiskScore:    90,
		ReviewReason: "high risk",
		ExpiresAt:    time.Now().UTC().Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("create unlisted approval: %v", err)
	}

	// Chat A submits a task that triggers a high-risk exec_cmd approval.
	fakeTG.EnqueuePrivateMessage(100, chatA, "/task Run shell approval check")

	var approvalA domain.ToolApproval
	waitUntil(t, 5*time.Second, "pending approval created for chat A", func() bool {
		list, lerr := rt.ListToolApprovals(context.Background(), store.ToolApprovalFilter{
			Status:    string(domain.ToolApprovalPending),
			SessionID: SessionIDForChat(chatA),
		})
		if lerr != nil || len(list) == 0 {
			return false
		}
		approvalA = list[0]
		return true
	})

	// Wait for Telegram approval notification routed ONLY to chat A.
	waitUntil(t, 5*time.Second, "approval notification delivered to chat A", func() bool {
		for _, m := range fakeTG.SentForChat(chatA) {
			if strings.Contains(m.Text, approvalA.ID) &&
				strings.Contains(m.Text, "/approve "+approvalA.ID) &&
				strings.Contains(m.Text, "/reject "+approvalA.ID) {
				return true
			}
		}
		return false
	})

	// Chat B must NOT have received chat A's approval notification, nor web/unlisted notifications.
	if got := fakeTG.SentForChat(chatB); len(got) != 0 {
		t.Fatalf("expected 0 unsolicited notifications to chat B, got %+v", got)
	}
	if got := fakeTG.SentForChat(999999); len(got) != 0 {
		t.Fatalf("expected 0 notifications to non-allowlisted chat, got %+v", got)
	}
	for _, m := range fakeTG.SentForChat(chatA) {
		if strings.Contains(m.Text, webApr.ID) {
			t.Fatalf("chat A received non-Telegram web approval notification: %q", m.Text)
		}
	}

	// Chat B tries to list, approve, and reject Chat A's approval -> must all be denied without mutating state.
	fakeTG.EnqueuePrivateMessage(101, chatB, "/approvals")
	fakeTG.EnqueuePrivateMessage(102, chatB, "/approve "+approvalA.ID)
	fakeTG.EnqueuePrivateMessage(103, chatB, "/reject "+approvalA.ID)
	// Chat A tries to approve the Web UI session's approval -> must also be denied!
	fakeTG.EnqueuePrivateMessage(104, chatA, "/approve "+webApr.ID)

	waitUntil(t, 5*time.Second, "cross-session approval denial replies", func() bool {
		if len(fakeTG.SentForChat(chatB)) < 3 {
			return false
		}
		for _, m := range fakeTG.SentForChat(chatA) {
			if strings.Contains(m.Text, "Approval not found in this chat") {
				return true
			}
		}
		return false
	})

	emptyAprReplies := 0
	deniedAprReplies := 0
	for _, m := range fakeTG.SentForChat(chatB) {
		if strings.Contains(m.Text, "No pending tool approvals") {
			emptyAprReplies++
		}
		if strings.Contains(m.Text, "Approval not found in this chat") {
			deniedAprReplies++
		}
	}
	if emptyAprReplies != 1 || deniedAprReplies != 2 {
		t.Fatalf("unexpected chat B approval isolation replies (empty=%d denied=%d): %+v", emptyAprReplies, deniedAprReplies, fakeTG.SentForChat(chatB))
	}

	stillPending, err := rt.GetToolApproval(context.Background(), approvalA.ID)
	if err != nil || stillPending.Status != domain.ToolApprovalPending {
		t.Fatalf("expected approvalA still pending after chat B attempts, got status=%s err=%v", stillPending.Status, err)
	}

	// Chat A approves its own pending approval -> executes exec_cmd once and completes task.
	fakeTG.EnqueuePrivateMessage(105, chatA, "/approvals")
	fakeTG.EnqueuePrivateMessage(106, chatA, "/approve "+approvalA.ID)

	waitUntil(t, 5*time.Second, "taskA completed and terminal notification sent", func() bool {
		task, gerr := st.GetTask(context.Background(), approvalA.TaskID)
		if gerr != nil || task.Status != domain.TaskCompleted {
			return false
		}
		for _, m := range fakeTG.SentForChat(chatA) {
			if strings.Contains(m.Text, "Task "+task.ID+" completed.") {
				return true
			}
		}
		return false
	})

	finalApr, err := rt.GetToolApproval(context.Background(), approvalA.ID)
	if err != nil || finalApr.Status != domain.ToolApprovalConsumed {
		t.Fatalf("expected approvalA consumed after execution, got status=%s err=%v", finalApr.Status, err)
	}
	invs, err := st.ListInvocations(context.Background(), approvalA.TaskID)
	if err != nil {
		t.Fatalf("list invocations: %v", err)
	}
	execCount := 0
	for _, inv := range invs {
		if inv.ToolName == "exec_cmd" {
			execCount++
			if inv.Status != domain.InvocationSucceeded || !strings.Contains(inv.ResultJSON, "tg-approved-ok") {
				t.Fatalf("unexpected exec_cmd invocation: %+v", inv)
			}
		}
	}
	if execCount != 1 {
		t.Fatalf("expected single succeeded exec_cmd invocation, got count=%d invs=%+v", execCount, invs)
	}
}

func TestTelegramRejectApprovalAndSendRetryBackoff(t *testing.T) {
	const (
		token = "555666:FAKE_RETRY_SECRET_TOKEN"
		chatA = int64(50001)
	)

	cfg, st, rt := newTestEnv(t, "http://127.0.0.1:1")
	cfg.TelegramBotToken = token
	cfg.TelegramAllowedChatIDs = []int64{chatA}
	cfg.TelegramEnabled = true

	fakeTG := newFakeTelegramServer(t, token)
	defer fakeTG.Close()

	var logMu sync.Mutex
	var logs []string
	svc := NewService(cfg, st, rt, Options{
		ServerURL:          fakeTG.URL(),
		PollTimeout:        1 * time.Second,
		SendTimeout:        2 * time.Second,
		SendMaxAttempts:    3,
		SendRetryBaseDelay: 10 * time.Millisecond,
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			logMu.Unlock()
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := svc.Start(ctx); err != nil {
		t.Fatalf("start service: %v", err)
	}
	defer svc.Stop()

	// Test SendMessage retry/backoff on transient 500 followed by 200.
	fakeTG.SetSendFailures(1, http.StatusInternalServerError)
	if err := svc.sendText(ctx, chatA, "retry succeeds"); err != nil {
		t.Fatalf("expected sendText to succeed on retry, got %v", err)
	}
	if msgs := fakeTG.SentForChat(chatA); len(msgs) != 1 || msgs[0].Text != "retry succeeds" {
		t.Fatalf("unexpected sent messages after retry: %+v", msgs)
	}

	// Test /reject command on owned pending approval.
	task, _, err := st.CreateTask(context.Background(), store.CreateTaskInput{
		SessionID: SessionIDForChat(chatA),
		Goal:      "Reject flow test",
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	apr, err := st.CreateToolApproval(context.Background(), store.CreateToolApprovalInput{
		SessionID:    SessionIDForChat(chatA),
		TaskID:       task.ID,
		ActionID:     "act_reject_1",
		ToolName:     "exec_cmd",
		ArgsSHA256:   review.HashArgs(`{"command":"rm"}`),
		ArgsSummary:  `{"command":"rm"}`,
		TaskTitle:    "Reject flow test",
		RiskScore:    95,
		ReviewReason: "destructive",
		ExpiresAt:    time.Now().UTC().Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("create approval: %v", err)
	}

	fakeTG.EnqueuePrivateMessage(201, chatA, "/reject "+apr.ID+" do not run")
	waitUntil(t, 5*time.Second, "approval rejected and replies delivered via telegram", func() bool {
		cur, gerr := rt.GetToolApproval(context.Background(), apr.ID)
		if gerr != nil || cur.Status != domain.ToolApprovalRejected || cur.DecisionNote != "do not run" {
			return false
		}
		sawNotif := false
		sawRejectReply := false
		for _, m := range fakeTG.SentForChat(chatA) {
			if strings.Contains(m.Text, "Tool approval required: "+apr.ID) {
				sawNotif = true
			}
			if strings.Contains(m.Text, "Approval "+apr.ID+" rejected") {
				sawRejectReply = true
			}
		}
		return sawNotif && sawRejectReply
	})

	// Test persistent send failure logs sanitized error without leaking token.
	fakeTG.SetSendFailures(10, http.StatusInternalServerError)
	err = svc.sendText(ctx, chatA, "will fail")
	if err == nil {
		t.Fatalf("expected sendText failure after max attempts")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("returned error leaked bot token: %q", err.Error())
	}
	logMu.Lock()
	for _, line := range logs {
		if strings.Contains(line, token) {
			t.Fatalf("logged error leaked bot token: %q", line)
		}
	}
	logMu.Unlock()
}

func TestTelegramPlainTextConversationVsSlashTaskExecutionMode(t *testing.T) {
	const (
		token = "777888:FAKE_MODE_TOKEN_999"
		chatA = int64(60001)
	)

	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]any{"content": "Plain text answer without tools."},
			}},
		})
	}))
	defer mockLLM.Close()

	cfg, st, rt := newTestEnv(t, mockLLM.URL)
	cfg.TelegramBotToken = token
	cfg.TelegramAllowedChatIDs = []int64{chatA}
	cfg.TelegramEnabled = true

	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	defer rt.Stop()

	fakeTG := newFakeTelegramServer(t, token)
	defer fakeTG.Close()

	svc := NewService(cfg, st, rt, Options{
		ServerURL:          fakeTG.URL(),
		PollTimeout:        1 * time.Second,
		SendTimeout:        2 * time.Second,
		SendMaxAttempts:    2,
		SendRetryBaseDelay: 10 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := svc.Start(ctx); err != nil {
		t.Fatalf("start service: %v", err)
	}
	defer svc.Stop()

	// 1. Plain text creates a conversation task that completes on valid non-empty assistant prose.
	fakeTG.EnqueuePrivateMessage(301, chatA, "How does WAL work?")
	var convTask domain.Task
	waitUntil(t, 5*time.Second, "plain text conversation task completed", func() bool {
		list, err := st.ListTasks(context.Background(), SessionIDForChat(chatA))
		if err != nil || len(list) == 0 {
			return false
		}
		for _, tk := range list {
			if tk.IdempotencyKey == UpdateIdempotencyKey(chatA, 301) && tk.Status == domain.TaskCompleted {
				convTask = tk
				return true
			}
		}
		return false
	})
	if convTask.Mode != domain.TaskModeConversation {
		t.Fatalf("expected plain text message to create conversation task, got %q", convTask.Mode)
	}

	// 2. /task creates an execution task that must NOT complete from prose alone.
	fakeTG.EnqueuePrivateMessage(302, chatA, "/task Generate verified status report")
	var execTask domain.Task
	waitUntil(t, 5*time.Second, "/task execution task rejected prose-only and reached terminal failed", func() bool {
		list, err := st.ListTasks(context.Background(), SessionIDForChat(chatA))
		if err != nil {
			return false
		}
		for _, tk := range list {
			if tk.IdempotencyKey == UpdateIdempotencyKey(chatA, 302) && (tk.Status == domain.TaskCompleted || tk.Status == domain.TaskFailed) {
				execTask = tk
				return true
			}
		}
		return false
	})
	if execTask.Mode != domain.TaskModeExecution {
		t.Fatalf("expected /task to create execution task, got %q", execTask.Mode)
	}
	if execTask.Status != domain.TaskFailed {
		t.Fatalf("expected prose-only /task execution task to fail verification gate, got %s", execTask.Status)
	}
}
