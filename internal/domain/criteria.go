package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"
)

// NormalizeTaskMode validates and normalizes a task mode string.
// Empty mode defaults to TaskModeExecution for backward compatibility.
func NormalizeTaskMode(raw string) (TaskMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(TaskModeExecution):
		return TaskModeExecution, nil
	case string(TaskModeConversation):
		return TaskModeConversation, nil
	default:
		return "", fmt.Errorf("invalid task mode %q (must be %q or %q)", raw, TaskModeConversation, TaskModeExecution)
	}
}

// DefaultTaskMode returns TaskModeConversation when explicitly set, and TaskModeExecution otherwise.
func DefaultTaskMode(m TaskMode) TaskMode {
	if strings.EqualFold(strings.TrimSpace(string(m)), string(TaskModeConversation)) {
		return TaskModeConversation
	}
	return TaskModeExecution
}

// ParseAcceptanceCriteria conservatively parses acceptance criteria text into distinct criteria.
// When line breaks exist, each non-empty line is stripped of common bullet/number prefixes.
// When no line breaks exist, the whole string is treated as a single criterion.
func ParseAcceptanceCriteria(raw string) []CriterionSpec {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	if strings.TrimSpace(s) == "" {
		return nil
	}

	var lines []string
	if strings.Contains(s, "\n") {
		lines = strings.Split(s, "\n")
	} else {
		lines = []string{s}
	}

	seen := make(map[string]struct{}, len(lines))
	out := make([]CriterionSpec, 0, len(lines))
	for _, line := range lines {
		norm := NormalizeCriterionText(line)
		if norm == "" {
			continue
		}
		fp := hashNormalizedCriterion(norm)
		if _, dup := seen[fp]; dup {
			continue
		}
		seen[fp] = struct{}{}
		out = append(out, CriterionSpec{
			Index:       len(out) + 1,
			Text:        norm,
			Fingerprint: fp,
		})
	}
	return out
}

// NormalizeCriterionText strips common leading bullet/number prefixes and collapses runs of whitespace.
func NormalizeCriterionText(s string) string {
	cleaned := stripCriterionPrefix(strings.TrimSpace(s))
	if cleaned == "" {
		return ""
	}
	return strings.Join(strings.Fields(cleaned), " ")
}

// CriterionFingerprint returns the stable SHA-256 hex digest of a normalized criterion.
func CriterionFingerprint(text string) string {
	norm := NormalizeCriterionText(text)
	if norm == "" {
		return ""
	}
	return hashNormalizedCriterion(norm)
}

// MatchAcceptanceCriterion checks whether candidate is an exact normalized match
// for one of the task's parsed acceptance criteria.
func MatchAcceptanceCriterion(acceptanceCriteria, candidate string) (CriterionSpec, bool) {
	candFP := CriterionFingerprint(candidate)
	if candFP == "" {
		return CriterionSpec{}, false
	}
	for _, c := range ParseAcceptanceCriteria(acceptanceCriteria) {
		if c.Fingerprint == candFP {
			return c, true
		}
	}
	return CriterionSpec{}, false
}

func hashNormalizedCriterion(norm string) string {
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}

func stripCriterionPrefix(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}

	// Markdown checkbox prefixes: "- [ ] ", "- [x] ", "* [ ] ", etc.
	for _, p := range []string{"- [ ] ", "- [x] ", "- [X] ", "* [ ] ", "* [x] ", "* [X] "} {
		if strings.HasPrefix(s, p) {
			return strings.TrimSpace(s[len(p):])
		}
	}

	// Common bullet prefixes followed by whitespace: "- ", "* ", "• ", "◦ ", "▪ ".
	for _, bullet := range []string{"-", "*", "•", "◦", "▪"} {
		if strings.HasPrefix(s, bullet) {
			rest := s[len(bullet):]
			if len(rest) > 0 && isSpacePrefix(rest) {
				return strings.TrimSpace(rest)
			}
		}
	}

	// Parenthesized numbers: "(1) foo", "(12) foo".
	if strings.HasPrefix(s, "(") {
		i := 1
		for i < len(s) && i <= 4 && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i > 1 && i < len(s) && s[i] == ')' {
			rest := s[i+1:]
			if len(rest) > 0 && isSpacePrefix(rest) {
				return strings.TrimSpace(rest)
			}
		}
	}

	// Numbered prefixes: "1. foo", "2) foo".
	i := 0
	for i < len(s) && i < 4 && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i > 0 && i < len(s) && (s[i] == '.' || s[i] == ')') {
		rest := s[i+1:]
		if len(rest) > 0 && isSpacePrefix(rest) {
			return strings.TrimSpace(rest)
		}
	}

	return s
}

func isSpacePrefix(s string) bool {
	for _, r := range s {
		return unicode.IsSpace(r)
	}
	return false
}
