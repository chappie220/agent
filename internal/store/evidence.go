package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/local/new-agent/internal/domain"
)

const (
	EvidenceKindVerifyFile        = "verify_file"
	EvidenceKindTestResult        = "test_result"
	EvidenceKindTestResultPending = "test_result_pending"
	EvidenceKindTestResultFailed  = "test_result_failed"
)

var (
	maxFingerprintFileBytes  int64 = 64 << 20
	maxFingerprintTotalBytes int64 = 256 << 20
	maxFingerprintFiles            = 10000
)

type TestResultPayload struct {
	TaskID               string    `json:"task_id"`
	RunID                string    `json:"run_id"`
	ActionID             string    `json:"action_id,omitempty"`
	Target               string    `json:"target"`
	Command              string    `json:"command"`
	Args                 []string  `json:"args,omitempty"`
	Status               string    `json:"status,omitempty"`
	ExitCode             int       `json:"exit_code"`
	Passed               bool      `json:"passed"`
	FailureReason        string    `json:"failure_reason,omitempty"`
	OutputSHA256         string    `json:"output_sha256"`
	WorkspaceFingerprint string    `json:"workspace_fingerprint"`
	InputPaths           []string  `json:"input_paths,omitempty"`
	VerifiedAt           time.Time `json:"verified_at"`
}

// TestResultAttempt identifies a single durable test_result attempt row created before
// command execution and finalized after execution completes.
type TestResultAttempt struct {
	EvidenceID string
	ArtifactID string
	TaskID     string
	RunID      string
}

// ComputeWorkspaceFingerprint computes a deterministic SHA-256 fingerprint over
// either the specified workspace-relative inputPaths or all regular files inside wsDir,
// strictly confined via os.OpenRoot so escaping symlinks cannot pollute the fingerprint.
// It fails closed instead of silently truncating oversized files or exceeding scan bounds.
func ComputeWorkspaceFingerprint(wsDir string, inputPaths []string) (string, error) {
	trimmed := strings.TrimSpace(wsDir)
	if trimmed == "" {
		return "", fmt.Errorf("workspace directory is required")
	}
	absWs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(absWs)
	if err != nil {
		return "", err
	}
	defer root.Close()

	var relPaths []string
	if len(inputPaths) > 0 {
		seen := make(map[string]struct{}, len(inputPaths))
		for _, raw := range inputPaths {
			clean := path.Clean(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
			if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
				return "", fmt.Errorf("invalid workspace input path %q", raw)
			}
			if _, dup := seen[clean]; dup {
				continue
			}
			seen[clean] = struct{}{}
			relPaths = append(relPaths, clean)
		}
		if len(relPaths) > maxFingerprintFiles {
			return "", fmt.Errorf("declared input_paths count %d exceeds fingerprint limit (%d)", len(relPaths), maxFingerprintFiles)
		}
		sort.Strings(relPaths)
	} else {
		err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if rel == "." {
					return walkErr
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			cleanRel := path.Clean(filepath.ToSlash(rel))
			if d.Type()&fs.ModeSymlink != 0 {
				info, serr := root.Stat(cleanRel)
				if serr != nil {
					if errors.Is(serr, fs.ErrNotExist) {
						return nil
					}
					return fmt.Errorf("workspace symlink %q rejected: %w", cleanRel, serr)
				}
				if !info.Mode().IsRegular() {
					return nil
				}
			} else if !d.Type().IsRegular() {
				return nil
			}
			if len(relPaths) >= maxFingerprintFiles {
				return fmt.Errorf("workspace file count exceeds fingerprint limit (%d)", maxFingerprintFiles)
			}
			relPaths = append(relPaths, cleanRel)
			return nil
		})
		if err != nil {
			return "", err
		}
		sort.Strings(relPaths)
	}

	manifest := sha256.New()
	var totalBytes int64
	for _, rel := range relPaths {
		f, oerr := root.Open(rel)
		if oerr != nil {
			if len(inputPaths) > 0 && errors.Is(oerr, fs.ErrNotExist) {
				// Record missing declared input deterministically so creation/deletion changes the hash.
				_, _ = fmt.Fprintf(manifest, "missing:%s\n", rel)
				continue
			}
			return "", fmt.Errorf("open workspace input %q: %w", rel, oerr)
		}
		info, serr := f.Stat()
		if serr != nil {
			_ = f.Close()
			return "", fmt.Errorf("stat opened workspace input %q: %w", rel, serr)
		}
		if !info.Mode().IsRegular() {
			_ = f.Close()
			if len(inputPaths) > 0 {
				_, _ = fmt.Fprintf(manifest, "nonregular:%s\n", rel)
				continue
			}
			continue
		}
		if rinfo, rerr := root.Stat(rel); rerr != nil || !os.SameFile(info, rinfo) {
			_ = f.Close()
			return "", fmt.Errorf("workspace input %q changed during fingerprinting", rel)
		}
		if info.Size() > maxFingerprintFileBytes {
			_ = f.Close()
			return "", fmt.Errorf("workspace input %q exceeds maximum fingerprint file size (%d bytes)", rel, maxFingerprintFileBytes)
		}
		fh := sha256.New()
		n, cerr := io.Copy(fh, io.LimitReader(f, maxFingerprintFileBytes+1))
		_ = f.Close()
		if cerr != nil {
			return "", cerr
		}
		if n > maxFingerprintFileBytes {
			return "", fmt.Errorf("workspace input %q exceeded maximum fingerprint file size (%d bytes) while reading", rel, maxFingerprintFileBytes)
		}
		totalBytes += n
		if totalBytes > maxFingerprintTotalBytes {
			return "", fmt.Errorf("workspace total size exceeds maximum fingerprint budget (%d bytes)", maxFingerprintTotalBytes)
		}
		_, _ = fmt.Fprintf(manifest, "file:%s:%d:%s\n", rel, n, hex.EncodeToString(fh.Sum(nil)))
	}
	return hex.EncodeToString(manifest.Sum(nil)), nil
}

func insertAcceptanceRulesTx(ctx context.Context, tx *sql.Tx, taskID, acceptanceCriteria string, createdAt time.Time) error {
	rules := domain.DeriveAcceptanceRules(acceptanceCriteria)
	if len(rules) == 0 {
		return nil
	}
	ts := nowStr(createdAt)
	for _, r := range rules {
		id := "rule_" + uuid.NewString()[:12]
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_acceptance_rules(
				id, task_id, rule_index, fingerprint, raw_text, kind, target_path, expected_value, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, taskID, r.Index, r.Fingerprint, r.RawText, string(r.Kind), r.TargetPath, r.ExpectedValue, ts,
		); err != nil {
			return err
		}
	}
	return nil
}

// ListAcceptanceRules returns the immutable server-side acceptance rules persisted for a task.
// For legacy tasks created before migration v7, it deterministically derives rules from the
// immutable tasks.acceptance_criteria column.
func (s *Store) ListAcceptanceRules(ctx context.Context, taskID string) ([]domain.AcceptanceRule, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, task_id, rule_index, fingerprint, raw_text, kind, target_path, expected_value, created_at
		FROM task_acceptance_rules
		WHERE task_id = ?
		ORDER BY rule_index ASC, id ASC`, taskID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.AcceptanceRule
	for rows.Next() {
		var r domain.AcceptanceRule
		var kindStr, cStr string
		if err := rows.Scan(
			&r.ID, &r.TaskID, &r.Index, &r.Fingerprint, &r.RawText,
			&kindStr, &r.TargetPath, &r.ExpectedValue, &cStr,
		); err != nil {
			return nil, err
		}
		r.Kind = domain.AcceptanceRuleKind(kindStr)
		r.CreatedAt = parseTime(cStr)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > 0 {
		return out, nil
	}

	task, err := s.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	derived := domain.DeriveAcceptanceRules(task.AcceptanceCriteria)
	for i := range derived {
		derived[i].TaskID = task.ID
		derived[i].CreatedAt = task.CreatedAt
	}
	return derived, nil
}

func listAcceptanceRulesTx(ctx context.Context, tx *sql.Tx, taskID, acceptanceCriteria string) ([]domain.AcceptanceRule, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, task_id, rule_index, fingerprint, raw_text, kind, target_path, expected_value, created_at
		FROM task_acceptance_rules
		WHERE task_id = ?
		ORDER BY rule_index ASC, id ASC`, taskID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.AcceptanceRule
	for rows.Next() {
		var r domain.AcceptanceRule
		var kindStr, cStr string
		if err := rows.Scan(
			&r.ID, &r.TaskID, &r.Index, &r.Fingerprint, &r.RawText,
			&kindStr, &r.TargetPath, &r.ExpectedValue, &cStr,
		); err != nil {
			return nil, err
		}
		r.Kind = domain.AcceptanceRuleKind(kindStr)
		r.CreatedAt = parseTime(cStr)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > 0 {
		return out, nil
	}
	return domain.DeriveAcceptanceRules(acceptanceCriteria), nil
}

type RecordCompletionEvidenceInput struct {
	TaskID               string
	RunID                string
	CriterionFingerprint string
	CriterionText        string
	ArtifactID           string
	ArtifactPath         string
	ArtifactSHA256       string
	EvidenceKind         string
}

// RecordCompletionEvidence persists an explicit evidence ledger entry binding a task/run,
// an exact acceptance criterion fingerprint/text, and a verified non-command-log artifact
// belonging to the same task whose persisted path and SHA-256 match the input.
func (s *Store) RecordCompletionEvidence(ctx context.Context, in RecordCompletionEvidenceInput) (domain.CompletionEvidence, error) {
	taskID := strings.TrimSpace(in.TaskID)
	runID := strings.TrimSpace(in.RunID)
	rawCritText := strings.TrimSpace(in.CriterionText)
	reqCritFP := strings.TrimSpace(in.CriterionFingerprint)
	artID := strings.TrimSpace(in.ArtifactID)
	artPath := strings.TrimSpace(in.ArtifactPath)
	artSHA := strings.TrimSpace(in.ArtifactSHA256)
	kind := strings.TrimSpace(in.EvidenceKind)
	if kind == "" {
		kind = "verify_file"
	}

	if taskID == "" || rawCritText == "" || artID == "" || artPath == "" || artSHA == "" {
		return domain.CompletionEvidence{}, fmt.Errorf("%w: task_id, criterion_text, artifact_id, artifact_path, and artifact_sha256 are required", ErrInvalidInput)
	}
	if kind == "command_log" {
		return domain.CompletionEvidence{}, fmt.Errorf("%w: command_log cannot be recorded as completion evidence", ErrInvalidInput)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.CompletionEvidence{}, err
	}

	var sessionID, acceptanceCriteria string
	err = tx.QueryRowContext(ctx, `SELECT session_id, acceptance_criteria FROM tasks WHERE id = ?`, taskID).
		Scan(&sessionID, &acceptanceCriteria)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, err
	}

	rules, rerr := listAcceptanceRulesTx(ctx, tx, taskID, acceptanceCriteria)
	if rerr != nil {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, rerr
	}
	matchedRule, ok := domain.MatchAcceptanceRule(rules, rawCritText)
	if !ok {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: criterion does not match any acceptance rule on task %s", ErrInvalidInput, taskID)
	}
	if reqCritFP != "" && reqCritFP != matchedRule.Fingerprint {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: criterion_fingerprint does not match normalized criterion text", ErrInvalidInput)
	}
	if matchedRule.Kind == domain.RuleUnknown {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: unknown/unverifiable acceptance rule cannot be satisfied", ErrInvalidInput)
	}

	var artTaskID, artKind, storedPath, storedSHA string
	var verifiedInt int
	err = tx.QueryRowContext(ctx, `
		SELECT task_id, kind, path, sha256, verified
		FROM artifacts
		WHERE id = ?`, artID,
	).Scan(&artTaskID, &artKind, &storedPath, &storedSHA, &verifiedInt)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: artifact %s", ErrNotFound, artID)
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, err
	}
	if artTaskID != taskID {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: artifact %s does not belong to task %s", ErrInvalidInput, artID, taskID)
	}
	isNonPassingTestResult := matchedRule.Kind == domain.RuleTestResult &&
		(kind == EvidenceKindTestResultFailed || kind == EvidenceKindTestResultPending) &&
		artKind == "test_result"
	if verifiedInt != 1 && !isNonPassingTestResult {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: artifact %s is not verified", ErrInvalidInput, artID)
	}
	if artKind == "command_log" {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: command_log artifact %s cannot satisfy completion criteria", ErrInvalidInput, artID)
	}
	if matchedRule.Kind == domain.RuleTestResult {
		if artKind != "test_result" || (kind != EvidenceKindTestResult && kind != EvidenceKindTestResultFailed && kind != EvidenceKindTestResultPending) {
			_ = tx.Rollback()
			return domain.CompletionEvidence{}, fmt.Errorf("%w: test_result rule requires test_result artifact and evidence kind", ErrInvalidInput)
		}
	} else if artKind == "test_result" || kind == EvidenceKindTestResult || kind == EvidenceKindTestResultFailed || kind == EvidenceKindTestResultPending {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: test_result evidence can only bind to a test_result rule", ErrInvalidInput)
	}
	if storedPath == "" || storedPath != artPath {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: artifact path does not match persisted artifact %s", ErrInvalidInput, artID)
	}
	if storedSHA == "" || storedSHA != artSHA {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: artifact sha256 does not match persisted artifact %s", ErrInvalidInput, artID)
	}

	now := time.Now().UTC()
	rec := domain.CompletionEvidence{
		ID:                   "evd_" + uuid.NewString()[:12],
		TaskID:               taskID,
		RunID:                runID,
		CriterionFingerprint: matchedRule.Fingerprint,
		CriterionText:        matchedRule.RawText,
		ArtifactID:           artID,
		ArtifactPath:         storedPath,
		ArtifactSHA256:       storedSHA,
		EvidenceKind:         kind,
		CreatedAt:            now,
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO completion_evidence(
			id, task_id, run_id, criterion_fingerprint, criterion_text,
			artifact_id, artifact_path, artifact_sha256, evidence_kind, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.TaskID, rec.RunID, rec.CriterionFingerprint, rec.CriterionText,
		rec.ArtifactID, rec.ArtifactPath, rec.ArtifactSHA256, rec.EvidenceKind, nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, err
	}
	ev, err := s.emitEventTx(tx, sessionID, taskID, runID, "evidence.recorded", map[string]any{
		"evidence": rec,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.CompletionEvidence{}, err
	}
	s.broadcast(ev)
	return rec, nil
}

// ListCompletionEvidence returns all completion evidence ledger rows for a task in strict insertion order.
func (s *Store) ListCompletionEvidence(ctx context.Context, taskID string) ([]domain.CompletionEvidence, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, task_id, run_id, criterion_fingerprint, criterion_text,
		       artifact_id, artifact_path, artifact_sha256, evidence_kind, created_at
		FROM completion_evidence
		WHERE task_id = ?
		ORDER BY rowid ASC`, taskID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.CompletionEvidence
	for rows.Next() {
		var rec domain.CompletionEvidence
		var cStr string
		if err := rows.Scan(
			&rec.ID, &rec.TaskID, &rec.RunID, &rec.CriterionFingerprint, &rec.CriterionText,
			&rec.ArtifactID, &rec.ArtifactPath, &rec.ArtifactSHA256, &rec.EvidenceKind, &cStr,
		); err != nil {
			return nil, err
		}
		rec.CreatedAt = parseTime(cStr)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// BeginTestResultAttempt durably records a non-passing pending attempt row in completion_evidence
// BEFORE a test_result command executes. Because completion checks only the latest row, this
// immediately supersedes any earlier PASS so a crash or finalization write failure can never
// leave a stale PASS accepted.
func (s *Store) BeginTestResultAttempt(ctx context.Context, criterionText string, payload TestResultPayload) (TestResultAttempt, domain.Artifact, domain.CompletionEvidence, error) {
	if strings.TrimSpace(payload.TaskID) == "" || strings.TrimSpace(payload.Target) == "" || strings.TrimSpace(payload.Command) == "" {
		return TestResultAttempt{}, domain.Artifact{}, domain.CompletionEvidence{}, fmt.Errorf("%w: task_id, target, and command are required for test_result attempt", ErrInvalidInput)
	}
	if strings.TrimSpace(payload.WorkspaceFingerprint) == "" {
		return TestResultAttempt{}, domain.Artifact{}, domain.CompletionEvidence{}, fmt.Errorf("%w: pre-execution workspace_fingerprint is required for pending test_result attempt", ErrInvalidInput)
	}
	if payload.VerifiedAt.IsZero() {
		payload.VerifiedAt = time.Now().UTC()
	}
	payload.Passed = false
	payload.ExitCode = -1
	payload.Status = "pending"

	raw, err := json.Marshal(payload)
	if err != nil {
		return TestResultAttempt{}, domain.Artifact{}, domain.CompletionEvidence{}, err
	}
	art, err := s.SaveArtifactBytes(ctx, payload.TaskID, payload.RunID, "test-result-pending.json", "test_result", "application/json", raw, false)
	if err != nil {
		return TestResultAttempt{}, domain.Artifact{}, domain.CompletionEvidence{}, err
	}
	ev, err := s.RecordCompletionEvidence(ctx, RecordCompletionEvidenceInput{
		TaskID:         payload.TaskID,
		RunID:          payload.RunID,
		CriterionText:  criterionText,
		ArtifactID:     art.ID,
		ArtifactPath:   art.Path,
		ArtifactSHA256: art.SHA256,
		EvidenceKind:   EvidenceKindTestResultPending,
	})
	if err != nil {
		return TestResultAttempt{}, art, domain.CompletionEvidence{}, err
	}
	attempt := TestResultAttempt{
		EvidenceID: ev.ID,
		ArtifactID: art.ID,
		TaskID:     payload.TaskID,
		RunID:      payload.RunID,
	}
	return attempt, art, ev, nil
}

// FinalizeTestResultAttempt updates the exact single pending completion_evidence row created by
// BeginTestResultAttempt to its final passed or failed state, preserving strict one-row-per-attempt
// chronological rowid order. If this update fails, the pending row remains non-passing.
func (s *Store) FinalizeTestResultAttempt(ctx context.Context, attempt TestResultAttempt, criterionText string, payload TestResultPayload) (domain.Artifact, domain.CompletionEvidence, error) {
	evID := strings.TrimSpace(attempt.EvidenceID)
	taskID := strings.TrimSpace(payload.TaskID)
	if evID == "" || taskID == "" || strings.TrimSpace(attempt.TaskID) != taskID {
		return domain.Artifact{}, domain.CompletionEvidence{}, fmt.Errorf("%w: valid pending attempt identity is required", ErrInvalidInput)
	}
	if strings.TrimSpace(payload.Target) == "" || strings.TrimSpace(payload.Command) == "" {
		return domain.Artifact{}, domain.CompletionEvidence{}, fmt.Errorf("%w: target and command are required for test_result evidence", ErrInvalidInput)
	}
	if payload.VerifiedAt.IsZero() {
		payload.VerifiedAt = time.Now().UTC()
	}
	passed := payload.Passed && payload.ExitCode == 0
	payload.Passed = passed
	if passed && strings.TrimSpace(payload.WorkspaceFingerprint) == "" {
		return domain.Artifact{}, domain.CompletionEvidence{}, fmt.Errorf("%w: workspace_fingerprint is required for passing test_result evidence", ErrInvalidInput)
	}
	if !passed && strings.TrimSpace(payload.WorkspaceFingerprint) == "" {
		payload.WorkspaceFingerprint = "unavailable"
	}

	artName := "test-result.json"
	evKind := EvidenceKindTestResult
	payload.Status = "passed"
	if !passed {
		artName = "test-result-failed.json"
		evKind = EvidenceKindTestResultFailed
		payload.Status = "failed"
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return domain.Artifact{}, domain.CompletionEvidence{}, err
	}
	art, err := s.SaveArtifactBytes(ctx, taskID, payload.RunID, artName, "test_result", "application/json", raw, passed)
	if err != nil {
		return domain.Artifact{}, domain.CompletionEvidence{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return art, domain.CompletionEvidence{}, err
	}

	var sessionID, acceptanceCriteria string
	err = tx.QueryRowContext(ctx, `SELECT session_id, acceptance_criteria FROM tasks WHERE id = ?`, taskID).
		Scan(&sessionID, &acceptanceCriteria)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return art, domain.CompletionEvidence{}, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if err != nil {
		_ = tx.Rollback()
		return art, domain.CompletionEvidence{}, err
	}

	rules, rerr := listAcceptanceRulesTx(ctx, tx, taskID, acceptanceCriteria)
	if rerr != nil {
		_ = tx.Rollback()
		return art, domain.CompletionEvidence{}, rerr
	}
	matchedRule, ok := domain.MatchAcceptanceRule(rules, strings.TrimSpace(criterionText))
	if !ok || matchedRule.Kind != domain.RuleTestResult {
		_ = tx.Rollback()
		return art, domain.CompletionEvidence{}, fmt.Errorf("%w: criterion does not match a test_result acceptance rule on task %s", ErrInvalidInput, taskID)
	}

	var curTaskID, curRunID, curFP, curText, curKind, curCreatedStr string
	err = tx.QueryRowContext(ctx, `
		SELECT task_id, run_id, criterion_fingerprint, criterion_text, evidence_kind, created_at
		FROM completion_evidence
		WHERE id = ?`, evID,
	).Scan(&curTaskID, &curRunID, &curFP, &curText, &curKind, &curCreatedStr)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return art, domain.CompletionEvidence{}, fmt.Errorf("%w: pending evidence attempt %s", ErrNotFound, evID)
	}
	if err != nil {
		_ = tx.Rollback()
		return art, domain.CompletionEvidence{}, err
	}
	if curTaskID != taskID || curFP != matchedRule.Fingerprint {
		_ = tx.Rollback()
		return art, domain.CompletionEvidence{}, fmt.Errorf("%w: pending evidence attempt %s does not match task or criterion", ErrInvalidInput, evID)
	}
	if curKind != EvidenceKindTestResultPending {
		_ = tx.Rollback()
		return art, domain.CompletionEvidence{}, fmt.Errorf("%w: evidence attempt %s is already finalized (%s)", ErrInvalidTransition, evID, curKind)
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE completion_evidence
		SET artifact_id = ?, artifact_path = ?, artifact_sha256 = ?, evidence_kind = ?
		WHERE id = ? AND task_id = ? AND evidence_kind = ?`,
		art.ID, art.Path, art.SHA256, evKind,
		evID, taskID, EvidenceKindTestResultPending,
	)
	if err != nil {
		_ = tx.Rollback()
		return art, domain.CompletionEvidence{}, err
	}
	if rowsAffected, _ := res.RowsAffected(); rowsAffected != 1 {
		_ = tx.Rollback()
		return art, domain.CompletionEvidence{}, fmt.Errorf("%w: failed to finalize pending evidence attempt %s", ErrInvalidTransition, evID)
	}

	rec := domain.CompletionEvidence{
		ID:                   evID,
		TaskID:               curTaskID,
		RunID:                curRunID,
		CriterionFingerprint: curFP,
		CriterionText:        curText,
		ArtifactID:           art.ID,
		ArtifactPath:         art.Path,
		ArtifactSHA256:       art.SHA256,
		EvidenceKind:         evKind,
		CreatedAt:            parseTime(curCreatedStr),
	}
	ev, err := s.emitEventTx(tx, sessionID, taskID, curRunID, "evidence.recorded", map[string]any{
		"evidence": rec,
	})
	if err != nil {
		_ = tx.Rollback()
		return art, domain.CompletionEvidence{}, err
	}
	if err := tx.Commit(); err != nil {
		return art, domain.CompletionEvidence{}, err
	}
	s.broadcast(ev)
	return art, rec, nil
}

// RecordTestResultEvidence saves a tightly bound JSON test_result artifact and records
// the attempt in the completion evidence ledger for a matching server-side test_result rule.
// BOTH passed and failed attempts are persisted chronologically so a subsequent failure
// supersedes any earlier pass and blocks completion until a new passing run is recorded.
func (s *Store) RecordTestResultEvidence(ctx context.Context, criterionText string, payload TestResultPayload) (domain.Artifact, domain.CompletionEvidence, error) {
	if strings.TrimSpace(payload.TaskID) == "" || strings.TrimSpace(payload.Target) == "" || strings.TrimSpace(payload.Command) == "" {
		return domain.Artifact{}, domain.CompletionEvidence{}, fmt.Errorf("%w: task_id, target, and command are required for test_result evidence", ErrInvalidInput)
	}
	if payload.VerifiedAt.IsZero() {
		payload.VerifiedAt = time.Now().UTC()
	}
	passed := payload.Passed && payload.ExitCode == 0
	payload.Passed = passed
	if passed && strings.TrimSpace(payload.WorkspaceFingerprint) == "" {
		return domain.Artifact{}, domain.CompletionEvidence{}, fmt.Errorf("%w: workspace_fingerprint is required for passing test_result evidence", ErrInvalidInput)
	}
	if !passed && strings.TrimSpace(payload.WorkspaceFingerprint) == "" {
		payload.WorkspaceFingerprint = "unavailable"
	}

	artName := "test-result.json"
	evKind := EvidenceKindTestResult
	payload.Status = "passed"
	if !passed {
		artName = "test-result-failed.json"
		evKind = EvidenceKindTestResultFailed
		payload.Status = "failed"
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return domain.Artifact{}, domain.CompletionEvidence{}, err
	}
	art, err := s.SaveArtifactBytes(ctx, payload.TaskID, payload.RunID, artName, "test_result", "application/json", raw, passed)
	if err != nil {
		return domain.Artifact{}, domain.CompletionEvidence{}, err
	}
	ev, err := s.RecordCompletionEvidence(ctx, RecordCompletionEvidenceInput{
		TaskID:         payload.TaskID,
		RunID:          payload.RunID,
		CriterionText:  criterionText,
		ArtifactID:     art.ID,
		ArtifactPath:   art.Path,
		ArtifactSHA256: art.SHA256,
		EvidenceKind:   evKind,
	})
	if err != nil {
		return art, domain.CompletionEvidence{}, err
	}
	return art, ev, nil
}
