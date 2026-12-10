package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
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

// DeriveAcceptanceRules converts raw user-authored acceptance criteria into immutable
// server-side structured rules. Unrecognized natural-language criteria become RuleUnknown
// and NEVER auto-pass.
func DeriveAcceptanceRules(acceptanceCriteria string) []AcceptanceRule {
	specs := ParseAcceptanceCriteria(acceptanceCriteria)
	if len(specs) == 0 {
		return nil
	}
	rules := make([]AcceptanceRule, 0, len(specs))
	for _, spec := range specs {
		rules = append(rules, ParseAcceptanceRule(spec))
	}
	return rules
}

// MatchAcceptanceRule finds the server-side acceptance rule matching candidate by exact normalized fingerprint.
func MatchAcceptanceRule(rules []AcceptanceRule, candidate string) (AcceptanceRule, bool) {
	candFP := CriterionFingerprint(candidate)
	if candFP == "" {
		return AcceptanceRule{}, false
	}
	for _, r := range rules {
		if r.Fingerprint == candFP {
			return r, true
		}
	}
	return AcceptanceRule{}, false
}

// NormalizeWorkspaceRulePath validates that raw is an explicit, clean workspace-relative file path
// (no leading slash, no traversal, no whitespace, and looks like a concrete file path with an
// extension or subdirectory separator).
func NormalizeWorkspaceRulePath(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "`'\"")
	s = strings.TrimRight(s, ",;:")
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return "", false
	}
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "\\") || strings.Contains(s, ":") {
		return "", false
	}
	s = strings.ReplaceAll(s, "\\", "/")
	clean := path.Clean(s)
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", false
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	// Require concrete file path shape: either contains '/' or a filename dot extension like report.txt.
	base := path.Base(clean)
	if !strings.Contains(clean, "/") {
		dot := strings.LastIndex(base, ".")
		if dot <= 0 || dot >= len(base)-1 {
			return "", false
		}
	}
	return clean, true
}

func isValidSHA256Hex(s string) (string, bool) {
	h := strings.ToLower(strings.Trim(strings.TrimSpace(s), "`'\".,;"))
	if len(h) != 64 {
		return "", false
	}
	if _, err := hex.DecodeString(h); err != nil {
		return "", false
	}
	return h, true
}

func unquoteExpectedValue(raw string) string {
	v := strings.TrimSpace(raw)
	if len(v) >= 2 {
		if (v[0] == '"' && v[len(v)-1] == '"') ||
			(v[0] == '\'' && v[len(v)-1] == '\'') ||
			(v[0] == '`' && v[len(v)-1] == '`') {
			return v[1 : len(v)-1]
		}
	}
	return v
}

// ParseAcceptanceRule conservatively derives a single structured rule from a normalized criterion.
// Ambiguous or unknown natural language yields RuleUnknown so it can never auto-pass.
func ParseAcceptanceRule(spec CriterionSpec) AcceptanceRule {
	base := AcceptanceRule{
		Index:       spec.Index,
		Fingerprint: spec.Fingerprint,
		RawText:     spec.Text,
		Kind:        RuleUnknown,
	}
	text := strings.TrimSpace(spec.Text)
	if text == "" {
		return base
	}
	lower := strings.ToLower(text)

	// 1. Explicit structured prefixes:
	//    file_sha256:<path>=<64hex> or file_sha256 <path> <64hex>
	if strings.HasPrefix(lower, "file_sha256:") || strings.HasPrefix(lower, "file_sha256 ") {
		rest := strings.TrimSpace(text[len("file_sha256"):])
		rest = strings.TrimSpace(strings.TrimPrefix(rest, ":"))
		var rawPath, rawHash string
		if eq := strings.Index(rest, "="); eq > 0 {
			rawPath = rest[:eq]
			rawHash = rest[eq+1:]
		} else {
			fields := strings.Fields(rest)
			if len(fields) == 2 {
				rawPath, rawHash = fields[0], fields[1]
			}
		}
		if p, ok := NormalizeWorkspaceRulePath(rawPath); ok {
			if h, hok := isValidSHA256Hex(rawHash); hok {
				base.Kind = RuleFileSHA256
				base.TargetPath = p
				base.ExpectedValue = h
				return base
			}
		}
		return base
	}

	//    file_contains:<path>=<value> or file_contains <path> <value>
	if strings.HasPrefix(lower, "file_contains:") || strings.HasPrefix(lower, "file_contains ") {
		rest := strings.TrimSpace(text[len("file_contains"):])
		rest = strings.TrimSpace(strings.TrimPrefix(rest, ":"))
		var rawPath, rawVal string
		if eq := strings.Index(rest, "="); eq > 0 {
			rawPath = rest[:eq]
			rawVal = rest[eq+1:]
		} else if sp := strings.IndexAny(rest, " \t"); sp > 0 {
			rawPath = rest[:sp]
			rawVal = strings.TrimSpace(rest[sp+1:])
		}
		if p, ok := NormalizeWorkspaceRulePath(rawPath); ok {
			val := unquoteExpectedValue(rawVal)
			if val != "" {
				base.Kind = RuleFileContains
				base.TargetPath = p
				base.ExpectedValue = val
				return base
			}
		}
		return base
	}

	//    file_exists:<path> or file_exists <path>
	if strings.HasPrefix(lower, "file_exists:") || strings.HasPrefix(lower, "file_exists ") {
		rest := strings.TrimSpace(text[len("file_exists"):])
		rest = strings.TrimSpace(strings.TrimPrefix(rest, ":"))
		if p, ok := NormalizeWorkspaceRulePath(rest); ok {
			base.Kind = RuleFileExists
			base.TargetPath = p
			return base
		}
		return base
	}

	//    test_result:<target> or test_result <target>
	if strings.HasPrefix(lower, "test_result:") || strings.HasPrefix(lower, "test_result ") {
		rest := strings.TrimSpace(text[len("test_result"):])
		rest = strings.TrimSpace(strings.TrimPrefix(rest, ":"))
		val := unquoteExpectedValue(rest)
		if val != "" {
			base.Kind = RuleTestResult
			base.ExpectedValue = val
			return base
		}
		return base
	}

	// 2. Conservative natural-language recognition for explicit workspace file paths.
	//    Optional leading "file " prefix is accepted.
	work := text
	workLower := lower
	if strings.HasPrefix(workLower, "file ") {
		work = strings.TrimSpace(work[len("file "):])
		workLower = strings.ToLower(work)
	}

	sp := strings.IndexAny(work, " \t")
	if sp <= 0 {
		return base
	}
	candPath := work[:sp]
	rest := strings.TrimSpace(work[sp+1:])
	restLower := strings.ToLower(rest)

	normPath, pathOK := NormalizeWorkspaceRulePath(candPath)
	if !pathOK {
		return base
	}

	// "<path> sha256 <64hex>" / "<path> has sha256 <64hex>" / "<path> sha256=<64hex>"
	for _, marker := range []string{"exists and has sha256 ", "exists and sha256 ", "has sha256 ", "sha256 ", "sha256=", "sha256:"} {
		if strings.HasPrefix(restLower, marker) {
			if h, ok := isValidSHA256Hex(rest[len(marker):]); ok {
				base.Kind = RuleFileSHA256
				base.TargetPath = normPath
				base.ExpectedValue = h
				return base
			}
			return base
		}
	}

	// "<path> exists and contains <value>" / "<path> contains <value>"
	for _, marker := range []string{"exists and contains ", "exists, and contains ", "must contain ", "must include ", "contains ", "必须包含", "须包含", "应包含", "需要包含", "包含"} {
		if strings.HasPrefix(restLower, marker) {
			val := unquoteExpectedValue(rest[len(marker):])
			if val != "" {
				base.Kind = RuleFileContains
				base.TargetPath = normPath
				base.ExpectedValue = val
				return base
			}
			return base
		}
	}

	// "<path> exists" / "<path> exists and is verified" / "<path> is verified" / "<path> verified" / "<path> created"
	switch strings.TrimRight(restLower, ".!") {
	case "exists", "exists and is non-empty", "exists and non-empty", "exists and is verified", "exists and verified", "is verified", "verified", "created", "exists and created":
		base.Kind = RuleFileExists
		base.TargetPath = normPath
		return base
	}

	return base
}

// EvaluateFileRule verifies an actual workspace-relative path, file bytes, and SHA-256
// strictly against an immutable server-derived acceptance rule.
func EvaluateFileRule(rule AcceptanceRule, actualRelPath string, actualBytes []byte, actualSHA256 string) error {
	cleanActual := path.Clean(strings.ReplaceAll(strings.TrimSpace(actualRelPath), "\\", "/"))
	switch rule.Kind {
	case RuleFileExists:
		if cleanActual != rule.TargetPath {
			return fmt.Errorf("file path mismatch: rule requires %q, verified %q", rule.TargetPath, cleanActual)
		}
		if len(actualBytes) == 0 {
			return fmt.Errorf("file %q is empty", cleanActual)
		}
		return nil
	case RuleFileContains:
		if cleanActual != rule.TargetPath {
			return fmt.Errorf("file path mismatch: rule requires %q, verified %q", rule.TargetPath, cleanActual)
		}
		if len(actualBytes) == 0 {
			return fmt.Errorf("file %q is empty", cleanActual)
		}
		if !strings.Contains(string(actualBytes), rule.ExpectedValue) {
			return fmt.Errorf("file content mismatch: %q does not contain required text %q", cleanActual, rule.ExpectedValue)
		}
		return nil
	case RuleFileSHA256:
		if cleanActual != rule.TargetPath {
			return fmt.Errorf("file path mismatch: rule requires %q, verified %q", rule.TargetPath, cleanActual)
		}
		if !strings.EqualFold(strings.TrimSpace(actualSHA256), rule.ExpectedValue) {
			return fmt.Errorf("file sha256 mismatch: %q expected %s, got %s", cleanActual, rule.ExpectedValue, actualSHA256)
		}
		return nil
	case RuleTestResult:
		return fmt.Errorf("criterion %q is a test_result rule and cannot be satisfied by verify_file", rule.RawText)
	default:
		return fmt.Errorf("criterion %q is an unknown/unverifiable rule and never auto-passes", rule.RawText)
	}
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
