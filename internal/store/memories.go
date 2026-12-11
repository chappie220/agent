package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/local/new-agent/internal/domain"
)

const (
	MemoryScopeSessionPrefix    = "sess:v2:"
	MemoryScopeQuarantinePrefix = "quarantine:legacy:"

	memoryCols              = `id, category, scope, key_name, content, source, version, superseded_by, deleted, created_at, updated_at`
	maxMemoryCategoryRunes  = 64
	maxMemoryScopeRunes     = 128
	maxMemoryKeyRunes       = 128
	maxMemoryContentRunes   = 4000
	maxMemorySourceRunes    = 256
	defaultMemoryListLimit  = 20
	maxMemoryListLimit      = 100
	defaultMemorySearchCap  = 8
	maxMemorySearchCap      = 50
	maxMemoryCandidateFetch = 200
)

type CreateMemoryInput struct {
	Category           string
	Scope              string
	Key                string
	Content            string
	Source             string
	ReplaceExistingKey bool
}

type MemoryFilter struct {
	Category          string
	Scope             string
	Scopes            []string
	IncludeDeleted    bool
	IncludeSuperseded bool
	Limit             int
}

// CanonicalSessionMemoryScope returns the bijective, collision-free v2 canonical
// session-private memory scope for sessionID ("sess:v2:" + url.PathEscape(sid)).
// Every distinct trimmed session ID maps to a unique escaped scope that can never
// collide with "global", legacy "session:*"/raw scopes, or "quarantine:legacy:*" rows.
// For example:
//   - "alpha"         -> "sess:v2:alpha"
//   - "session:alpha" -> "sess:v2:session:alpha" (PathEscape preserves colon)
//   - "global"        -> "sess:v2:global"
func CanonicalSessionMemoryScope(sessionID string) string {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return ""
	}
	return MemoryScopeSessionPrefix + url.PathEscape(sid)
}

// IsCanonicalSessionMemoryScope reports whether scope is an exact round-trip canonical
// v2 session scope (rejecting over-escaped, lowercase-hex, or unescaped variants).
func IsCanonicalSessionMemoryScope(scope string) bool {
	if scope == "" || strings.TrimSpace(scope) != scope {
		return false
	}
	if !strings.HasPrefix(scope, MemoryScopeSessionPrefix) || len(scope) <= len(MemoryScopeSessionPrefix) {
		return false
	}
	unescaped, err := url.PathUnescape(strings.TrimPrefix(scope, MemoryScopeSessionPrefix))
	if err != nil || strings.TrimSpace(unescaped) == "" {
		return false
	}
	return CanonicalSessionMemoryScope(unescaped) == scope
}

// IsQuarantinedMemoryScope reports whether scope is a fail-closed quarantined legacy scope.
func IsQuarantinedMemoryScope(scope string) bool {
	return strings.HasPrefix(strings.TrimSpace(scope), MemoryScopeQuarantinePrefix)
}

// AllowedMemoryScopesForSession returns the collision-free canonical scopes readable/writable by sessionID.
// Legacy raw, legacy "session:*", and "quarantine:legacy:*" scopes are NEVER granted to sessions.
// Shared "global" memories are included ONLY when allowSharedGlobal is explicitly enabled.
func AllowedMemoryScopesForSession(sessionID string, allowSharedGlobal bool) []string {
	var scopes []string
	if canonical := CanonicalSessionMemoryScope(sessionID); canonical != "" {
		scopes = append(scopes, canonical)
	}
	if allowSharedGlobal {
		scopes = append(scopes, "global")
	}
	return scopes
}

// CanAccessMemoryScope enforces strict, collision-free session/owner isolation on memory scopes.
// Cross-session and quarantined legacy scopes are ALWAYS denied; "global" requires allowSharedGlobal.
func CanAccessMemoryScope(sessionID, targetScope string, allowSharedGlobal bool) bool {
	sc := strings.TrimSpace(targetScope)
	if sc == "" || IsQuarantinedMemoryScope(sc) {
		return false
	}
	if sc == "global" {
		return allowSharedGlobal
	}
	canonical := CanonicalSessionMemoryScope(sessionID)
	if canonical == "" {
		return false
	}
	return sc == canonical
}

type MemorySearchInput struct {
	Query    string
	Scope    string
	Scopes   []string
	Category string
	Limit    int
}

func scanMemory(scanner interface{ Scan(dest ...any) error }) (domain.Memory, error) {
	var m domain.Memory
	var delInt int
	var cStr, uStr string
	err := scanner.Scan(
		&m.ID, &m.Category, &m.Scope, &m.Key, &m.Content, &m.Source,
		&m.Version, &m.SupersededBy, &delInt, &cStr, &uStr,
	)
	if err != nil {
		return domain.Memory{}, err
	}
	m.Deleted = delInt == 1
	m.CreatedAt = parseTime(cStr)
	m.UpdatedAt = parseTime(uStr)
	return m, nil
}

func validateMemoryFields(category, scope, key, content, source string) error {
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("%w: memory content is required", ErrInvalidInput)
	}
	if utf8.RuneCountInString(category) > maxMemoryCategoryRunes {
		return fmt.Errorf("%w: memory category exceeds %d characters", ErrInvalidInput, maxMemoryCategoryRunes)
	}
	if utf8.RuneCountInString(scope) > maxMemoryScopeRunes {
		return fmt.Errorf("%w: memory scope exceeds %d characters", ErrInvalidInput, maxMemoryScopeRunes)
	}
	if utf8.RuneCountInString(key) > maxMemoryKeyRunes {
		return fmt.Errorf("%w: memory key exceeds %d characters", ErrInvalidInput, maxMemoryKeyRunes)
	}
	if utf8.RuneCountInString(content) > maxMemoryContentRunes {
		return fmt.Errorf("%w: memory content exceeds %d characters", ErrInvalidInput, maxMemoryContentRunes)
	}
	if utf8.RuneCountInString(source) > maxMemorySourceRunes {
		return fmt.Errorf("%w: memory source exceeds %d characters", ErrInvalidInput, maxMemorySourceRunes)
	}
	return nil
}

func (s *Store) CreateMemory(ctx context.Context, in CreateMemoryInput) (domain.Memory, error) {
	category := strings.TrimSpace(in.Category)
	if category == "" {
		category = "fact"
	}
	scope := strings.TrimSpace(in.Scope)
	if scope == "" {
		scope = "global"
	}
	key := strings.TrimSpace(in.Key)
	content := strings.TrimSpace(in.Content)
	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = "user"
	}
	if err := validateMemoryFields(category, scope, key, content, source); err != nil {
		return domain.Memory{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Memory{}, err
	}

	now := time.Now().UTC()
	version := 1
	var oldIDs []string
	if key != "" && in.ReplaceExistingKey {
		rows, qerr := tx.QueryContext(ctx, `
			SELECT id, version FROM memories
			WHERE scope = ? AND key_name = ? AND deleted = 0 AND superseded_by = ''
			ORDER BY version DESC`, scope, key)
		if qerr != nil {
			_ = tx.Rollback()
			return domain.Memory{}, qerr
		}
		for rows.Next() {
			var oid string
			var over int
			if serr := rows.Scan(&oid, &over); serr != nil {
				_ = rows.Close()
				_ = tx.Rollback()
				return domain.Memory{}, serr
			}
			oldIDs = append(oldIDs, oid)
			if over >= version {
				version = over + 1
			}
		}
		_ = rows.Close()
	}

	m := domain.Memory{
		ID:        "mem_" + uuid.NewString()[:12],
		Category:  category,
		Scope:     scope,
		Key:       key,
		Content:   content,
		Source:    source,
		Version:   version,
		Deleted:   false,
		CreatedAt: now,
		UpdatedAt: now,
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO memories(
			id, category, scope, key_name, content, source, version,
			superseded_by, deleted, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, '', 0, ?, ?)`,
		m.ID, m.Category, m.Scope, m.Key, m.Content, m.Source, m.Version,
		nowStr(now), nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Memory{}, err
	}

	for _, oid := range oldIDs {
		if _, err := tx.ExecContext(ctx, `UPDATE memories SET superseded_by = ?, updated_at = ? WHERE id = ?`,
			m.ID, nowStr(now), oid); err != nil {
			_ = tx.Rollback()
			return domain.Memory{}, err
		}
	}

	ev, err := s.emitEventTx(tx, "", "", "", "memory.created", map[string]any{
		"memory":         m,
		"superseded_ids": oldIDs,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Memory{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Memory{}, err
	}
	s.broadcast(ev)
	return m, nil
}

func (s *Store) GetMemory(ctx context.Context, id string) (domain.Memory, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+memoryCols+` FROM memories WHERE id = ?`, id)
	m, err := scanMemory(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Memory{}, ErrNotFound
	}
	return m, err
}

func (s *Store) ListMemories(ctx context.Context, filter MemoryFilter) ([]domain.Memory, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = defaultMemoryListLimit
	}
	if limit > maxMemoryListLimit {
		limit = maxMemoryListLimit
	}

	var where []string
	var args []any
	if !filter.IncludeDeleted {
		where = append(where, "deleted = 0")
	}
	if !filter.IncludeSuperseded {
		where = append(where, "superseded_by = ''")
	}
	if cat := strings.TrimSpace(filter.Category); cat != "" {
		where = append(where, "category = ?")
		args = append(args, cat)
	}
	scopes := dedupNonEmpty(append([]string{filter.Scope}, filter.Scopes...))
	if len(scopes) == 1 {
		where = append(where, "scope = ?")
		args = append(args, scopes[0])
	} else if len(scopes) > 1 {
		placeholders := make([]string, len(scopes))
		for i, sc := range scopes {
			placeholders[i] = "?"
			args = append(args, sc)
		}
		where = append(where, "scope IN ("+strings.Join(placeholders, ",")+")")
	}

	q := `SELECT ` + memoryCols + ` FROM memories`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY updated_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Memory
	for rows.Next() {
		m, err := scanMemory(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SearchMemories executes a strictly bounded search over active (non-deleted, non-superseded)
// memories. Supports exact and tokenized Chinese/UTF-8 substring matching.
func (s *Store) ListQuarantinedMemories(ctx context.Context, limit int) ([]domain.Memory, error) {
	if limit <= 0 || limit > maxMemoryListLimit {
		limit = maxMemoryListLimit
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+memoryCols+" FROM memories WHERE scope LIKE ? AND deleted = 0 AND superseded_by = '' ORDER BY updated_at DESC, id DESC LIMIT ?", MemoryScopeQuarantinePrefix+"%", limit)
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

func (s *Store) SearchMemories(ctx context.Context, in MemorySearchInput) ([]domain.Memory, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = defaultMemorySearchCap
	}
	if limit > maxMemorySearchCap {
		limit = maxMemorySearchCap
	}

	query := strings.TrimSpace(in.Query)
	var where []string
	var args []any
	where = append(where, "deleted = 0", "superseded_by = ''")

	if cat := strings.TrimSpace(in.Category); cat != "" {
		where = append(where, "category = ?")
		args = append(args, cat)
	}

	scopes := dedupNonEmpty(append([]string{in.Scope}, in.Scopes...))
	if len(scopes) == 1 {
		where = append(where, "scope = ?")
		args = append(args, scopes[0])
	} else if len(scopes) > 1 {
		placeholders := make([]string, len(scopes))
		for i, sc := range scopes {
			placeholders[i] = "?"
			args = append(args, sc)
		}
		where = append(where, "scope IN ("+strings.Join(placeholders, ",")+")")
	}

	terms := extractSearchTerms(query)
	if query != "" {
		var likeClauses []string
		fullPat := "%" + escapeLike(query) + "%"
		likeClauses = append(likeClauses, "(content LIKE ? ESCAPE '\\' OR key_name LIKE ? ESCAPE '\\' OR category LIKE ? ESCAPE '\\' OR source LIKE ? ESCAPE '\\')")
		args = append(args, fullPat, fullPat, fullPat, fullPat)

		for _, term := range terms {
			if term == query {
				continue
			}
			pat := "%" + escapeLike(term) + "%"
			likeClauses = append(likeClauses, "(content LIKE ? ESCAPE '\\' OR key_name LIKE ? ESCAPE '\\')")
			args = append(args, pat, pat)
		}
		where = append(where, "("+strings.Join(likeClauses, " OR ")+")")
	}

	sqlQuery := `SELECT ` + memoryCols + ` FROM memories WHERE ` + strings.Join(where, " AND ") + ` ORDER BY updated_at DESC LIMIT ?`
	args = append(args, maxMemoryCandidateFetch)

	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var candidates []domain.Memory
	for rows.Next() {
		m, err := scanMemory(rows)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if query != "" && len(candidates) > 1 {
		qLower := strings.ToLower(query)
		type scored struct {
			mem   domain.Memory
			score int
		}
		list := make([]scored, len(candidates))
		for i, m := range candidates {
			hay := strings.ToLower(m.Key + " " + m.Content + " " + m.Category + " " + m.Source)
			sc := 0
			if strings.Contains(hay, qLower) {
				sc += 10
			}
			if m.Key != "" && strings.Contains(strings.ToLower(m.Key), qLower) {
				sc += 5
			}
			for _, term := range terms {
				if strings.Contains(hay, strings.ToLower(term)) {
					sc += 2
				}
			}
			list[i] = scored{mem: m, score: sc}
		}
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].score != list[j].score {
				return list[i].score > list[j].score
			}
			return list[i].mem.UpdatedAt.After(list[j].mem.UpdatedAt)
		})
		for i := range list {
			candidates[i] = list[i].mem
		}
	}

	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	return candidates, nil
}

// CorrectMemory creates a new versioned memory row superseding an existing active memory.
// The old record remains in SQLite for audit history with superseded_by pointing to the new ID
// and is excluded from default active queries/search.
func (s *Store) MigrateQuarantinedMemory(ctx context.Context, id, targetSessionID string) (domain.Memory, error) {
	targetScope := CanonicalSessionMemoryScope(targetSessionID)
	if targetScope == "" || !IsCanonicalSessionMemoryScope(targetScope) {
		return domain.Memory{}, fmt.Errorf("%w: explicit target session_id is required", ErrInvalidInput)
	}
	if utf8.RuneCountInString(targetScope) > maxMemoryScopeRunes {
		return domain.Memory{}, fmt.Errorf("%w: memory scope exceeds %d characters", ErrInvalidInput, maxMemoryScopeRunes)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Memory{}, err
	}
	oldMem, err := scanMemory(tx.QueryRowContext(ctx, "SELECT "+memoryCols+" FROM memories WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.Memory{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.Memory{}, err
	}
	if !IsQuarantinedMemoryScope(oldMem.Scope) || oldMem.Deleted || oldMem.SupersededBy != "" {
		_ = tx.Rollback()
		return domain.Memory{}, fmt.Errorf("%w: only active quarantined legacy memories can be migrated", ErrInvalidTransition)
	}
	now := time.Now().UTC()
	newMem := domain.Memory{ID: "mem_" + uuid.NewString()[:12], Category: oldMem.Category, Scope: targetScope, Key: oldMem.Key, Content: oldMem.Content, Source: oldMem.Source, Version: oldMem.Version + 1, CreatedAt: now, UpdatedAt: now}
	_, err = tx.ExecContext(ctx, "INSERT INTO memories(id, category, scope, key_name, content, source, version, superseded_by, deleted, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, '', 0, ?, ?)", newMem.ID, newMem.Category, newMem.Scope, newMem.Key, newMem.Content, newMem.Source, newMem.Version, nowStr(now), nowStr(now))
	if err != nil {
		_ = tx.Rollback()
		return domain.Memory{}, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE memories SET superseded_by = ?, updated_at = ? WHERE id = ?", newMem.ID, nowStr(now), oldMem.ID); err != nil {
		_ = tx.Rollback()
		return domain.Memory{}, err
	}
	ev, err := s.emitEventTx(tx, "", "", "", "memory.legacy_migrated", map[string]any{"old_id": oldMem.ID, "old_scope": oldMem.Scope, "memory": newMem})
	if err != nil {
		_ = tx.Rollback()
		return domain.Memory{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Memory{}, err
	}
	s.broadcast(ev)
	return newMem, nil
}

func (s *Store) CorrectMemory(ctx context.Context, oldID, newContent, newSource string) (domain.Memory, error) {
	content := strings.TrimSpace(newContent)
	if content == "" {
		return domain.Memory{}, fmt.Errorf("%w: corrected memory content is required", ErrInvalidInput)
	}
	if utf8.RuneCountInString(content) > maxMemoryContentRunes {
		return domain.Memory{}, fmt.Errorf("%w: memory content exceeds %d characters", ErrInvalidInput, maxMemoryContentRunes)
	}
	src := strings.TrimSpace(newSource)
	if utf8.RuneCountInString(src) > maxMemorySourceRunes {
		return domain.Memory{}, fmt.Errorf("%w: memory source exceeds %d characters", ErrInvalidInput, maxMemorySourceRunes)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Memory{}, err
	}
	oldMem, err := scanMemory(tx.QueryRowContext(ctx, `SELECT `+memoryCols+` FROM memories WHERE id = ?`, oldID))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.Memory{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.Memory{}, err
	}
	if oldMem.Deleted {
		_ = tx.Rollback()
		return domain.Memory{}, fmt.Errorf("%w: cannot correct deleted memory %s", ErrInvalidTransition, oldID)
	}
	if oldMem.SupersededBy != "" {
		_ = tx.Rollback()
		return domain.Memory{}, fmt.Errorf("%w: memory %s was already superseded by %s", ErrInvalidTransition, oldID, oldMem.SupersededBy)
	}

	if src == "" {
		src = oldMem.Source
	}
	now := time.Now().UTC()
	newMem := domain.Memory{
		ID:        "mem_" + uuid.NewString()[:12],
		Category:  oldMem.Category,
		Scope:     oldMem.Scope,
		Key:       oldMem.Key,
		Content:   content,
		Source:    src,
		Version:   oldMem.Version + 1,
		Deleted:   false,
		CreatedAt: now,
		UpdatedAt: now,
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO memories(
			id, category, scope, key_name, content, source, version,
			superseded_by, deleted, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, '', 0, ?, ?)`,
		newMem.ID, newMem.Category, newMem.Scope, newMem.Key, newMem.Content, newMem.Source, newMem.Version,
		nowStr(now), nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Memory{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE memories SET superseded_by = ?, updated_at = ? WHERE id = ?`,
		newMem.ID, nowStr(now), oldMem.ID); err != nil {
		_ = tx.Rollback()
		return domain.Memory{}, err
	}

	ev, err := s.emitEventTx(tx, "", "", "", "memory.corrected", map[string]any{
		"old_id": oldMem.ID,
		"memory": newMem,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Memory{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Memory{}, err
	}
	s.broadcast(ev)
	return newMem, nil
}

// DeleteMemory soft-deletes a memory so it is no longer visible in active lists or search.
func (s *Store) DeleteMemory(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM memories WHERE id = ?`, id).Scan(&exists); err != nil {
		_ = tx.Rollback()
		return err
	}
	if exists == 0 {
		_ = tx.Rollback()
		return ErrNotFound
	}
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `UPDATE memories SET deleted = 1, updated_at = ? WHERE id = ?`, nowStr(now), id); err != nil {
		_ = tx.Rollback()
		return err
	}
	ev, err := s.emitEventTx(tx, "", "", "", "memory.deleted", map[string]any{"memory_id": id})
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.broadcast(ev)
	return nil
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// extractSearchTerms splits a query into up to 8 bounded terms, keeping both ASCII words
// and Chinese/CJK runs (plus bigrams for long CJK phrases) so natural-language goals match
// relevant Chinese memories without full-table dumps.
func extractSearchTerms(query string) []string {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}
	var rawTerms []string
	var cur []rune
	curKind := 0 // 1=alnum, 2=cjk
	flush := func() {
		if len(cur) > 0 {
			rawTerms = append(rawTerms, string(cur))
			cur = cur[:0]
			curKind = 0
		}
	}
	for _, r := range q {
		switch {
		case unicode.Is(unicode.Han, r):
			if curKind != 2 {
				flush()
				curKind = 2
			}
			cur = append(cur, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-':
			if curKind != 1 {
				flush()
				curKind = 1
			}
			cur = append(cur, r)
		default:
			flush()
		}
	}
	flush()

	seen := make(map[string]struct{}, len(rawTerms))
	out := make([]string, 0, 8)
	add := func(t string) {
		if len(out) >= 8 {
			return
		}
		t = strings.TrimSpace(t)
		if t == "" {
			return
		}
		if utf8.RuneCountInString(t) < 2 {
			return
		}
		k := strings.ToLower(t)
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		out = append(out, t)
	}

	for _, tok := range rawTerms {
		runes := []rune(tok)
		if len(runes) >= 2 {
			add(tok)
		}
		// For longer Chinese phrases (e.g. "帮我查一下树莓派的部署说明"), add 2-char windows
		// so relevant memories containing "树莓派" or "部署" still match.
		if len(runes) >= 4 && unicode.Is(unicode.Han, runes[0]) {
			for i := 0; i+2 <= len(runes) && len(out) < 8; i += 2 {
				add(string(runes[i : i+2]))
			}
		}
	}
	return out
}
