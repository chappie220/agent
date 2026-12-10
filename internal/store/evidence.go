package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/local/new-agent/internal/domain"
)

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

	matched, ok := domain.MatchAcceptanceCriterion(acceptanceCriteria, rawCritText)
	if !ok {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: criterion does not match any acceptance criterion on task %s", ErrInvalidInput, taskID)
	}
	if reqCritFP != "" && reqCritFP != matched.Fingerprint {
		_ = tx.Rollback()
		return domain.CompletionEvidence{}, fmt.Errorf("%w: criterion_fingerprint does not match normalized criterion text", ErrInvalidInput)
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
		CriterionFingerprint: matched.Fingerprint,
		CriterionText:        matched.Text,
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
