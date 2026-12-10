package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

func normalizeCredentialKey(providerName, origin string) (string, string, error) {
	p := strings.ToLower(strings.TrimSpace(providerName))
	if p == "" {
		p = "openai-compatible"
	}
	o := strings.ToLower(strings.TrimSpace(origin))
	if o == "" {
		return "", "", fmt.Errorf("%w: credential origin is required", ErrInvalidInput)
	}
	return p, o, nil
}

// SetProviderOriginCredential stores or replaces an API key scoped strictly to (providerName, origin).
// Passing an empty apiKey deletes any stored credential for that (providerName, origin).
func (s *Store) SetProviderOriginCredential(ctx context.Context, providerName, origin, apiKey string) error {
	p, o, err := normalizeCredentialKey(providerName, origin)
	if err != nil {
		return err
	}
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return s.DeleteProviderOriginCredential(ctx, p, o)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := nowStr(time.Now().UTC())
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO provider_credentials(provider_name, origin, api_key, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(provider_name, origin) DO UPDATE SET
			api_key = excluded.api_key,
			updated_at = excluded.updated_at`,
		p, o, key, now,
	)
	return err
}

// GetProviderOriginCredential looks up the API key strictly scoped to (providerName, origin).
func (s *Store) GetProviderOriginCredential(ctx context.Context, providerName, origin string) (string, bool, error) {
	p, o, err := normalizeCredentialKey(providerName, origin)
	if err != nil {
		return "", false, err
	}
	var key string
	err = s.db.QueryRowContext(ctx, `
		SELECT api_key FROM provider_credentials
		WHERE provider_name = ? AND origin = ?`, p, o,
	).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "", false, nil
	}
	return key, true, nil
}

// DeleteProviderOriginCredential removes the stored credential for (providerName, origin).
func (s *Store) DeleteProviderOriginCredential(ctx context.Context, providerName, origin string) error {
	p, o, err := normalizeCredentialKey(providerName, origin)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.ExecContext(ctx, `DELETE FROM provider_credentials WHERE provider_name = ? AND origin = ?`, p, o)
	return err
}

// ListProviderCredentialOrigins returns non-secret provider/origin pairs that have saved credentials.
func (s *Store) ListProviderCredentialOrigins(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT provider_name, origin FROM provider_credentials
		ORDER BY provider_name ASC, origin ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p, o string
		if err := rows.Scan(&p, &o); err != nil {
			return nil, err
		}
		out = append(out, p+"@"+o)
	}
	return out, rows.Err()
}
