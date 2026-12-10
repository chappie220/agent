package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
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

// migrateLegacyProviderCredentialsTx transactionally and idempotently migrates any legacy
// settings["provider.config"].api_key into origin-scoped provider_credentials:
//   - Writes the origin-bound record FIRST using INSERT OR IGNORE (never overwrites an existing newer origin record).
//   - Verifies the origin-bound record exists before scrubbing api_key from settings["provider.config"].
//   - Rejects/skips unsafe URLs (userinfo, non-http(s), metadata) without reusing keys across origins.
func migrateLegacyProviderCredentialsTx(tx *sql.Tx) error {
	var raw string
	err := tx.QueryRow(`SELECT value_json FROM settings WHERE key = 'provider.config'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(raw) == "" {
		return nil
	}

	var cfgMap map[string]any
	if err := json.Unmarshal([]byte(raw), &cfgMap); err != nil {
		// Preserve non-JSON or unrecognized settings cleanly without failing startup.
		return nil
	}
	rawKey, _ := cfgMap["api_key"].(string)
	apiKey := strings.TrimSpace(rawKey)
	if apiKey == "" {
		return nil
	}

	rawProvider, _ := cfgMap["name"].(string)
	providerName := strings.ToLower(strings.TrimSpace(rawProvider))
	if providerName == "" {
		providerName = "openai-compatible"
	}

	rawBaseURL, _ := cfgMap["base_url"].(string)
	if strings.TrimSpace(rawBaseURL) == "" {
		rawBaseURL = "https://api.openai.com/v1"
	}
	origin, err := normalizeMigrationOrigin(rawBaseURL)
	if err != nil {
		// Never delete or clear legacy api_key when the target origin is invalid/unsafe:
		// return an error so the migration transaction rolls back and preserves the legacy
		// credential untouched until the operator fixes base_url or rotates the secret.
		return fmt.Errorf("cannot migrate legacy provider api_key for invalid/unsafe base_url %q: %w (legacy setting preserved unchanged)", rawBaseURL, err)
	}

	now := nowStr(time.Now().UTC())
	// 1. Write origin-bound credential FIRST using INSERT OR IGNORE so existing origin records are NEVER overwritten.
	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO provider_credentials(provider_name, origin, api_key, updated_at)
		VALUES (?, ?, ?, ?)`,
		providerName, origin, apiKey, now,
	); err != nil {
		return fmt.Errorf("insert origin-bound legacy credential: %w", err)
	}

	// 2. Confirm the origin-bound record is present AND matches the legacy key BEFORE scrubbing settings.
	// If provider_credentials already holds a DIFFERENT key for the same (provider_name, origin),
	// fail closed and roll back so neither credential is overwritten or silently deleted.
	var storedKey string
	if err := tx.QueryRow(`
		SELECT api_key FROM provider_credentials
		WHERE provider_name = ? AND origin = ?`,
		providerName, origin,
	).Scan(&storedKey); err != nil {
		return fmt.Errorf("verify migrated origin credential before scrubbing legacy setting: %w", err)
	}
	storedKey = strings.TrimSpace(storedKey)
	if storedKey == "" {
		return fmt.Errorf("migrated origin credential is unexpectedly empty for %s@%s", providerName, origin)
	}
	if subtle.ConstantTimeCompare([]byte(storedKey), []byte(apiKey)) != 1 {
		return fmt.Errorf("legacy provider api_key conflicts with existing origin-bound credential for %s@%s; rolling back migration to preserve both credentials", providerName, origin)
	}

	// 3. Scrub legacy un-scoped api_key from settings["provider.config"] in the same transaction.
	delete(cfgMap, "api_key")
	cfgMap["has_key"] = false
	cleaned, err := json.Marshal(cfgMap)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE settings SET value_json = ?, updated_at = ? WHERE key = 'provider.config'`,
		string(cleaned), now); err != nil {
		return fmt.Errorf("scrub legacy api_key from provider.config: %w", err)
	}
	return nil
}

func normalizeMigrationOrigin(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
		return "", fmt.Errorf("invalid base url")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("unsafe url components")
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if host == "" || host == "metadata" || host == "metadata.google.internal" || host == "metadata.goog" {
		return "", fmt.Errorf("unsafe host %q", host)
	}
	if addr, perr := netip.ParseAddr(host); perr == nil {
		addr = addr.Unmap()
		if addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || netip.MustParsePrefix("169.254.0.0/16").Contains(addr) {
			return "", fmt.Errorf("unsafe ip host %q", host)
		}
	}
	port := strings.TrimSpace(u.Port())
	if port != "" {
		n, perr := strconv.Atoi(port)
		if perr != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("invalid port %q", port)
		}
	} else if scheme == "https" {
		port = "443"
	} else {
		port = "80"
	}
	if strings.Contains(host, ":") {
		return fmt.Sprintf("%s://[%s]:%s", scheme, host, port), nil
	}
	return fmt.Sprintf("%s://%s:%s", scheme, host, port), nil
}
