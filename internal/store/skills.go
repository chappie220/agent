package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/local/new-agent/internal/domain"
	"gopkg.in/yaml.v3"
)

const (
	skillSummaryCols         = `name, description, version, enabled, failure_count, source_path, updated_at`
	skillFullCols            = `name, description, version, enabled, failure_count, source_path, body_markdown, previous_body, updated_at`
	maxSkillDescRunes        = 500
	maxSkillBodyRunes        = 32000
	maxSkillSyncFiles        = 100
	maxSkillFileBytes        = 64 * 1024
	defaultDisableFailThresh = 3
)

var skillNameRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

type CreateSkillInput struct {
	Name         string
	Description  string
	Enabled      *bool
	SourcePath   string
	BodyMarkdown string
}

type UpdateSkillInput struct {
	Description   *string
	Enabled       *bool
	SourcePath    *string
	BodyMarkdown  *string
	ResetFailures bool
}

func scanSkillSummary(scanner interface{ Scan(dest ...any) error }) (domain.SkillSummary, error) {
	var sk domain.SkillSummary
	var enabledInt int
	var uStr string
	err := scanner.Scan(&sk.Name, &sk.Description, &sk.Version, &enabledInt, &sk.FailureCount, &sk.SourcePath, &uStr)
	if err != nil {
		return domain.SkillSummary{}, err
	}
	sk.Enabled = enabledInt == 1
	sk.UpdatedAt = parseTime(uStr)
	return sk, nil
}

func scanSkillFull(scanner interface{ Scan(dest ...any) error }) (domain.Skill, error) {
	var sk domain.Skill
	var enabledInt int
	var uStr string
	err := scanner.Scan(
		&sk.Name, &sk.Description, &sk.Version, &enabledInt, &sk.FailureCount,
		&sk.SourcePath, &sk.BodyMarkdown, &sk.PreviousBody, &uStr,
	)
	if err != nil {
		return domain.Skill{}, err
	}
	sk.Enabled = enabledInt == 1
	sk.UpdatedAt = parseTime(uStr)
	return sk, nil
}

func validateSkillFields(name, desc, body string) error {
	if !skillNameRegexp.MatchString(name) {
		return fmt.Errorf("%w: skill name %q must match ^[a-z0-9][a-z0-9._-]{0,63}$", ErrInvalidInput, name)
	}
	if strings.TrimSpace(desc) == "" {
		return fmt.Errorf("%w: skill description is required", ErrInvalidInput)
	}
	if utf8.RuneCountInString(desc) > maxSkillDescRunes {
		return fmt.Errorf("%w: skill description exceeds %d characters", ErrInvalidInput, maxSkillDescRunes)
	}
	if utf8.RuneCountInString(body) > maxSkillBodyRunes {
		return fmt.Errorf("%w: skill body_markdown exceeds %d characters", ErrInvalidInput, maxSkillBodyRunes)
	}
	return nil
}

// ListSkillSummaries returns ONLY progressive-disclosure metadata (never body_markdown).
func (s *Store) ListSkillSummaries(ctx context.Context, enabledOnly bool) ([]domain.SkillSummary, error) {
	q := `SELECT ` + skillSummaryCols + ` FROM skills`
	if enabledOnly {
		q += ` WHERE enabled = 1`
	}
	q += ` ORDER BY name ASC`

	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.SkillSummary
	for rows.Next() {
		sk, err := scanSkillSummary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sk)
	}
	return out, rows.Err()
}

func (s *Store) GetSkill(ctx context.Context, name string) (domain.Skill, error) {
	name = strings.TrimSpace(strings.ToLower(name))
	row := s.db.QueryRowContext(ctx, `SELECT `+skillFullCols+` FROM skills WHERE name = ?`, name)
	sk, err := scanSkillFull(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Skill{}, ErrNotFound
	}
	return sk, err
}

func (s *Store) CreateSkill(ctx context.Context, in CreateSkillInput) (domain.Skill, error) {
	name := strings.TrimSpace(strings.ToLower(in.Name))
	desc := strings.TrimSpace(in.Description)
	body := in.BodyMarkdown
	if err := validateSkillFields(name, desc, body); err != nil {
		return domain.Skill{}, err
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Skill{}, err
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM skills WHERE name = ?`, name).Scan(&exists); err != nil {
		_ = tx.Rollback()
		return domain.Skill{}, err
	}
	if exists > 0 {
		_ = tx.Rollback()
		return domain.Skill{}, fmt.Errorf("%w: skill %q already exists", ErrInvalidInput, name)
	}

	now := time.Now().UTC()
	sk := domain.Skill{
		Name:         name,
		Description:  desc,
		Version:      1,
		Enabled:      enabled,
		FailureCount: 0,
		SourcePath:   strings.TrimSpace(in.SourcePath),
		BodyMarkdown: body,
		PreviousBody: "",
		UpdatedAt:    now,
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO skills(
			name, description, version, enabled, failure_count, source_path,
			body_markdown, previous_body, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, '', ?)`,
		sk.Name, sk.Description, sk.Version, boolToInt(sk.Enabled), sk.FailureCount,
		sk.SourcePath, sk.BodyMarkdown, nowStr(now),
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Skill{}, err
	}
	ev, err := s.emitEventTx(tx, "", "", "", "skill.created", map[string]any{
		"name":        sk.Name,
		"description": sk.Description,
		"version":     sk.Version,
		"enabled":     sk.Enabled,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Skill{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Skill{}, err
	}
	s.broadcast(ev)
	return sk, nil
}

func (s *Store) UpdateSkill(ctx context.Context, name string, in UpdateSkillInput) (domain.Skill, error) {
	name = strings.TrimSpace(strings.ToLower(name))
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Skill{}, err
	}
	sk, err := scanSkillFull(tx.QueryRowContext(ctx, `SELECT `+skillFullCols+` FROM skills WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.Skill{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.Skill{}, err
	}

	if in.Description != nil {
		sk.Description = strings.TrimSpace(*in.Description)
	}
	if in.Enabled != nil {
		sk.Enabled = *in.Enabled
	}
	if in.SourcePath != nil {
		sk.SourcePath = strings.TrimSpace(*in.SourcePath)
	}
	if in.BodyMarkdown != nil && *in.BodyMarkdown != sk.BodyMarkdown {
		sk.PreviousBody = sk.BodyMarkdown
		sk.BodyMarkdown = *in.BodyMarkdown
		sk.Version++
	}
	if in.ResetFailures {
		sk.FailureCount = 0
	}
	if err := validateSkillFields(sk.Name, sk.Description, sk.BodyMarkdown); err != nil {
		_ = tx.Rollback()
		return domain.Skill{}, err
	}

	now := time.Now().UTC()
	sk.UpdatedAt = now
	_, err = tx.ExecContext(ctx, `
		UPDATE skills
		SET description = ?, version = ?, enabled = ?, failure_count = ?,
		    source_path = ?, body_markdown = ?, previous_body = ?, updated_at = ?
		WHERE name = ?`,
		sk.Description, sk.Version, boolToInt(sk.Enabled), sk.FailureCount,
		sk.SourcePath, sk.BodyMarkdown, sk.PreviousBody, nowStr(now), sk.Name,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Skill{}, err
	}
	ev, err := s.emitEventTx(tx, "", "", "", "skill.updated", map[string]any{
		"name":          sk.Name,
		"version":       sk.Version,
		"enabled":       sk.Enabled,
		"failure_count": sk.FailureCount,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Skill{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Skill{}, err
	}
	s.broadcast(ev)
	return sk, nil
}

// RecordSkillFailure increments a skill's failure_count and disables it automatically once
// failure_count reaches disableThreshold (defaults to 3 when <= 0).
func (s *Store) RecordSkillFailure(ctx context.Context, name, reason string, disableThreshold int) (domain.Skill, error) {
	name = strings.TrimSpace(strings.ToLower(name))
	if disableThreshold <= 0 {
		disableThreshold = defaultDisableFailThresh
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Skill{}, err
	}
	sk, err := scanSkillFull(tx.QueryRowContext(ctx, `SELECT `+skillFullCols+` FROM skills WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.Skill{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.Skill{}, err
	}

	sk.FailureCount++
	autoDisabled := false
	if sk.FailureCount >= disableThreshold && sk.Enabled {
		sk.Enabled = false
		autoDisabled = true
	}
	now := time.Now().UTC()
	sk.UpdatedAt = now
	if _, err := tx.ExecContext(ctx, `UPDATE skills SET failure_count = ?, enabled = ?, updated_at = ? WHERE name = ?`,
		sk.FailureCount, boolToInt(sk.Enabled), nowStr(now), sk.Name); err != nil {
		_ = tx.Rollback()
		return domain.Skill{}, err
	}

	ev, err := s.emitEventTx(tx, "", "", "", "skill.failed", map[string]any{
		"name":          sk.Name,
		"failure_count": sk.FailureCount,
		"auto_disabled": autoDisabled,
		"reason":        strings.TrimSpace(reason),
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Skill{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Skill{}, err
	}
	s.broadcast(ev)
	return sk, nil
}

// RollbackSkill restores previous_body into body_markdown, increments version, resets failure_count,
// and swaps the displaced body into previous_body so rollback is auditable and reversible.
func (s *Store) RollbackSkill(ctx context.Context, name string) (domain.Skill, error) {
	name = strings.TrimSpace(strings.ToLower(name))
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Skill{}, err
	}
	sk, err := scanSkillFull(tx.QueryRowContext(ctx, `SELECT `+skillFullCols+` FROM skills WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return domain.Skill{}, ErrNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return domain.Skill{}, err
	}
	if sk.PreviousBody == "" {
		_ = tx.Rollback()
		return domain.Skill{}, fmt.Errorf("%w: skill %q has no previous body to roll back to", ErrInvalidTransition, name)
	}

	prev := sk.PreviousBody
	sk.PreviousBody = sk.BodyMarkdown
	sk.BodyMarkdown = prev
	sk.Version++
	sk.FailureCount = 0
	now := time.Now().UTC()
	sk.UpdatedAt = now

	_, err = tx.ExecContext(ctx, `
		UPDATE skills
		SET version = ?, failure_count = 0, body_markdown = ?, previous_body = ?, updated_at = ?
		WHERE name = ?`,
		sk.Version, sk.BodyMarkdown, sk.PreviousBody, nowStr(now), sk.Name,
	)
	if err != nil {
		_ = tx.Rollback()
		return domain.Skill{}, err
	}
	ev, err := s.emitEventTx(tx, "", "", "", "skill.rolled_back", map[string]any{
		"name":    sk.Name,
		"version": sk.Version,
	})
	if err != nil {
		_ = tx.Rollback()
		return domain.Skill{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Skill{}, err
	}
	s.broadcast(ev)
	return sk, nil
}

func (s *Store) DeleteSkill(ctx context.Context, name string) error {
	name = strings.TrimSpace(strings.ToLower(name))
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM skills WHERE name = ?`, name).Scan(&exists); err != nil {
		_ = tx.Rollback()
		return err
	}
	if exists == 0 {
		_ = tx.Rollback()
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM skills WHERE name = ?`, name); err != nil {
		_ = tx.Rollback()
		return err
	}
	ev, err := s.emitEventTx(tx, "", "", "", "skill.deleted", map[string]any{"name": name})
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

type skillFrontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Enabled     *bool  `yaml:"enabled"`
}

// SyncSkillsFromDir scans skillsDir for `<slug>/SKILL.md` or `<slug>.md` files, parses YAML
// frontmatter metadata, and upserts them into SQLite while preserving version history on body changes.
func (s *Store) SyncSkillsFromDir(ctx context.Context, skillsDir string) ([]domain.SkillSummary, error) {
	if strings.TrimSpace(skillsDir) == "" {
		return s.ListSkillSummaries(ctx, false)
	}
	info, err := os.Stat(skillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return s.ListSkillSummaries(ctx, false)
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: skills path is not a directory", ErrInvalidInput)
	}

	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return nil, err
	}

	type parsedSkill struct {
		name        string
		description string
		enabled     *bool
		sourcePath  string
		body        string
	}
	var discovered []parsedSkill
	for _, entry := range entries {
		if len(discovered) >= maxSkillSyncFiles {
			break
		}
		var filePath, fallbackName string
		if entry.IsDir() {
			cand := filepath.Join(skillsDir, entry.Name(), "SKILL.md")
			if st, serr := os.Stat(cand); serr == nil && !st.IsDir() && st.Size() <= maxSkillFileBytes {
				filePath = cand
				fallbackName = strings.ToLower(entry.Name())
			}
		} else if strings.HasSuffix(strings.ToLower(entry.Name()), ".md") {
			cand := filepath.Join(skillsDir, entry.Name())
			if st, serr := os.Stat(cand); serr == nil && !st.IsDir() && st.Size() <= maxSkillFileBytes {
				filePath = cand
				fallbackName = strings.ToLower(strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())))
			}
		}
		if filePath == "" {
			continue
		}
		raw, rerr := os.ReadFile(filePath)
		if rerr != nil {
			continue
		}
		fm, body := parseSkillMarkdown(string(raw))
		name := strings.TrimSpace(strings.ToLower(fm.Name))
		if name == "" {
			name = fallbackName
		}
		desc := strings.TrimSpace(fm.Description)
		if desc == "" {
			desc = firstNonEmptyLine(body)
		}
		if err := validateSkillFields(name, desc, body); err != nil {
			continue
		}
		discovered = append(discovered, parsedSkill{
			name:        name,
			description: desc,
			enabled:     fm.Enabled,
			sourcePath:  filePath,
			body:        body,
		})
	}

	changed := 0
	for _, d := range discovered {
		existing, gerr := s.GetSkill(ctx, d.name)
		if errors.Is(gerr, ErrNotFound) {
			if _, cerr := s.CreateSkill(ctx, CreateSkillInput{
				Name:         d.name,
				Description:  d.description,
				Enabled:      d.enabled,
				SourcePath:   d.sourcePath,
				BodyMarkdown: d.body,
			}); cerr == nil {
				changed++
			}
			continue
		}
		if gerr != nil {
			continue
		}
		if existing.Description != d.description || existing.BodyMarkdown != d.body || existing.SourcePath != d.sourcePath {
			desc := d.description
			src := d.sourcePath
			body := d.body
			if _, uerr := s.UpdateSkill(ctx, d.name, UpdateSkillInput{
				Description:  &desc,
				Enabled:      d.enabled,
				SourcePath:   &src,
				BodyMarkdown: &body,
			}); uerr == nil {
				changed++
			}
		}
	}

	if changed > 0 {
		s.mu.Lock()
		tx, terr := s.db.BeginTx(ctx, nil)
		if terr == nil {
			ev, eerr := s.emitEventTx(tx, "", "", "", "skill.synced", map[string]any{"changed": changed})
			if eerr == nil && tx.Commit() == nil {
				s.broadcast(ev)
			} else {
				_ = tx.Rollback()
			}
		}
		s.mu.Unlock()
	}

	return s.ListSkillSummaries(ctx, false)
}

func parseSkillMarkdown(raw string) (skillFrontmatter, string) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return skillFrontmatter{}, strings.TrimSpace(normalized)
	}
	rest := normalized[len("---\n"):]
	idx := strings.Index(rest, "\n---\n")
	endLen := len("\n---\n")
	if idx < 0 {
		if strings.HasSuffix(rest, "\n---") {
			idx = len(rest) - len("\n---")
			endLen = len("\n---")
		} else {
			return skillFrontmatter{}, strings.TrimSpace(normalized)
		}
	}
	fmRaw := rest[:idx]
	body := strings.TrimSpace(rest[idx+endLen:])
	var fm skillFrontmatter
	_ = yaml.Unmarshal([]byte(fmRaw), &fm)
	return fm, body
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(strings.TrimLeft(line, "#*- "))
		if trimmed != "" {
			if utf8.RuneCountInString(trimmed) > 120 {
				return string([]rune(trimmed)[:120])
			}
			return trimmed
		}
	}
	return "Skill instructions"
}
