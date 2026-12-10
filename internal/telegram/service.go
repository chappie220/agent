package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/review"
	"github.com/local/new-agent/internal/runtime"
	"github.com/local/new-agent/internal/store"
)

const (
	SessionPrefix = "telegram:"

	// MaxTelegramMessageUnits is the Telegram Bot API text limit in UTF-16 code units.
	MaxTelegramMessageUnits = 4096

	defaultPollTimeout     = 30 * time.Second
	defaultSendTimeout     = 15 * time.Second
	defaultSendMaxAttempts = 3
	defaultSendRetryBase   = 250 * time.Millisecond
	defaultPollRetryBase   = 500 * time.Millisecond
	defaultPollRetryMax    = 10 * time.Second
	defaultMaxTasksList    = 15
	defaultMaxApprovalList = 15
	notifyQueueSize        = 64
	maxTerminalDedupKeys   = 1024
)

var (
	botTokenPathRE = regexp.MustCompile(`(?i)/bot[^/\s"']+`)
	truncatedTag   = "\n...[truncated]"
)

type Options struct {
	ServerURL          string
	HTTPClient         *http.Client
	PollTimeout        time.Duration
	SendTimeout        time.Duration
	SendMaxAttempts    int
	SendRetryBaseDelay time.Duration
	Logf               func(format string, args ...any)
}

type outboundNotification struct {
	chatID int64
	text   string
}

type CommandKind string

const (
	CommandEmpty     CommandKind = "empty"
	CommandGoal      CommandKind = "goal"
	CommandStart     CommandKind = "start"
	CommandHelp      CommandKind = "help"
	CommandTask      CommandKind = "task"
	CommandTasks     CommandKind = "tasks"
	CommandStatus    CommandKind = "status"
	CommandPause     CommandKind = "pause"
	CommandResume    CommandKind = "resume"
	CommandCancel    CommandKind = "cancel"
	CommandInstruct  CommandKind = "instruct"
	CommandApprovals CommandKind = "approvals"
	CommandApprove   CommandKind = "approve"
	CommandReject    CommandKind = "reject"
	CommandUnknown   CommandKind = "unknown"
)

type ParsedCommand struct {
	Kind     CommandKind
	Command  string
	TargetID string
	Arg      string
}

// SessionIDForChat returns the canonical isolated session ID for a private Telegram chat.
func SessionIDForChat(chatID int64) string {
	return SessionPrefix + strconv.FormatInt(chatID, 10)
}

// ParseChatIDFromSession parses a canonical "telegram:<positive_int>" session ID.
func ParseChatIDFromSession(sessionID string) (int64, bool) {
	if !strings.HasPrefix(sessionID, SessionPrefix) {
		return 0, false
	}
	raw := strings.TrimPrefix(sessionID, SessionPrefix)
	if raw == "" {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != raw {
		return 0, false
	}
	return id, true
}

// UpdateIdempotencyKey returns the durable task idempotency key binding a task
// creation request to a specific Telegram chat and update_id.
func UpdateIdempotencyKey(chatID, updateID int64) string {
	return fmt.Sprintf("telegram:%d:update:%d", chatID, updateID)
}

// SanitizeLogText scrubs the configured Telegram bot token, any /bot<token> URL
// segment, and general secret patterns so tokens are never logged or echoed.
func SanitizeLogText(text, token string) string {
	out := text
	if token != "" {
		out = strings.ReplaceAll(out, token, "[REDACTED_TELEGRAM_TOKEN]")
	}
	out = botTokenPathRE.ReplaceAllString(out, "/bot[REDACTED]")
	out = review.RedactSecrets(out)
	return out
}

// BoundTelegramText truncates text cleanly on UTF-8 rune boundaries so its UTF-16
// code unit length never exceeds maxUnits (defaulting to Telegram's 4096 limit).
func BoundTelegramText(text string, maxUnits int) string {
	if maxUnits <= 0 {
		maxUnits = MaxTelegramMessageUnits
	}
	if utf16UnitLen(text) <= maxUnits {
		return text
	}
	suffixUnits := utf16UnitLen(truncatedTag)
	if maxUnits <= suffixUnits {
		return truncateUTF16Units(text, maxUnits)
	}
	return truncateUTF16Units(text, maxUnits-suffixUnits) + truncatedTag
}

func utf16UnitLen(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func truncateUTF16Units(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	var sb strings.Builder
	used := 0
	for _, r := range s {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if used+w > limit {
			break
		}
		sb.WriteRune(r)
		used += w
	}
	return sb.String()
}

// ParseMessageInput parses plain text or slash commands (including /cmd@botname).
func ParseMessageInput(raw string) ParsedCommand {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ParsedCommand{Kind: CommandEmpty}
	}
	if !strings.HasPrefix(trimmed, "/") {
		return ParsedCommand{Kind: CommandGoal, Arg: trimmed}
	}

	head, rest := splitFirstToken(trimmed)
	cmdName := strings.TrimPrefix(head, "/")
	if at := strings.IndexByte(cmdName, '@'); at >= 0 {
		cmdName = cmdName[:at]
	}
	cmdName = strings.ToLower(strings.TrimSpace(cmdName))

	switch cmdName {
	case "start":
		return ParsedCommand{Kind: CommandStart, Command: cmdName}
	case "help":
		return ParsedCommand{Kind: CommandHelp, Command: cmdName}
	case "task":
		return ParsedCommand{Kind: CommandTask, Command: cmdName, Arg: rest}
	case "tasks":
		return ParsedCommand{Kind: CommandTasks, Command: cmdName}
	case "status":
		id, _ := splitFirstToken(rest)
		return ParsedCommand{Kind: CommandStatus, Command: cmdName, TargetID: id}
	case "pause":
		id, _ := splitFirstToken(rest)
		return ParsedCommand{Kind: CommandPause, Command: cmdName, TargetID: id}
	case "resume":
		id, arg := splitFirstToken(rest)
		return ParsedCommand{Kind: CommandResume, Command: cmdName, TargetID: id, Arg: arg}
	case "cancel":
		id, _ := splitFirstToken(rest)
		return ParsedCommand{Kind: CommandCancel, Command: cmdName, TargetID: id}
	case "instruct":
		id, arg := splitFirstToken(rest)
		return ParsedCommand{Kind: CommandInstruct, Command: cmdName, TargetID: id, Arg: arg}
	case "approvals":
		return ParsedCommand{Kind: CommandApprovals, Command: cmdName}
	case "approve":
		id, arg := splitFirstToken(rest)
		return ParsedCommand{Kind: CommandApprove, Command: cmdName, TargetID: id, Arg: arg}
	case "reject":
		id, arg := splitFirstToken(rest)
		return ParsedCommand{Kind: CommandReject, Command: cmdName, TargetID: id, Arg: arg}
	default:
		return ParsedCommand{Kind: CommandUnknown, Command: cmdName, Arg: rest}
	}
}

func splitFirstToken(s string) (string, string) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", ""
	}
	idx := strings.IndexFunc(trimmed, unicode.IsSpace)
	if idx < 0 {
		return trimmed, ""
	}
	return trimmed[:idx], strings.TrimSpace(trimmed[idx:])
}

type Service struct {
	store              *store.Store
	runtime            *runtime.Runtime
	token              string
	allowedChats       map[int64]struct{}
	enabled            bool
	configErr          string
	serverURL          string
	httpClient         *http.Client
	pollTimeout        time.Duration
	sendTimeout        time.Duration
	sendMaxAttempts    int
	sendRetryBaseDelay time.Duration
	logf               func(format string, args ...any)

	mu            sync.Mutex
	started       bool
	stopping      bool
	bot           *bot.Bot
	ctx           context.Context
	cancel        context.CancelFunc
	subID         int
	notifyCh      chan outboundNotification
	notifiedTerms map[string]struct{}
	wg            sync.WaitGroup
}

func NewService(cfg config.Config, st *store.Store, rt *runtime.Runtime, opts Options) *Service {
	logFn := opts.Logf
	if logFn == nil {
		logFn = log.Printf
	}
	pollTimeout := opts.PollTimeout
	if pollTimeout <= 0 {
		pollTimeout = defaultPollTimeout
	}
	sendTimeout := opts.SendTimeout
	if sendTimeout <= 0 {
		sendTimeout = defaultSendTimeout
	}
	sendMaxAttempts := opts.SendMaxAttempts
	if sendMaxAttempts <= 0 {
		sendMaxAttempts = defaultSendMaxAttempts
	}
	sendRetryBase := opts.SendRetryBaseDelay
	if sendRetryBase <= 0 {
		sendRetryBase = defaultSendRetryBase
	}

	s := &Service{
		store:              st,
		runtime:            rt,
		allowedChats:       make(map[int64]struct{}),
		configErr:          cfg.TelegramConfigError,
		serverURL:          strings.TrimSpace(opts.ServerURL),
		httpClient:         opts.HTTPClient,
		pollTimeout:        pollTimeout,
		sendTimeout:        sendTimeout,
		sendMaxAttempts:    sendMaxAttempts,
		sendRetryBaseDelay: sendRetryBase,
		logf:               logFn,
		notifiedTerms:      make(map[string]struct{}),
	}

	if !cfg.TelegramEnabled || cfg.TelegramConfigError != "" {
		return s
	}
	token := strings.TrimSpace(cfg.TelegramBotToken)
	if token == "" || strings.ContainsAny(token, " \t\r\n/\\?#") {
		s.configErr = "NEW_AGENT_TELEGRAM_BOT_TOKEN has invalid format"
		return s
	}
	if len(cfg.TelegramAllowedChatIDs) == 0 {
		s.configErr = "NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS must contain at least one private chat ID"
		return s
	}
	for _, id := range cfg.TelegramAllowedChatIDs {
		if id <= 0 {
			s.configErr = "NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS must contain positive private chat IDs only"
			s.allowedChats = make(map[int64]struct{})
			return s
		}
		s.allowedChats[id] = struct{}{}
	}
	if st == nil || rt == nil {
		s.configErr = "telegram service requires initialized store and runtime"
		s.allowedChats = make(map[int64]struct{})
		return s
	}

	s.token = token
	s.enabled = true
	return s
}

func (s *Service) Enabled() bool {
	return s != nil && s.enabled
}

func (s *Service) ConfigError() string {
	if s == nil {
		return ""
	}
	return s.configErr
}

func (s *Service) AllowedChatCount() int {
	if s == nil {
		return 0
	}
	return len(s.allowedChats)
}

func (s *Service) isAllowedChat(chatID int64) bool {
	if s == nil || chatID <= 0 {
		return false
	}
	_, ok := s.allowedChats[chatID]
	return ok
}

func (s *Service) isStopping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopping
}

func (s *Service) currentBot() *bot.Bot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bot
}

// Start begins private-chat long polling and Store event notification delivery.
// When Telegram is disabled/unconfigured, Start is a non-blocking no-op.
func (s *Service) Start(ctx context.Context) error {
	if s == nil || !s.enabled {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return nil
	}
	httpClient := s.httpClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: s.pollTimeout + 15*time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	botOpts := []bot.Option{
		bot.WithSkipGetMe(),
		bot.WithAllowedUpdates(bot.AllowedUpdates{"message"}),
		bot.WithHTTPClient(s.pollTimeout, httpClient),
		bot.WithWorkers(1),
		bot.WithNotAsyncHandlers(),
		bot.WithDefaultHandler(s.handleUpdate),
		bot.WithErrorsHandler(func(err error) {
			if err == nil || s.isStopping() {
				return
			}
			s.logf("telegram polling error: %s", SanitizeLogText(err.Error(), s.token))
		}),
	}
	if s.serverURL != "" {
		botOpts = append(botOpts, bot.WithServerURL(s.serverURL))
	}

	b, err := bot.New(s.token, botOpts...)
	if err != nil {
		s.mu.Unlock()
		return errors.New("init telegram bot: " + SanitizeLogText(err.Error(), s.token))
	}

	runCtx, cancel := context.WithCancel(ctx)
	subID, evCh := s.store.Subscribe()
	notifyCh := make(chan outboundNotification, notifyQueueSize)

	s.bot = b
	s.ctx = runCtx
	s.cancel = cancel
	s.subID = subID
	s.notifyCh = notifyCh
	s.started = true
	s.stopping = false

	s.wg.Add(3)
	go s.pollLoop(runCtx, b)
	go s.eventLoop(runCtx, evCh, notifyCh)
	go s.notifyLoop(runCtx, notifyCh)
	s.mu.Unlock()
	return nil
}

// Stop cancels long polling, unsubscribes from Store events, and waits for all
// Telegram goroutines to exit cleanly.
func (s *Service) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return
	}
	s.stopping = true
	cancel := s.cancel
	subID := s.subID
	s.subID = 0
	s.started = false
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if subID != 0 && s.store != nil {
		s.store.Unsubscribe(subID)
	}
	s.wg.Wait()

	s.mu.Lock()
	s.bot = nil
	s.cancel = nil
	s.ctx = nil
	s.notifyCh = nil
	s.mu.Unlock()
}

func (s *Service) pollLoop(ctx context.Context, b *bot.Bot) {
	defer s.wg.Done()
	delay := defaultPollRetryBase
	for {
		b.Start(ctx)
		if ctx.Err() != nil {
			return
		}
		s.logf("telegram polling loop returned unexpectedly; retrying in %s", delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay *= 2
		if delay > defaultPollRetryMax {
			delay = defaultPollRetryMax
		}
	}
}

func (s *Service) eventLoop(ctx context.Context, evCh <-chan domain.Event, notifyCh chan<- outboundNotification) {
	defer s.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-evCh:
			if !ok {
				return
			}
			notif, send := s.buildNotificationForEvent(ctx, ev)
			if !send {
				continue
			}
			select {
			case notifyCh <- notif:
			default:
				s.logf("telegram notification queue full; dropped %s for chat=%d", ev.Type, notif.chatID)
			}
		}
	}
}

func (s *Service) notifyLoop(ctx context.Context, notifyCh <-chan outboundNotification) {
	defer s.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case n := <-notifyCh:
			_ = s.sendText(ctx, n.chatID, n.text)
		}
	}
}

func (s *Service) handleUpdate(ctx context.Context, _ *bot.Bot, update *models.Update) {
	if update == nil || update.Message == nil {
		return
	}
	msg := update.Message
	if msg.From != nil && msg.From.IsBot {
		return
	}
	if msg.Chat.Type != models.ChatTypePrivate {
		return
	}
	chatID := msg.Chat.ID
	if !s.isAllowedChat(chatID) {
		return
	}

	parsed := ParseMessageInput(msg.Text)
	if parsed.Kind == CommandEmpty {
		return
	}

	sessionID := SessionIDForChat(chatID)
	reply, shouldReply := s.dispatchCommand(ctx, chatID, sessionID, update.ID, parsed)
	if !shouldReply || strings.TrimSpace(reply) == "" {
		return
	}
	_ = s.sendText(ctx, chatID, reply)
}

func (s *Service) dispatchCommand(ctx context.Context, chatID int64, sessionID string, updateID int64, parsed ParsedCommand) (string, bool) {
	switch parsed.Kind {
	case CommandStart:
		return formatStartMessage(sessionID), true
	case CommandHelp:
		return formatHelpMessage(), true
	case CommandGoal, CommandTask:
		goal := strings.TrimSpace(parsed.Arg)
		if goal == "" {
			return "Usage: /task <goal>", true
		}
		mode := domain.TaskModeExecution
		if parsed.Kind == CommandGoal {
			mode = domain.TaskModeConversation
		}
		_, _ = s.store.EnsureSession(ctx, sessionID, fmt.Sprintf("Telegram Chat %d", chatID))
		task, dup, err := s.runtime.SubmitGoal(ctx, runtime.SubmitGoalInput{
			SessionID:      sessionID,
			Mode:           mode,
			Goal:           goal,
			IdempotencyKey: UpdateIdempotencyKey(chatID, updateID),
		})
		if err != nil {
			return "Failed to create task: " + SanitizeLogText(err.Error(), s.token), true
		}
		if dup {
			// Duplicate Telegram update delivery: task already exists; avoid noisy duplicate reply.
			return "", false
		}
		return fmt.Sprintf(
			"Task created: %s\nMode: %s\nStatus: %s\nTitle: %s\nUse /status %s to inspect progress.",
			task.ID, domain.DefaultTaskMode(task.Mode), task.Status, review.FormatSafeTaskTitle(task.Title), task.ID,
		), true

	case CommandTasks:
		tasks, err := s.store.ListTasks(ctx, sessionID)
		if err != nil {
			return "Failed to list tasks: " + SanitizeLogText(err.Error(), s.token), true
		}
		return formatTasksList(tasks), true

	case CommandStatus:
		if parsed.TargetID == "" {
			return "Usage: /status <task_id>", true
		}
		task, ok, err := s.getOwnedTask(ctx, sessionID, parsed.TargetID)
		if err != nil {
			return "Failed to read task: " + SanitizeLogText(err.Error(), s.token), true
		}
		if !ok {
			return "Task not found in this chat.", true
		}
		return s.formatTaskStatus(ctx, sessionID, task), true

	case CommandPause:
		if parsed.TargetID == "" {
			return "Usage: /pause <task_id>", true
		}
		task, ok, err := s.getOwnedTask(ctx, sessionID, parsed.TargetID)
		if err != nil {
			return "Failed to pause task: " + SanitizeLogText(err.Error(), s.token), true
		}
		if !ok {
			return "Task not found in this chat.", true
		}
		updated, err := s.runtime.ControlTask(ctx, task.ID, "pause", "")
		if err != nil {
			return "Failed to pause task: " + SanitizeLogText(err.Error(), s.token), true
		}
		return fmt.Sprintf("Task %s status: %s.", updated.ID, updated.Status), true

	case CommandResume:
		if parsed.TargetID == "" {
			return "Usage: /resume <task_id> [instruction]", true
		}
		task, ok, err := s.getOwnedTask(ctx, sessionID, parsed.TargetID)
		if err != nil {
			return "Failed to resume task: " + SanitizeLogText(err.Error(), s.token), true
		}
		if !ok {
			return "Task not found in this chat.", true
		}
		updated, err := s.runtime.ControlTask(ctx, task.ID, "resume", parsed.Arg)
		if err != nil {
			if errors.Is(err, store.ErrInvalidTransition) {
				return fmt.Sprintf("Cannot resume task %s (current status: %s).", task.ID, task.Status), true
			}
			return "Failed to resume task: " + SanitizeLogText(err.Error(), s.token), true
		}
		if parsed.Arg != "" {
			return fmt.Sprintf("Task %s resumed with instruction. Status: %s.", updated.ID, updated.Status), true
		}
		return fmt.Sprintf("Task %s resumed. Status: %s.", updated.ID, updated.Status), true

	case CommandCancel:
		if parsed.TargetID == "" {
			return "Usage: /cancel <task_id>", true
		}
		task, ok, err := s.getOwnedTask(ctx, sessionID, parsed.TargetID)
		if err != nil {
			return "Failed to cancel task: " + SanitizeLogText(err.Error(), s.token), true
		}
		if !ok {
			return "Task not found in this chat.", true
		}
		updated, err := s.runtime.ControlTask(ctx, task.ID, "cancel", "")
		if err != nil {
			return "Failed to cancel task: " + SanitizeLogText(err.Error(), s.token), true
		}
		return fmt.Sprintf("Task %s status: %s.", updated.ID, updated.Status), true

	case CommandInstruct:
		if parsed.TargetID == "" || strings.TrimSpace(parsed.Arg) == "" {
			return "Usage: /instruct <task_id> <text>", true
		}
		task, ok, err := s.getOwnedTask(ctx, sessionID, parsed.TargetID)
		if err != nil {
			return "Failed to instruct task: " + SanitizeLogText(err.Error(), s.token), true
		}
		if !ok {
			return "Task not found in this chat.", true
		}
		updated, err := s.runtime.ControlTask(ctx, task.ID, "steer", parsed.Arg)
		if err != nil {
			if errors.Is(err, store.ErrInvalidTransition) {
				return fmt.Sprintf("Cannot instruct task %s (current status: %s).", task.ID, task.Status), true
			}
			return "Failed to instruct task: " + SanitizeLogText(err.Error(), s.token), true
		}
		return fmt.Sprintf("Instruction applied to task %s. Status: %s.", updated.ID, updated.Status), true

	case CommandApprovals:
		approvals, err := s.runtime.ListToolApprovals(ctx, store.ToolApprovalFilter{
			Status:    string(domain.ToolApprovalPending),
			SessionID: sessionID,
			Limit:     defaultMaxApprovalList,
		})
		if err != nil {
			return "Failed to list approvals: " + SanitizeLogText(err.Error(), s.token), true
		}
		owned := make([]domain.ToolApproval, 0, len(approvals))
		for _, a := range approvals {
			if a.SessionID == sessionID && a.Status == domain.ToolApprovalPending {
				owned = append(owned, a)
			}
		}
		return formatApprovalsList(owned), true

	case CommandApprove:
		if parsed.TargetID == "" {
			return "Usage: /approve <approval_id>", true
		}
		return s.handleApprovalDecision(ctx, sessionID, parsed.TargetID, true, parsed.Arg), true

	case CommandReject:
		if parsed.TargetID == "" {
			return "Usage: /reject <approval_id>", true
		}
		return s.handleApprovalDecision(ctx, sessionID, parsed.TargetID, false, parsed.Arg), true

	default:
		return "Unknown command. Send /help for available commands.", true
	}
}

func (s *Service) handleApprovalDecision(ctx context.Context, sessionID, approvalID string, approve bool, note string) string {
	approval, ok, err := s.getOwnedApproval(ctx, sessionID, approvalID)
	if err != nil {
		return "Failed to load approval: " + SanitizeLogText(err.Error(), s.token)
	}
	if !ok {
		return "Approval not found in this chat."
	}

	trimmedNote := strings.TrimSpace(note)
	if trimmedNote == "" {
		if approve {
			trimmedNote = "approved via telegram"
		} else {
			trimmedNote = "rejected via telegram"
		}
	}

	var decided domain.ToolApproval
	if approve {
		decided, err = s.runtime.ApproveToolApproval(ctx, approval.ID, trimmedNote)
	} else {
		decided, err = s.runtime.RejectToolApproval(ctx, approval.ID, trimmedNote)
	}
	if err != nil {
		if errors.Is(err, store.ErrApprovalExpired) {
			return fmt.Sprintf("Approval %s has expired (default deny).", approval.ID)
		}
		if errors.Is(err, store.ErrInvalidTransition) {
			status := decided.Status
			if status == "" {
				status = approval.Status
			}
			return fmt.Sprintf("Approval %s can no longer be updated (status: %s).", approval.ID, status)
		}
		return "Failed to update approval: " + SanitizeLogText(err.Error(), s.token)
	}

	actionWord := "rejected"
	if approve {
		actionWord = "approved once"
	}
	return fmt.Sprintf("Approval %s %s for task %s (%s).", decided.ID, actionWord, decided.TaskID, decided.ToolName)
}

func (s *Service) getOwnedTask(ctx context.Context, sessionID, taskID string) (domain.Task, bool, error) {
	id := strings.TrimSpace(taskID)
	if id == "" {
		return domain.Task{}, false, nil
	}
	task, err := s.store.GetTask(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return domain.Task{}, false, nil
	}
	if err != nil {
		return domain.Task{}, false, err
	}
	if task.SessionID != sessionID {
		return domain.Task{}, false, nil
	}
	return task, true, nil
}

func (s *Service) getOwnedApproval(ctx context.Context, sessionID, approvalID string) (domain.ToolApproval, bool, error) {
	id := strings.TrimSpace(approvalID)
	if id == "" {
		return domain.ToolApproval{}, false, nil
	}
	approval, err := s.runtime.GetToolApproval(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return domain.ToolApproval{}, false, nil
	}
	if err != nil {
		return domain.ToolApproval{}, false, err
	}
	if approval.SessionID != sessionID {
		return domain.ToolApproval{}, false, nil
	}
	// Defense in depth: verify the backing task also belongs to this chat session.
	task, ok, err := s.getOwnedTask(ctx, sessionID, approval.TaskID)
	if err != nil {
		return domain.ToolApproval{}, false, err
	}
	if !ok || task.SessionID != sessionID {
		return domain.ToolApproval{}, false, nil
	}
	return approval, true, nil
}

func (s *Service) buildNotificationForEvent(ctx context.Context, ev domain.Event) (outboundNotification, bool) {
	chatID, ok := ParseChatIDFromSession(ev.SessionID)
	if !ok || !s.isAllowedChat(chatID) {
		return outboundNotification{}, false
	}

	switch ev.Type {
	case "tool.approval.requested":
		var payload struct {
			Approval domain.ToolApproval `json:"approval"`
		}
		if err := json.Unmarshal(ev.PayloadJSON, &payload); err != nil {
			return outboundNotification{}, false
		}
		a := payload.Approval
		if a.ID == "" || a.SessionID != ev.SessionID || a.Status != domain.ToolApprovalPending {
			return outboundNotification{}, false
		}
		// Verify owning task belongs to this exact session.
		if a.TaskID != "" {
			task, okTask, err := s.getOwnedTask(ctx, ev.SessionID, a.TaskID)
			if err != nil || !okTask || task.SessionID != ev.SessionID {
				return outboundNotification{}, false
			}
		}
		return outboundNotification{
			chatID: chatID,
			text:   formatApprovalNotification(a),
		}, true

	case "task.updated":
		var payload struct {
			Task domain.Task `json:"task"`
		}
		if err := json.Unmarshal(ev.PayloadJSON, &payload); err != nil {
			return outboundNotification{}, false
		}
		t := payload.Task
		if t.ID == "" || t.SessionID != ev.SessionID || t.ParentTaskID != "" {
			return outboundNotification{}, false
		}
		if t.Status != domain.TaskCompleted && t.Status != domain.TaskFailed {
			return outboundNotification{}, false
		}
		if !s.markTerminalNotified(t.ID, t.Revision) {
			return outboundNotification{}, false
		}
		latestOutput := ""
		if t.Status == domain.TaskCompleted {
			latestOutput = s.latestAssistantOutput(ctx, t.ID)
		}
		return outboundNotification{
			chatID: chatID,
			text:   formatTerminalTaskNotification(t, latestOutput),
		}, true

	default:
		return outboundNotification{}, false
	}
}

func (s *Service) markTerminalNotified(taskID string, revision int64) bool {
	key := fmt.Sprintf("%s:%d", taskID, revision)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, seen := s.notifiedTerms[key]; seen {
		return false
	}
	if len(s.notifiedTerms) >= maxTerminalDedupKeys {
		s.notifiedTerms = make(map[string]struct{}, maxTerminalDedupKeys/2)
	}
	s.notifiedTerms[key] = struct{}{}
	return true
}

func (s *Service) latestAssistantOutput(ctx context.Context, taskID string) string {
	msgs, err := s.store.ListMessagesByTask(ctx, taskID, 50)
	if err != nil {
		return ""
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && strings.TrimSpace(msgs[i].Content) != "" {
			return strings.TrimSpace(msgs[i].Content)
		}
	}
	return ""
}

func (s *Service) formatTaskStatus(ctx context.Context, sessionID string, task domain.Task) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Task: %s\n", task.ID)
	fmt.Fprintf(&sb, "Mode: %s\n", domain.DefaultTaskMode(task.Mode))
	fmt.Fprintf(&sb, "Status: %s (rev %d)\n", task.Status, task.Revision)
	fmt.Fprintf(&sb, "Title: %s\n", review.FormatSafeTaskTitle(task.Title))
	if task.NextStep != "" {
		fmt.Fprintf(&sb, "Next: %s\n", clipSafeText(task.NextStep, 240))
	}
	if task.ErrorReason != "" {
		fmt.Fprintf(&sb, "Error: %s\n", clipSafeText(task.ErrorReason, 320))
	}
	fmt.Fprintf(&sb, "Usage: steps=%d/%d tools=%d/%d tokens=%d/%d\n",
		task.Usage.Steps, task.Budget.MaxSteps,
		task.Usage.ToolCalls, task.Budget.MaxToolCalls,
		task.Usage.TokensIn+task.Usage.TokensOut, task.Budget.MaxTokens,
	)

	if arts, err := s.store.ListArtifacts(ctx, task.ID); err == nil && len(arts) > 0 {
		verified := 0
		for _, a := range arts {
			if a.Verified {
				verified++
			}
		}
		fmt.Fprintf(&sb, "Artifacts: %d (%d verified)\n", len(arts), verified)
	}

	if approvals, err := s.runtime.ListToolApprovals(ctx, store.ToolApprovalFilter{
		Status:    string(domain.ToolApprovalPending),
		TaskID:    task.ID,
		SessionID: sessionID,
		Limit:     5,
	}); err == nil && len(approvals) > 0 {
		ids := make([]string, 0, len(approvals))
		for _, a := range approvals {
			if a.SessionID == sessionID && a.Status == domain.ToolApprovalPending {
				ids = append(ids, a.ID)
			}
		}
		if len(ids) > 0 {
			fmt.Fprintf(&sb, "Pending approvals: %s (use /approvals)\n", strings.Join(ids, ", "))
		}
	}

	if out := s.latestAssistantOutput(ctx, task.ID); out != "" {
		fmt.Fprintf(&sb, "Latest output:\n%s", clipSafeText(out, 1200))
	}
	return strings.TrimSpace(sb.String())
}

func (s *Service) sendText(ctx context.Context, chatID int64, text string) error {
	b := s.currentBot()
	if b == nil {
		return errors.New("telegram bot not started")
	}
	bounded := BoundTelegramText(text, MaxTelegramMessageUnits)
	if strings.TrimSpace(bounded) == "" {
		return nil
	}

	var lastErr error
	delay := s.sendRetryBaseDelay
	for attempt := 1; attempt <= s.sendMaxAttempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reqCtx, cancel := context.WithTimeout(ctx, s.sendTimeout)
		_, err := b.SendMessage(reqCtx, &bot.SendMessageParams{
			ChatID: chatID,
			Text:   bounded,
		})
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return ctx.Err()
		}
		if isPermanentTelegramError(err) {
			break
		}
		if attempt < s.sendMaxAttempts {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			delay *= 2
			if delay > 5*time.Second {
				delay = 5 * time.Second
			}
		}
	}

	safeErr := SanitizeLogText(lastErr.Error(), s.token)
	s.logf("telegram sendMessage failed (chat=%d): %s", chatID, safeErr)
	return errors.New(safeErr)
}

func isPermanentTelegramError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "429") || strings.Contains(msg, "too many requests") {
		return false
	}
	for _, marker := range []string{"bad request", "unauthorized", "forbidden", "chat not found", "bot was blocked"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func formatStartMessage(sessionID string) string {
	return fmt.Sprintf(
		"Connected to new-agent (private chat session: %s).\n"+
			"Send plain text to start a conversation task, or /task <goal> to create an execution task.\n"+
			"Send /help to see all task and approval commands.",
		sessionID,
	)
}

func formatHelpMessage() string {
	return strings.Join([]string{
		"Available commands:",
		"- <text> : Start a conversation task in this chat",
		"- /task <goal> : Create an execution task in this chat",
		"- /tasks : List recent tasks in this chat",
		"- /status <id> : Inspect a task's status and latest output",
		"- /pause <id> : Pause a task",
		"- /resume <id> [instruction] : Resume a paused/failed task",
		"- /cancel <id> : Cancel a task",
		"- /instruct <id> <text> : Send steering instruction to a task",
		"- /approvals : List pending tool approvals for this chat",
		"- /approve <id> : Approve a pending high-risk tool call once",
		"- /reject <id> : Reject a pending high-risk tool call",
		"- /start, /help : Show session info or this help",
	}, "\n")
}

func formatTasksList(tasks []domain.Task) string {
	if len(tasks) == 0 {
		return "No tasks in this chat yet. Send any text or /task <goal> to create one."
	}
	limit := len(tasks)
	if limit > defaultMaxTasksList {
		limit = defaultMaxTasksList
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Tasks in this chat (%d shown of %d):\n", limit, len(tasks))
	for i := 0; i < limit; i++ {
		t := tasks[i]
		fmt.Fprintf(&sb, "- %s [%s/%s] %s\n", t.ID, domain.DefaultTaskMode(t.Mode), t.Status, review.FormatSafeTaskTitle(t.Title))
	}
	sb.WriteString("Use /status <id> for details.")
	return sb.String()
}

func formatApprovalsList(approvals []domain.ToolApproval) string {
	if len(approvals) == 0 {
		return "No pending tool approvals in this chat."
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Pending tool approvals (%d):\n", len(approvals))
	for _, a := range approvals {
		fmt.Fprintf(&sb,
			"- %s | task=%s | tool=%s | risk=%d/100 | expires=%s\n  Summary: %s\n  Approve: /approve %s | Reject: /reject %s\n",
			a.ID,
			a.TaskID,
			a.ToolName,
			a.RiskScore,
			a.ExpiresAt.UTC().Format(time.RFC3339),
			clipSafeText(a.ArgsSummary, 300),
			a.ID,
			a.ID,
		)
	}
	return strings.TrimSpace(sb.String())
}

func formatApprovalNotification(a domain.ToolApproval) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Tool approval required: %s\n", a.ID)
	fmt.Fprintf(&sb, "Task: %s (%s)\n", a.TaskID, review.FormatSafeTaskTitle(a.TaskTitle))
	fmt.Fprintf(&sb, "Tool: %s | Risk: %d/100\n", a.ToolName, a.RiskScore)
	if a.ReviewReason != "" {
		fmt.Fprintf(&sb, "Reason: %s\n", clipSafeText(a.ReviewReason, 320))
	}
	if a.ArgsSummary != "" {
		fmt.Fprintf(&sb, "Proposed operation (redacted):\n%s\n", clipSafeText(a.ArgsSummary, 1600))
	}
	fmt.Fprintf(&sb, "Expires (UTC): %s (default deny on timeout)\n", a.ExpiresAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&sb, "Reply with:\n/approve %s\n/reject %s", a.ID, a.ID)
	return sb.String()
}

func formatTerminalTaskNotification(t domain.Task, latestOutput string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Task %s %s.\n", t.ID, t.Status)
	fmt.Fprintf(&sb, "Title: %s\n", review.FormatSafeTaskTitle(t.Title))
	if t.Status == domain.TaskFailed {
		if t.ErrorReason != "" {
			fmt.Fprintf(&sb, "Error: %s\n", clipSafeText(t.ErrorReason, 400))
		}
		fmt.Fprintf(&sb, "Use /status %s or /resume %s <instruction>.", t.ID, t.ID)
		return sb.String()
	}
	if latestOutput != "" {
		fmt.Fprintf(&sb, "Summary:\n%s", clipSafeText(latestOutput, 1600))
		return sb.String()
	}
	fmt.Fprintf(&sb, "Use /status %s for details.", t.ID)
	return sb.String()
}

func clipSafeText(raw string, maxRunes int) string {
	redacted := strings.TrimSpace(review.RedactSecrets(raw))
	runes := []rune(redacted)
	if maxRunes > 0 && len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "..."
	}
	return redacted
}
