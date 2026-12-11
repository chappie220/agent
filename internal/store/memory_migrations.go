package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/local/new-agent/internal/domain"
)

// ErrMemoryConflict is returned when migrating a legacy memory into a target session
// that already has an active memory with the same (scope, category, key).
var ErrMemoryConflict = errors.New("active memory conflict")

// MemoryConflictError carries the conflicting active memories in the target scope so
// callers/UI can present keep/replace/merge/cancel choices.
type MemoryConflictError struct {
	TargetScope string
	Conflicts   []domain.Memory
}

func (e *MemoryConflictError) Error() string {
	return fmt.Sprintf("%s: target scope %s already has %d active memory record(s) with the same category/key", ErrMemoryConflict.Error(), e.TargetScope, len(e.Conflicts))
}

func (e *MemoryConflictError) Unwrap() error {
	return ErrMemoryConflict
}

type MigrateMemoryInput struct {
	MemoryID           string
	TargetSessionID    string
	ConflictResolution string // "", "keep", "replace", "merge"
	MergedContent      string
	PreviewVersion     string
}

type MigrateMemoryResult struct {
	Memory    *domain.Memory
	Migration domain.MemoryMigrationRecord
}

// PreviewQuarantinedMemoryMigration validates that targetSessionID exists and returns
// the quarantined source memory along with any active target-scope conflicts on (category, key).
func (s *Store) PreviewQuarantinedMemoryMigration(ctx context.Context, id, targetSessionID string) (domain.Memory, []domain.Memory, error) {
	sid := strings.TrimSpace(targetSessionID)
	targetScope := CanonicalSessionMemoryScope(sid)
	if sid == "" || targetScope == "" || !IsCanonicalSessionMemoryScope(targetScope) {
		return domain.Memory{}, nil, fmt.Errorf("%w: explicit target session_id is required", ErrInvalidInput)
	}
	if utf8.RuneCountInString(targetScope) > maxMemoryScopeRunes {
		return domain.Memory{}, nil, fmt.Errorf("%w: memory scope exceeds %d characters", ErrInvalidInput, maxMemoryScopeRunes)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.Memory{}, nil, err
	}
	defer tx.Rollback()
	var sessionExists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM sessions WHERE id = ?`, sid).Scan(&sessionExists); err != nil {
		return domain.Memory{}, nil, err
	}
	if sessionExists == 0 {
		return domain.Memory{}, nil, fmt.Errorf("%w: target session %q does not exist", ErrNotFound, sid)
	}
	oldMem, err := scanMemory(tx.QueryRowContext(ctx, "SELECT "+memoryCols+" FROM memories WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Memory{}, nil, ErrNotFound
	}
	if err != nil {
		return domain.Memory{}, nil, err
	}

	if !IsQuarantinedMemoryScope(oldMem.Scope) || oldMem.Deleted || oldMem.SupersededBy != "" {
		return domain.Memory{}, nil, fmt.Errorf("%w: only active quarantined legacy memories can be migrated", ErrInvalidTransition)
	}
	conflicts, err := s.listActiveConflicts(ctx, tx, targetScope, oldMem.Category, oldMem.Key)
	if err != nil {
		return domain.Memory{}, nil, err
	}
	return oldMem, conflicts, nil
}

// MemoryMigrationPreviewVersion identifies the source and all target conflicts
// from one consistent snapshot.
func MemoryMigrationPreviewVersion(source domain.Memory, targetSessionID string, conflicts []domain.Memory) string {
	if len(conflicts) == 0 {
		conflicts = nil
	}
	data, _ := json.Marshal([]any{source, strings.TrimSpace(targetSessionID), conflicts})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

type queryContexter interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (s *Store) listActiveConflicts(ctx context.Context, q queryContexter, targetScope, category, key string) ([]domain.Memory, error) {
	k := strings.TrimSpace(key)
	if k == "" {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx,
		`SELECT `+memoryCols+` FROM memories
		 WHERE scope = ? AND category = ? AND key_name = ? AND deleted = 0 AND superseded_by = ''
		 ORDER BY version DESC, updated_at DESC, id DESC`,
		targetScope, strings.TrimSpace(category), k,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Memory, 0)
	for rows.Next() {
		m, scanErr := scanMemory(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MigrateQuarantinedMemory migrates a quarantined legacy memory into an existing target session.
func (s *Store) MigrateQuarantinedMemory(ctx context.Context, id, targetSessionID string) (domain.Memory, error) {
	res, err := s.MigrateQuarantinedMemoryDetailed(ctx, MigrateMemoryInput{
		MemoryID:        id,
		TargetSessionID: targetSessionID,
	})
	if err != nil {
		return domain.Memory{}, err
	}
	if res.Memory == nil {
		return domain.Memory{}, nil
	}
	return *res.Memory, nil
}

// MigrateQuarantinedMemoryDetailed validates session existence, checks active (scope, category, key)
// conflicts, enforces explicit keep/replace/merge resolution, records durable migration audit history
// retaining original source, and guarantees contradictory same-key active memories are never created.
func (s *Store) MigrateQuarantinedMemoryDetailed(ctx context.Context, in MigrateMemoryInput) (MigrateMemoryResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MigrateMemoryResult{}, err
	}
	res, ev, err := s.migrateQuarantinedMemoryTx(ctx, tx, in)
	if err != nil {
		_ = tx.Rollback()
		return MigrateMemoryResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return MigrateMemoryResult{}, err
	}
	s.broadcast(ev)
	return res, nil
}

func (s *Store) migrateQuarantinedMemoryTx(ctx context.Context, tx *sql.Tx, in MigrateMemoryInput) (MigrateMemoryResult, domain.Event, error) {
	sid := strings.TrimSpace(in.TargetSessionID)
	targetScope := CanonicalSessionMemoryScope(sid)
	if sid == "" || targetScope == "" || !IsCanonicalSessionMemoryScope(targetScope) {
		return MigrateMemoryResult{}, domain.Event{}, fmt.Errorf("%w: explicit target session_id is required", ErrInvalidInput)
	}
	if utf8.RuneCountInString(targetScope) > maxMemoryScopeRunes {
		return MigrateMemoryResult{}, domain.Event{}, fmt.Errorf("%w: memory scope exceeds %d characters", ErrInvalidInput, maxMemoryScopeRunes)
	}
	var sessionExists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM sessions WHERE id = ?`, sid).Scan(&sessionExists); err != nil {
		return MigrateMemoryResult{}, domain.Event{}, err
	}
	if sessionExists == 0 {
		return MigrateMemoryResult{}, domain.Event{}, fmt.Errorf("%w: target session %q does not exist", ErrNotFound, sid)
	}

	oldMem, err := scanMemory(tx.QueryRowContext(ctx, "SELECT "+memoryCols+" FROM memories WHERE id = ?", in.MemoryID))
	if errors.Is(err, sql.ErrNoRows) {
		if in.PreviewVersion != "" {
			return MigrateMemoryResult{}, domain.Event{}, fmt.Errorf("%w: migration source disappeared; fetch the latest memory state", ErrRevisionConflict)
		}
		return MigrateMemoryResult{}, domain.Event{}, ErrNotFound
	}
	if err != nil {
		return MigrateMemoryResult{}, domain.Event{}, err
	}
	if !IsQuarantinedMemoryScope(oldMem.Scope) || oldMem.Deleted || oldMem.SupersededBy != "" {
		if in.PreviewVersion != "" {
			return MigrateMemoryResult{}, domain.Event{}, fmt.Errorf("%w: migration source changed; fetch the latest memory state", ErrRevisionConflict)
		}
		return MigrateMemoryResult{}, domain.Event{}, fmt.Errorf("%w: only active quarantined legacy memories can be migrated", ErrInvalidTransition)
	}

	conflicts, err := s.listActiveConflicts(ctx, tx, targetScope, oldMem.Category, oldMem.Key)
	if err != nil {
		return MigrateMemoryResult{}, domain.Event{}, err
	}

	if in.PreviewVersion != "" && in.PreviewVersion != MemoryMigrationPreviewVersion(oldMem, sid, conflicts) {
		return MigrateMemoryResult{}, domain.Event{}, fmt.Errorf("%w: memory migration preview changed; fetch the latest preview", ErrRevisionConflict)
	}

	resolution := strings.ToLower(strings.TrimSpace(in.ConflictResolution))
	if len(conflicts) > 0 {
		switch resolution {
		case "":
			return MigrateMemoryResult{}, domain.Event{}, &MemoryConflictError{
				TargetScope: targetScope,
				Conflicts:   conflicts,
			}
		case "keep", "replace", "merge":
		default:
			return MigrateMemoryResult{}, domain.Event{}, fmt.Errorf("%w: conflict_resolution must be keep, replace, or merge", ErrInvalidInput)
		}
	} else {
		if resolution != "" && resolution != "none" && resolution != "replace" {
			return MigrateMemoryResult{}, domain.Event{}, fmt.Errorf("%w: invalid conflict_resolution %q when no active conflict exists", ErrInvalidInput, resolution)
		}
		resolution = "none"
	}

	now := time.Now().UTC()
	var resultMem domain.Memory
	var supersededIDs []string

	switch resolution {
	case "keep":
		if len(conflicts) > 1 {
			return MigrateMemoryResult{}, domain.Event{}, fmt.Errorf("%w: multiple active versions exist in this scope; fetch the latest preview and use replace or merge", ErrRevisionConflict)
		}
		// Keep the active target version and supersede the quarantined source.
		kept := conflicts[0]
		resultMem = kept
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET superseded_by = ?, updated_at = ? WHERE id = ?`, kept.ID, nowStr(now), oldMem.ID); err != nil {
			return MigrateMemoryResult{}, domain.Event{}, err
		}
	case "replace", "merge", "none":
		nextContent := oldMem.Content
		if resolution == "merge" {
			nextContent = strings.TrimSpace(in.MergedContent)
			if nextContent == "" {
				return MigrateMemoryResult{}, domain.Event{}, fmt.Errorf("%w: merged_content is required when conflict_resolution is merge", ErrInvalidInput)
			}
			if utf8.RuneCountInString(nextContent) > maxMemoryContentRunes {
				return MigrateMemoryResult{}, domain.Event{}, fmt.Errorf("%w: merged memory content exceeds %d characters", ErrInvalidInput, maxMemoryContentRunes)
			}
		}
		nextVersion := oldMem.Version + 1
		for _, c := range conflicts {
			supersededIDs = append(supersededIDs, c.ID)
			if c.Version+1 > nextVersion {
				nextVersion = c.Version + 1
			}
		}
		newMem := domain.Memory{
			ID:        "mem_" + uuid.NewString()[:12],
			Category:  oldMem.Category,
			Scope:     targetScope,
			Key:       oldMem.Key,
			Content:   nextContent,
			Source:    oldMem.Source,
			Version:   nextVersion,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memories(id, category, scope, key_name, content, source, version, superseded_by, deleted, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, '', 0, ?, ?)`,
			newMem.ID, newMem.Category, newMem.Scope, newMem.Key, newMem.Content, newMem.Source, newMem.Version, nowStr(now), nowStr(now),
		); err != nil {
			return MigrateMemoryResult{}, domain.Event{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET superseded_by = ?, updated_at = ? WHERE id = ?`, newMem.ID, nowStr(now), oldMem.ID); err != nil {
			return MigrateMemoryResult{}, domain.Event{}, err
		}
		for _, cid := range supersededIDs {
			if _, err := tx.ExecContext(ctx, `UPDATE memories SET superseded_by = ?, updated_at = ? WHERE id = ?`, newMem.ID, nowStr(now), cid); err != nil {
				return MigrateMemoryResult{}, domain.Event{}, err
			}
		}
		resultMem = newMem
	}

	if supersededIDs == nil {
		supersededIDs = []string{}
	}
	supJSON, _ := json.Marshal(supersededIDs)
	mig := domain.MemoryMigrationRecord{
		ID:                  "mmig_" + uuid.NewString()[:12],
		SourceMemoryID:      oldMem.ID,
		SourceScope:         oldMem.Scope,
		SourceKey:           oldMem.Key,
		SourceCategory:      oldMem.Category,
		SourceContent:       oldMem.Content,
		OriginalSource:      oldMem.Source,
		TargetMemoryID:      resultMem.ID,
		TargetSessionID:     sid,
		TargetScope:         targetScope,
		ConflictResolution:  resolution,
		SupersededMemoryIDs: supersededIDs,
		CreatedAt:           now,
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO memory_migrations(
			id, source_memory_id, source_scope, source_key, source_category,
			source_content, original_source, target_memory_id, target_session_id,
			target_scope, conflict_resolution, superseded_memory_ids_json,
			reverted_by_migration_id, created_at, target_updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?)`,
		mig.ID, mig.SourceMemoryID, mig.SourceScope, mig.SourceKey, mig.SourceCategory,
		mig.SourceContent, mig.OriginalSource, mig.TargetMemoryID, mig.TargetSessionID,
		mig.TargetScope, mig.ConflictResolution, string(supJSON), nowStr(now), nowStr(resultMem.UpdatedAt),
	); err != nil {
		return MigrateMemoryResult{}, domain.Event{}, err
	}

	ev, err := s.emitEventTx(tx, "", "", "", "memory.legacy_migrated", map[string]any{
		"old_id":              oldMem.ID,
		"old_scope":           oldMem.Scope,
		"memory":              resultMem,
		"migration":           mig,
		"conflict_resolution": resolution,
	})
	if err != nil {
		return MigrateMemoryResult{}, domain.Event{}, err
	}
	resCopy := resultMem
	return MigrateMemoryResult{Memory: &resCopy, Migration: mig}, ev, nil
}

// ListMemoryMigrations returns paginated legacy-memory migration history ordered newest-first.
func (s *Store) ListMemoryMigrations(ctx context.Context, limit, offset int) ([]domain.MemoryMigrationRecord, int, bool, error) {
	if limit <= 0 || limit > maxMemoryListLimit {
		limit = 25
	}
	if offset < 0 {
		offset = 0
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM memory_migrations`).Scan(&total); err != nil {
		return nil, 0, false, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, source_memory_id, source_scope, source_key, source_category,
			source_content, original_source, target_memory_id, target_session_id,
			target_scope, conflict_resolution, superseded_memory_ids_json,
			reverted_by_migration_id, created_at
		FROM memory_migrations
		ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?`, limit+1, offset)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()
	out := make([]domain.MemoryMigrationRecord, 0)
	for rows.Next() {
		rec, serr := scanMemoryMigration(rows)
		if serr != nil {
			return nil, 0, false, serr
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	hasMore := false
	if len(out) > limit {
		hasMore = true
		out = out[:limit]
	}
	return out, total, hasMore, nil
}

func scanMemoryMigration(s interface{ Scan(dest ...any) error }) (domain.MemoryMigrationRecord, error) {
	var rec domain.MemoryMigrationRecord
	var supJSON, createdAt string
	err := s.Scan(
		&rec.ID, &rec.SourceMemoryID, &rec.SourceScope, &rec.SourceKey, &rec.SourceCategory,
		&rec.SourceContent, &rec.OriginalSource, &rec.TargetMemoryID, &rec.TargetSessionID,
		&rec.TargetScope, &rec.ConflictResolution, &supJSON,
		&rec.RevertedByMigrationID, &createdAt,
	)
	if err != nil {
		return domain.MemoryMigrationRecord{}, err
	}
	if strings.TrimSpace(supJSON) != "" {
		_ = json.Unmarshal([]byte(supJSON), &rec.SupersededMemoryIDs)
	}
	if rec.SupersededMemoryIDs == nil {
		rec.SupersededMemoryIDs = []string{}
	}
	rec.CreatedAt = parseTime(createdAt)
	return rec, nil
}

// CorrectMemoryMigration allows an owner to undo a mistaken legacy migration (returning the
// original quarantined row to quarantine and restoring any superseded target memories) or
// atomically reassign it to a different existing target session.
func (s *Store) CorrectMemoryMigration(ctx context.Context, migrationID, action, newTargetSessionID, conflictResolution, mergedContent string) (domain.MemoryMigrationRecord, *domain.Memory, error) {
	act := strings.ToLower(strings.TrimSpace(action))
	if act != "undo" && act != "reassign" {
		return domain.MemoryMigrationRecord{}, nil, fmt.Errorf("%w: action must be 'undo' or 'reassign'", ErrInvalidInput)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MemoryMigrationRecord{}, nil, err
	}

	orig, err := scanMemoryMigration(tx.QueryRowContext(ctx, `
		SELECT id, source_memory_id, source_scope, source_key, source_category,
			source_content, original_source, target_memory_id, target_session_id,
			target_scope, conflict_resolution, superseded_memory_ids_json,
			reverted_by_migration_id, created_at
		FROM memory_migrations WHERE id = ?`, migrationID))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.MemoryMigrationRecord{}, nil, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.MemoryMigrationRecord{}, nil, err
	}
	if strings.TrimSpace(orig.RevertedByMigrationID) != "" {
		_ = tx.Rollback()
		return domain.MemoryMigrationRecord{}, nil, fmt.Errorf("%w: migration %s was already corrected", ErrInvalidTransition, orig.ID)
	}

	now := time.Now().UTC()
	if err := s.validateMemoryMigrationUndo(ctx, tx, orig); err != nil {
		_ = tx.Rollback()
		return domain.MemoryMigrationRecord{}, nil, err
	}
	if orig.ConflictResolution != "keep" {

		if _, err := tx.ExecContext(ctx, `UPDATE memories SET deleted = 1, updated_at = ? WHERE id = ?`, nowStr(now), orig.TargetMemoryID); err != nil {
			_ = tx.Rollback()
			return domain.MemoryMigrationRecord{}, nil, err
		}
		for _, sid := range orig.SupersededMemoryIDs {
			if _, err := tx.ExecContext(ctx, `UPDATE memories SET superseded_by = '', updated_at = ? WHERE id = ? AND superseded_by = ?`, nowStr(now), sid, orig.TargetMemoryID); err != nil {
				_ = tx.Rollback()
				return domain.MemoryMigrationRecord{}, nil, err
			}
		}
	}
	// Restore the original quarantined legacy memory back to active quarantine.
	if _, err := tx.ExecContext(ctx, `UPDATE memories SET superseded_by = '', deleted = 0, updated_at = ? WHERE id = ?`, nowStr(now), orig.SourceMemoryID); err != nil {
		_ = tx.Rollback()
		return domain.MemoryMigrationRecord{}, nil, err
	}

	if act == "undo" {
		revertID := "undo_" + uuid.NewString()[:10]
		if _, err := tx.ExecContext(ctx, `UPDATE memory_migrations SET reverted_by_migration_id = ? WHERE id = ?`, revertID, orig.ID); err != nil {
			_ = tx.Rollback()
			return domain.MemoryMigrationRecord{}, nil, err
		}
		orig.RevertedByMigrationID = revertID
		restored, gerr := scanMemory(tx.QueryRowContext(ctx, `SELECT `+memoryCols+` FROM memories WHERE id = ?`, orig.SourceMemoryID))
		if gerr != nil {
			_ = tx.Rollback()
			return domain.MemoryMigrationRecord{}, nil, gerr
		}
		ev, err := s.emitEventTx(tx, "", "", "", "memory.legacy_migration_reverted", map[string]any{
			"migration_id": orig.ID,
			"memory":       restored,
		})
		if err != nil {
			_ = tx.Rollback()
			return domain.MemoryMigrationRecord{}, nil, err
		}
		if err := tx.Commit(); err != nil {
			return domain.MemoryMigrationRecord{}, nil, err
		}
		s.broadcast(ev)
		return orig, &restored, nil
	}

	// act == "reassign": atomically migrate the restored quarantined memory to newTargetSessionID.
	reRes, ev, err := s.migrateQuarantinedMemoryTx(ctx, tx, MigrateMemoryInput{
		MemoryID:           orig.SourceMemoryID,
		TargetSessionID:    newTargetSessionID,
		ConflictResolution: conflictResolution,
		MergedContent:      mergedContent,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.MemoryMigrationRecord{}, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE memory_migrations SET reverted_by_migration_id = ? WHERE id = ?`, reRes.Migration.ID, orig.ID); err != nil {
		_ = tx.Rollback()
		return domain.MemoryMigrationRecord{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return domain.MemoryMigrationRecord{}, nil, err
	}
	s.broadcast(ev)
	return reRes.Migration, reRes.Memory, nil
}

func (s *Store) validateMemoryMigrationUndo(ctx context.Context, tx *sql.Tx, orig domain.MemoryMigrationRecord) error {
	conflict := fmt.Errorf("%w: migration records changed; fetch the latest memory state", ErrRevisionConflict)
	target, err := scanMemory(tx.QueryRowContext(ctx, "SELECT "+memoryCols+" FROM memories WHERE id = ?", orig.TargetMemoryID))
	if errors.Is(err, sql.ErrNoRows) {
		return conflict
	}
	if err != nil {
		return err
	}
	if target.Deleted || target.SupersededBy != "" || target.Scope != orig.TargetScope || target.Category != orig.SourceCategory || target.Key != orig.SourceKey {
		return conflict
	}
	var targetUpdated string
	if err := tx.QueryRowContext(ctx, "SELECT target_updated_at FROM memory_migrations WHERE id = ?", orig.ID).Scan(&targetUpdated); err != nil {
		return err
	}
	if targetUpdated == "" {
		if target.UpdatedAt.After(orig.CreatedAt) {
			return conflict
		}
	} else if !target.UpdatedAt.Equal(parseTime(targetUpdated)) {
		return conflict
	}
	active, err := s.listActiveConflicts(ctx, tx, orig.TargetScope, orig.SourceCategory, orig.SourceKey)
	if err != nil {
		return err
	}
	for _, mem := range active {
		if mem.ID != target.ID {
			return conflict
		}
	}
	source, err := scanMemory(tx.QueryRowContext(ctx, "SELECT "+memoryCols+" FROM memories WHERE id = ?", orig.SourceMemoryID))
	if errors.Is(err, sql.ErrNoRows) {
		return conflict
	}
	if err != nil {
		return err
	}
	if source.Deleted || source.SupersededBy != target.ID || source.Scope != orig.SourceScope ||
		source.Content != orig.SourceContent || source.Category != orig.SourceCategory || source.Key != orig.SourceKey || source.UpdatedAt.After(orig.CreatedAt) {
		return conflict
	}
	// Restoring multiple active rows for the same key would recreate an
	// inconsistent scope. Preserve the migration until the conflict is resolved.
	if len(orig.SupersededMemoryIDs) > 1 {
		return conflict
	}
	for _, id := range orig.SupersededMemoryIDs {
		mem, err := scanMemory(tx.QueryRowContext(ctx, "SELECT "+memoryCols+" FROM memories WHERE id = ?", id))
		if errors.Is(err, sql.ErrNoRows) {
			return conflict
		}
		if err != nil {
			return err
		}
		if mem.Deleted || mem.SupersededBy != target.ID || mem.UpdatedAt.After(orig.CreatedAt) {
			return conflict
		}
	}
	return nil
}
