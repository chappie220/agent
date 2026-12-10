package store

import (
	"context"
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

const (
	personaCols          = `id, name, identity, background, speaking_style, relationship, current_scene, preferences, example_dialogue, active, updated_at`
	maxPersonaNameRunes  = 120
	maxPersonaFieldRunes = 4000
	maxPersonaTotalRunes = 20000
	maxPersonaImportCnt  = 50
)

type CreatePersonaInput struct {
	ID              string
	Name            string
	Identity        string
	Background      string
	SpeakingStyle   string
	Relationship    string
	CurrentScene    string
	Preferences     string
	ExampleDialogue string
	Active          bool
}

type UpdatePersonaInput struct {
	Name            *string
	Identity        *string
	Background      *string
	SpeakingStyle   *string
	Relationship    *string
	CurrentScene    *string
	Preferences     *string
	ExampleDialogue *string
	Active          *bool
}

type PersonaExportBundle struct {
	SchemaVersion int                   `json:"schema_version"`
	ExportedAt    time.Time             `json:"exported_at"`
	Personas      []domain.AgentPersona `json:"personas"`
}

func scanPersona(scanner interface{ Scan(dest ...any) error }) (domain.AgentPersona, error) {
	var p domain.AgentPersona
	var activeInt int
	var uStr string
	err := scanner.Scan(
		&p.ID, &p.Name, &p.Identity, &p.Background, &p.SpeakingStyle,
		&p.Relationship, &p.CurrentScene, &p.Preferences, &p.ExampleDialogue,
		&activeInt, &uStr,
	)
	if err != nil {
		return domain.AgentPersona{}, err
	}
	p.Active = activeInt == 1
	p.UpdatedAt = parseTime(uStr)
	return p, nil
}

func validatePersona(p domain.AgentPersona) error {
	name := strings.TrimSpace(p.Name)
	if name == "" {
		return fmt.Errorf("%w: persona name is required", ErrInvalidInput)
	}
	if utf8.RuneCountInString(name) > maxPersonaNameRunes {
		return fmt.Errorf("%w: persona name exceeds %d characters", ErrInvalidInput, maxPersonaNameRunes)
	}
	fields := []struct {
		label string
		val   string
	}{
		{"identity", p.Identity},
		{"background", p.Background},
		{"speaking_style", p.SpeakingStyle},
		{"relationship", p.Relationship},
		{"current_scene", p.CurrentScene},
		{"preferences", p.Preferences},
		{"example_dialogue", p.ExampleDialogue},
	}
	total := utf8.RuneCountInString(name)
	for _, f := range fields {
		n := utf8.RuneCountInString(f.val)
		if n > maxPersonaFieldRunes {
			return fmt.Errorf("%w: persona field %s exceeds %d characters", ErrInvalidInput, f.label, maxPersonaFieldRunes)
		}
		total += n
	}
	if total > maxPersonaTotalRunes {
		return fmt.Errorf("%w: total persona size exceeds %d characters", ErrInvalidInput, maxPersonaTotalRunes)
	}
	return nil
}

func normalizePersona(p domain.AgentPersona) domain.AgentPersona {
	p.Name = strings.TrimSpace(p.Name)
	p.Identity = strings.TrimSpace(p.Identity)
	p.Background = strings.TrimSpace(p.Background)
	p.SpeakingStyle = strings.TrimSpace(p.SpeakingStyle)
	p.Relationship = strings.TrimSpace(p.Relationship)
	p.CurrentScene = strings.TrimSpace(p.CurrentScene)
	p.Preferences = strings.TrimSpace(p.Preferences)
	p.ExampleDialogue = strings.TrimSpace(p.ExampleDialogue)
	return p
}

func (s *Store) CreatePersona(ctx context.Context, in CreatePersonaInput) (domain.AgentPersona, error) {
	now := time.Now().UTC()
	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = "persona_" + uuid.NewString()[:12]
	}
	if utf8.RuneCountInString(id) > 64 {
		return domain.AgentPersona{}, fmt.Errorf("%w: persona id exceeds 64 characters", ErrInvalidInput)
	}
	p := normalizePersona(domain.AgentPersona{
		ID:              id,
		Name:            in.Name,
		Identity:        in.Identity,
		Background:      in.Background,
		SpeakingStyle:   in.SpeakingStyle,
		Relationship:    in.Relationship,
		CurrentScene:    in.CurrentScene,
		Preferences:     in.Preferences,
		ExampleDialogue: in.ExampleDialogue,
		Active:          in.Active,
		UpdatedAt:       now,
	})
	if err := validatePersona(p); err != nil {
		return domain.AgentPersona{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.AgentPersona{}, err
	}
	if p.Active {
		if _, err := tx.ExecContext(ctx, `UPDATE personas SET active = 0 WHERE active = 1`); err != nil {
			_ = tx.Rollback()
			return domain.AgentPersona{}, err
		}
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO personas(
			id, name, identity, background, speaking_style, relationship,
			current_scene, preferences, example_dialogue, active, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Name, p.Identity, p.Background, p.SpeakingStyle, p.Relationship,
		p.CurrentScene, p.Preferences, p.ExampleDialogue, boolToInt(p.Active), nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.AgentPersona{}, err
	}
	ev, err := s.emitEventTx(tx, "", "", "", "persona.created", map[string]any{"persona": p})
	if err != nil {
		_ = tx.Rollback()
		return domain.AgentPersona{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.AgentPersona{}, err
	}
	s.broadcast(ev)
	return p, nil
}

func (s *Store) GetPersona(ctx context.Context, id string) (domain.AgentPersona, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+personaCols+` FROM personas WHERE id = ?`, id)
	p, err := scanPersona(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.AgentPersona{}, ErrNotFound
	}
	return p, err
}

func (s *Store) GetActivePersona(ctx context.Context) (domain.AgentPersona, bool, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+personaCols+` FROM personas WHERE active = 1 LIMIT 1`)
	p, err := scanPersona(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.AgentPersona{}, false, nil
	}
	if err != nil {
		return domain.AgentPersona{}, false, err
	}
	return p, true, nil
}

func (s *Store) ListPersonas(ctx context.Context) ([]domain.AgentPersona, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+personaCols+` FROM personas ORDER BY active DESC, updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.AgentPersona
	for rows.Next() {
		p, err := scanPersona(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) UpdatePersona(ctx context.Context, id string, in UpdatePersonaInput) (domain.AgentPersona, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.AgentPersona{}, err
	}
	p, err := scanPersona(tx.QueryRowContext(ctx, `SELECT `+personaCols+` FROM personas WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.AgentPersona{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.AgentPersona{}, err
	}
	wasActive := p.Active

	if in.Name != nil {
		p.Name = *in.Name
	}
	if in.Identity != nil {
		p.Identity = *in.Identity
	}
	if in.Background != nil {
		p.Background = *in.Background
	}
	if in.SpeakingStyle != nil {
		p.SpeakingStyle = *in.SpeakingStyle
	}
	if in.Relationship != nil {
		p.Relationship = *in.Relationship
	}
	if in.CurrentScene != nil {
		p.CurrentScene = *in.CurrentScene
	}
	if in.Preferences != nil {
		p.Preferences = *in.Preferences
	}
	if in.ExampleDialogue != nil {
		p.ExampleDialogue = *in.ExampleDialogue
	}
	if in.Active != nil {
		p.Active = *in.Active
	}
	p = normalizePersona(p)
	if err := validatePersona(p); err != nil {
		_ = tx.Rollback()
		return domain.AgentPersona{}, err
	}

	now := time.Now().UTC()
	p.UpdatedAt = now
	if p.Active && !wasActive {
		if _, err := tx.ExecContext(ctx, `UPDATE personas SET active = 0 WHERE active = 1 AND id != ?`, p.ID); err != nil {
			_ = tx.Rollback()
			return domain.AgentPersona{}, err
		}
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE personas
		SET name = ?, identity = ?, background = ?, speaking_style = ?, relationship = ?,
		    current_scene = ?, preferences = ?, example_dialogue = ?, active = ?, updated_at = ?
		WHERE id = ?`,
		p.Name, p.Identity, p.Background, p.SpeakingStyle, p.Relationship,
		p.CurrentScene, p.Preferences, p.ExampleDialogue, boolToInt(p.Active), nowStr(now), p.ID,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.AgentPersona{}, err
	}
	ev, err := s.emitEventTx(tx, "", "", "", "persona.updated", map[string]any{"persona": p})
	if err != nil {
		_ = tx.Rollback()
		return domain.AgentPersona{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.AgentPersona{}, err
	}
	s.broadcast(ev)
	return p, nil
}

func (s *Store) ActivatePersona(ctx context.Context, id string) (domain.AgentPersona, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.AgentPersona{}, err
	}
	p, err := scanPersona(tx.QueryRowContext(ctx, `SELECT `+personaCols+` FROM personas WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.AgentPersona{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.AgentPersona{}, err
	}

	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `UPDATE personas SET active = 0 WHERE active = 1`); err != nil {
		_ = tx.Rollback()
		return domain.AgentPersona{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE personas SET active = 1, updated_at = ? WHERE id = ?`, nowStr(now), p.ID); err != nil {
		_ = tx.Rollback()
		return domain.AgentPersona{}, err
	}
	p.Active = true
	p.UpdatedAt = now

	ev, err := s.emitEventTx(tx, "", "", "", "persona.activated", map[string]any{"persona": p})
	if err != nil {
		_ = tx.Rollback()
		return domain.AgentPersona{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.AgentPersona{}, err
	}
	s.broadcast(ev)
	return p, nil
}

func (s *Store) DeletePersona(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM personas WHERE id = ?`, id).Scan(&exists); err != nil {
		_ = tx.Rollback()
		return err
	}
	if exists == 0 {
		_ = tx.Rollback()
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM personas WHERE id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	ev, err := s.emitEventTx(tx, "", "", "", "persona.deleted", map[string]any{"persona_id": id})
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

func (s *Store) ExportPersonasJSON(ctx context.Context) ([]byte, error) {
	personas, err := s.ListPersonas(ctx)
	if err != nil {
		return nil, err
	}
	if personas == nil {
		personas = []domain.AgentPersona{}
	}
	bundle := PersonaExportBundle{
		SchemaVersion: 1,
		ExportedAt:    time.Now().UTC(),
		Personas:      personas,
	}
	return json.MarshalIndent(bundle, "", "  ")
}

// ImportPersonasJSON imports personas from either a PersonaExportBundle, a JSON array of personas,
// or a single AgentPersona object. Enforces length validation and active-persona uniqueness.
func (s *Store) ImportPersonasJSON(ctx context.Context, raw []byte) ([]domain.AgentPersona, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty persona import payload", ErrInvalidInput)
	}

	var incoming []domain.AgentPersona
	var bundle PersonaExportBundle
	if err := json.Unmarshal([]byte(trimmed), &bundle); err == nil && bundle.Personas != nil {
		incoming = bundle.Personas
	} else {
		var list []domain.AgentPersona
		if err := json.Unmarshal([]byte(trimmed), &list); err == nil && len(list) > 0 {
			incoming = list
		} else {
			var single domain.AgentPersona
			if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
				return nil, fmt.Errorf("%w: invalid persona JSON: %v", ErrInvalidInput, err)
			}
			incoming = []domain.AgentPersona{single}
		}
	}

	if len(incoming) == 0 {
		return nil, fmt.Errorf("%w: no personas provided in import", ErrInvalidInput)
	}
	if len(incoming) > maxPersonaImportCnt {
		return nil, fmt.Errorf("%w: cannot import more than %d personas at once", ErrInvalidInput, maxPersonaImportCnt)
	}

	activeCount := 0
	now := time.Now().UTC()
	seenIDs := make(map[string]struct{}, len(incoming))
	prepared := make([]domain.AgentPersona, 0, len(incoming))
	for _, item := range incoming {
		p := normalizePersona(item)
		if p.ID == "" {
			p.ID = "persona_" + uuid.NewString()[:12]
		}
		if utf8.RuneCountInString(p.ID) > 64 {
			return nil, fmt.Errorf("%w: persona id %q exceeds 64 characters", ErrInvalidInput, p.ID)
		}
		if _, dup := seenIDs[p.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate persona id %q in import", ErrInvalidInput, p.ID)
		}
		seenIDs[p.ID] = struct{}{}
		if err := validatePersona(p); err != nil {
			return nil, err
		}
		if p.Active {
			activeCount++
		}
		p.UpdatedAt = now
		prepared = append(prepared, p)
	}
	if activeCount > 1 {
		return nil, fmt.Errorf("%w: import payload cannot mark more than one persona as active", ErrInvalidInput)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if activeCount == 1 {
		if _, err := tx.ExecContext(ctx, `UPDATE personas SET active = 0 WHERE active = 1`); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
	}
	for _, p := range prepared {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO personas(
				id, name, identity, background, speaking_style, relationship,
				current_scene, preferences, example_dialogue, active, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				name = excluded.name,
				identity = excluded.identity,
				background = excluded.background,
				speaking_style = excluded.speaking_style,
				relationship = excluded.relationship,
				current_scene = excluded.current_scene,
				preferences = excluded.preferences,
				example_dialogue = excluded.example_dialogue,
				active = excluded.active,
				updated_at = excluded.updated_at`,
			p.ID, p.Name, p.Identity, p.Background, p.SpeakingStyle, p.Relationship,
			p.CurrentScene, p.Preferences, p.ExampleDialogue, boolToInt(p.Active), nowStr(now),
		)
		if err != nil {
			_ = tx.Rollback()
			return nil, err
		}
	}

	ev, err := s.emitEventTx(tx, "", "", "", "persona.imported", map[string]any{
		"count": len(prepared),
	})
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.broadcast(ev)
	return prepared, nil
}
