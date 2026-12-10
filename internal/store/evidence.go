package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/local/new-agent/internal/domain"
)

type TestResultPayload struct {
	TaskID       string    `json:"task_id"`
	RunID        string    `json:"run_id"`
	ActionID     string    `json:"action_id,omitempty"`
	Target       string    `json:"target"`
	Command      string    `json:"command"`
	Args         []string  `json:"args,omitempty"`
	ExitCode     int       `json:"exit_code"`
	Passed       bool      `json:"passed"`
	OutputSHA256 string    `json:"output_sha256"`
	VerifiedAt   time.Time `json:"verified_at"`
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
	if verifiedInt != 1 {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: artifact %s is not verified", ErrInvalidInput, artID)
	}
	if artKind == "command_log" {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: command_log artifact %s cannot satisfy completion criteria", ErrInvalidInput, artID)
	}
	if matchedRule.Kind == domain.RuleTestResult {
		if kind != "test_result" || artKind != "test_result" {
			_ = tx.Rollback()
			return domain.CompletionEvidence{}, fmt.Errorf("%w: test_result rule requires test_result artifact and evidence kind", ErrInvalidInput)
		}
	} else if artKind == "test_result" || kind == "test_result" {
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

// ListCompletionEvidence returns all completion evidence ledger rows for a task in chronological order.
func (s *Store) ListCompletionEvidence(ctx context.Context, taskID string) ([]domain.CompletionEvidence, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, task_id, run_id, criterion_fingerprint, criterion_text,
		       artifact_id, artifact_path, artifact_sha256, evidence_kind, created_at
		FROM completion_evidence
		WHERE task_id = ?
		ORDER BY created_at ASC, id ASC`, taskID,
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

// RecordTestResultEvidence saves a tightly bound JSON test_result artifact and binds it
// to a matching server-side test_result acceptance rule on the same task.
func (s *Store) RecordTestResultEvidence(ctx context.Context, criterionText string, payload TestResultPayload) (domain.Artifact, domain.CompletionEvidence, error) {
	if strings.TrimSpace(payload.TaskID) == "" || strings.TrimSpace(payload.Target) == "" || strings.TrimSpace(payload.Command) == "" {
		return domain.Artifact{}, domain.CompletionEvidence{}, fmt.Errorf("%w: task_id, target, and command are required for test_result evidence", ErrInvalidInput)
	}
	if !payload.Passed || payload.ExitCode != 0 {
		return domain.Artifact{}, domain.CompletionEvidence{}, fmt.Errorf("%w: failed test result cannot be recorded as completion evidence", ErrInvalidInput)
	}
	if payload.VerifiedAt.IsZero() {
		payload.VerifiedAt = time.Now().UTC()
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return domain.Artifact{}, domain.CompletionEvidence{}, err
	}
	art, err := s.SaveArtifactBytes(ctx, payload.TaskID, payload.RunID, "test-result.json", "test_result", "application/json", raw, true)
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
		EvidenceKind:   "test_result",
	})
	if err != nil {
		return art, domain.CompletionEvidence{}, err
	}
	return art, ev, nil
}
