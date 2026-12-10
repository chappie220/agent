package tools

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/review"
	"github.com/local/new-agent/internal/store"
)

var (
	ErrApprovalRejected      = errors.New("tool execution rejected by user")
	ErrApprovalTimeout       = errors.New("tool approval timed out (default deny)")
	ErrApprovalNotConfigured = errors.New("tool approval service not configured")
)

type ApprovalRequest struct {
	SessionID    string
	TaskID       string
	RunID        string
	StepID       string
	ActionID     string
	ToolName     string
	ArgsSHA256   string
	ArgsSummary  string
	TaskTitle    string
	RiskScore    int
	ReviewReason string
	ReviewModel  string
}

// ApprovalService coordinates human-in-the-loop approval for high-risk (>60)
// exec_cmd and browser_interact operations with a 5-minute default-deny window.
type ApprovalService interface {
	RequestAndWait(ctx context.Context, req ApprovalRequest) (domain.ToolApproval, bool, error)
	Approve(ctx context.Context, approvalID, note string) (domain.ToolApproval, error)
	Reject(ctx context.Context, approvalID, note string) (domain.ToolApproval, error)
	Get(ctx context.Context, approvalID string) (domain.ToolApproval, error)
	List(ctx context.Context, filter store.ToolApprovalFilter) ([]domain.ToolApproval, error)
}

// StoreApprovalService persists pending approvals in SQLite, wakes waiting tool
// calls immediately upon human decision, and enforces single-use operation binding.
type StoreApprovalService struct {
	store *store.Store

	mu      sync.Mutex
	timeout time.Duration
	nowFunc func() time.Time
	waiters map[string]chan domain.ToolApproval
}

func NewStoreApprovalService(st *store.Store) *StoreApprovalService {
	return &StoreApprovalService{
		store:   st,
		timeout: review.DefaultApprovalTimeout,
		nowFunc: func() time.Time { return time.Now().UTC() },
		waiters: make(map[string]chan domain.ToolApproval),
	}
}

func (s *StoreApprovalService) SetTimeout(d time.Duration) {
	if s == nil || d <= 0 {
		return
	}
	s.mu.Lock()
	s.timeout = d
	s.mu.Unlock()
}

func (s *StoreApprovalService) SetClock(fn func() time.Time) {
	if s == nil || fn == nil {
		return
	}
	s.mu.Lock()
	s.nowFunc = fn
	s.mu.Unlock()
}

func (s *StoreApprovalService) now() time.Time {
	s.mu.Lock()
	fn := s.nowFunc
	s.mu.Unlock()
	if fn == nil {
		return time.Now().UTC()
	}
	return fn().UTC()
}

func (s *StoreApprovalService) getTimeout() time.Duration {
	s.mu.Lock()
	d := s.timeout
	s.mu.Unlock()
	if d <= 0 {
		return review.DefaultApprovalTimeout
	}
	return d
}

func (s *StoreApprovalService) notifyWaiter(id string, approval domain.ToolApproval) {
	s.mu.Lock()
	ch, ok := s.waiters[id]
	s.mu.Unlock()
	if !ok {
		return
	}
	select {
	case ch <- approval:
	default:
	}
}

func (s *StoreApprovalService) RequestAndWait(ctx context.Context, req ApprovalRequest) (domain.ToolApproval, bool, error) {
	if s == nil || s.store == nil {
		return domain.ToolApproval{}, false, ErrApprovalNotConfigured
	}
	if err := ctx.Err(); err != nil {
		return domain.ToolApproval{}, false, err
	}

	timeout := s.getTimeout()
	now := s.now()
	approvalID := "apr_" + uuid.NewString()[:12]
	ch := make(chan domain.ToolApproval, 1)

	s.mu.Lock()
	s.waiters[approvalID] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waiters, approvalID)
		s.mu.Unlock()
	}()

	approval, err := s.store.CreateToolApproval(ctx, store.CreateToolApprovalInput{
		ID:           approvalID,
		SessionID:    req.SessionID,
		TaskID:       req.TaskID,
		RunID:        req.RunID,
		StepID:       req.StepID,
		ActionID:     req.ActionID,
		ToolName:     req.ToolName,
		ArgsSHA256:   req.ArgsSHA256,
		ArgsSummary:  req.ArgsSummary,
		TaskTitle:    req.TaskTitle,
		RiskScore:    req.RiskScore,
		ReviewReason: req.ReviewReason,
		ReviewModel:  req.ReviewModel,
		ExpiresAt:    now.Add(timeout),
		Now:          now,
	})
	if err != nil {
		return domain.ToolApproval{}, false, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case decided := <-ch:
		if err := ctx.Err(); err != nil {
			cancelled, _, _ := s.store.CancelToolApproval(context.Background(), approval.ID, "cancelled before approval execution", s.now())
			return cancelled, false, err
		}
		switch decided.Status {
		case domain.ToolApprovalApproved:
			consumed, cerr := s.store.ConsumeToolApproval(
				context.Background(),
				approval.ID,
				req.TaskID,
				req.ActionID,
				req.ToolName,
				req.ArgsSHA256,
				s.now(),
			)
			if cerr != nil {
				return consumed, false, cerr
			}
			return consumed, true, nil
		case domain.ToolApprovalRejected:
			return decided, false, ErrApprovalRejected
		case domain.ToolApprovalExpired:
			return decided, false, ErrApprovalTimeout
		default:
			return decided, false, fmt.Errorf("tool approval ended in status %s", decided.Status)
		}

	case <-timer.C:
		expired, _, eerr := s.store.ExpireToolApproval(context.Background(), approval.ID, s.now())
		if eerr != nil {
			return expired, false, eerr
		}
		if expired.Status == domain.ToolApprovalApproved {
			if err := ctx.Err(); err != nil {
				cancelled, _, _ := s.store.CancelToolApproval(context.Background(), approval.ID, "cancelled before approval execution", s.now())
				return cancelled, false, err
			}
			consumed, cerr := s.store.ConsumeToolApproval(
				context.Background(),
				approval.ID,
				req.TaskID,
				req.ActionID,
				req.ToolName,
				req.ArgsSHA256,
				s.now(),
			)
			if cerr != nil {
				return consumed, false, cerr
			}
			return consumed, true, nil
		}
		return expired, false, ErrApprovalTimeout

	case <-ctx.Done():
		cancelled, _, _ := s.store.CancelToolApproval(context.Background(), approval.ID, "cancelled while waiting for approval", s.now())
		return cancelled, false, ctx.Err()
	}
}

func (s *StoreApprovalService) Approve(ctx context.Context, approvalID, note string) (domain.ToolApproval, error) {
	return s.decide(ctx, approvalID, true, note)
}

func (s *StoreApprovalService) Reject(ctx context.Context, approvalID, note string) (domain.ToolApproval, error) {
	return s.decide(ctx, approvalID, false, note)
}

func (s *StoreApprovalService) decide(ctx context.Context, approvalID string, approve bool, note string) (domain.ToolApproval, error) {
	if s == nil || s.store == nil {
		return domain.ToolApproval{}, ErrApprovalNotConfigured
	}
	decided, err := s.store.DecideToolApproval(ctx, approvalID, approve, note, s.now())
	if err != nil {
		if errors.Is(err, store.ErrApprovalExpired) {
			s.notifyWaiter(approvalID, decided)
		}
		return decided, err
	}
	s.notifyWaiter(approvalID, decided)
	return decided, nil
}

func (s *StoreApprovalService) Get(ctx context.Context, approvalID string) (domain.ToolApproval, error) {
	if s == nil || s.store == nil {
		return domain.ToolApproval{}, ErrApprovalNotConfigured
	}
	return s.store.GetToolApproval(ctx, approvalID)
}

func (s *StoreApprovalService) List(ctx context.Context, filter store.ToolApprovalFilter) ([]domain.ToolApproval, error) {
	if s == nil || s.store == nil {
		return nil, ErrApprovalNotConfigured
	}
	return s.store.ListToolApprovals(ctx, filter)
}
