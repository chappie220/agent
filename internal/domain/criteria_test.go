package domain

import (
	"strings"
	"testing"
)

func TestNormalizeAndDefaultTaskMode(t *testing.T) {
	if got, err := NormalizeTaskMode(""); err != nil || got != TaskModeExecution {
		t.Fatalf("empty mode = (%q, %v), want (%q, nil)", got, err, TaskModeExecution)
	}
	if got, err := NormalizeTaskMode(" EXECUTION "); err != nil || got != TaskModeExecution {
		t.Fatalf("execution mode = (%q, %v), want (%q, nil)", got, err, TaskModeExecution)
	}
	if got, err := NormalizeTaskMode("Conversation"); err != nil || got != TaskModeConversation {
		t.Fatalf("conversation mode = (%q, %v), want (%q, nil)", got, err, TaskModeConversation)
	}
	if _, err := NormalizeTaskMode("invalid"); err == nil {
		t.Fatalf("expected error for invalid task mode")
	}
	if got := DefaultTaskMode(""); got != TaskModeExecution {
		t.Fatalf("DefaultTaskMode(\"\") = %q, want %q", got, TaskModeExecution)
	}
	if got := DefaultTaskMode(TaskModeConversation); got != TaskModeConversation {
		t.Fatalf("DefaultTaskMode(conversation) = %q, want %q", got, TaskModeConversation)
	}
}

func TestParseAndMatchAcceptanceCriteria(t *testing.T) {
	// Single-line string without line breaks stays a single criterion.
	single := ParseAcceptanceCriteria("report.md exists, and contains summary; no extra splitting")
	if len(single) != 1 || single[0].Index != 1 || single[0].Text != "report.md exists, and contains summary; no extra splitting" || len(single[0].Fingerprint) != 64 {
		t.Fatalf("unexpected single-line parse: %+v", single)
	}

	// Multi-line criteria strip common bullet/number prefixes, ignore empty lines, and deduplicate exact normalized entries.
	raw := "\n- [ ] report.md exists\r\n2.   metrics.json   is valid  \n* - not stripped twice\n(3) summary.txt written\n- report.md exists\n"
	parsed := ParseAcceptanceCriteria(raw)
	if len(parsed) != 4 {
		t.Fatalf("expected 4 distinct criteria, got %d: %+v", len(parsed), parsed)
	}
	wantTexts := []string{
		"report.md exists",
		"metrics.json is valid",
		"- not stripped twice",
		"summary.txt written",
	}
	seenFP := map[string]bool{}
	for i, want := range wantTexts {
		if parsed[i].Index != i+1 || parsed[i].Text != want {
			t.Fatalf("criterion[%d] = %+v, want index=%d text=%q", i, parsed[i], i+1, want)
		}
		if len(parsed[i].Fingerprint) != 64 || seenFP[parsed[i].Fingerprint] {
			t.Fatalf("expected unique 64-char fingerprint for criterion[%d], got %q", i, parsed[i].Fingerprint)
		}
		seenFP[parsed[i].Fingerprint] = true
	}

	// Exact normalized matching succeeds for equivalent prefix/whitespace and rejects partial/unrelated text.
	matched, ok := MatchAcceptanceCriterion(raw, "  - metrics.json is   valid ")
	if !ok || matched.Fingerprint != parsed[1].Fingerprint || matched.Text != "metrics.json is valid" {
		t.Fatalf("expected exact normalized match, got (%+v, %v)", matched, ok)
	}
	if _, ok := MatchAcceptanceCriterion(raw, "metrics.json"); ok {
		t.Fatalf("expected partial substring criterion to be rejected")
	}
	if _, ok := MatchAcceptanceCriterion(raw, ""); ok {
		t.Fatalf("expected empty criterion to be rejected")
	}
}

func TestDeriveAndEvaluateAcceptanceRules(t *testing.T) {
	hash64 := strings.Repeat("a", 64)
	raw := strings.Join([]string{
		"- report.txt contains PASS",
		"2. notes/out.md exists",
		"3. file_sha256:checksum.bin=" + hash64,
		"4. test_result:go test ./internal/domain",
		"5. make everything look nice and clean",
	}, "\n")
	rules := DeriveAcceptanceRules(raw)
	if len(rules) != 5 {
		t.Fatalf("expected 5 rules, got %+v", rules)
	}
	if rules[0].Kind != RuleFileContains || rules[0].TargetPath != "report.txt" || rules[0].ExpectedValue != "PASS" {
		t.Fatalf("unexpected rule 0: %+v", rules[0])
	}
	if rules[1].Kind != RuleFileExists || rules[1].TargetPath != "notes/out.md" {
		t.Fatalf("unexpected rule 1: %+v", rules[1])
	}
	if rules[2].Kind != RuleFileSHA256 || rules[2].TargetPath != "checksum.bin" || rules[2].ExpectedValue != hash64 {
		t.Fatalf("unexpected rule 2: %+v", rules[2])
	}
	if rules[3].Kind != RuleTestResult || rules[3].ExpectedValue != "go test ./internal/domain" {
		t.Fatalf("unexpected rule 3: %+v", rules[3])
	}
	if rules[4].Kind != RuleUnknown {
		t.Fatalf("expected unknown rule for ambiguous prose, got %+v", rules[4])
	}

	chineseRule := DeriveAcceptanceRules("report.txt 必须包含 PASS")
	if len(chineseRule) != 1 || chineseRule[0].Kind != RuleFileContains || chineseRule[0].TargetPath != "report.txt" || chineseRule[0].ExpectedValue != "PASS" {
		t.Fatalf("expected structured Chinese file-contains rule, got %+v", chineseRule)
	}
	if err := EvaluateFileRule(chineseRule[0], "notes.txt", []byte("x"), hash64); err == nil {
		t.Fatalf("Chinese report.txt rule must reject unrelated notes.txt")
	}
	if err := EvaluateFileRule(chineseRule[0], "report.txt", []byte("x"), hash64); err == nil {
		t.Fatalf("Chinese report.txt rule must reject content without PASS")
	}
	if err := EvaluateFileRule(chineseRule[0], "report.txt", []byte("PASS"), hash64); err != nil {
		t.Fatalf("Chinese report.txt rule should accept matching content: %v", err)
	}

	// Regression: wrong path notes.txt cannot satisfy report.txt contains PASS.
	if err := EvaluateFileRule(rules[0], "notes.txt", []byte("x"), hash64); err == nil {
		t.Fatalf("expected path mismatch error for notes.txt against report.txt rule")
	}
	if err := EvaluateFileRule(rules[0], "report.txt", []byte("FAIL"), hash64); err == nil {
		t.Fatalf("expected content mismatch error for FAIL against PASS")
	}
	if err := EvaluateFileRule(rules[0], "report.txt", []byte("status: PASS\n"), hash64); err != nil {
		t.Fatalf("expected valid report.txt with PASS to satisfy rule: %v", err)
	}
	if err := EvaluateFileRule(rules[2], "checksum.bin", []byte("ok"), strings.Repeat("b", 64)); err == nil {
		t.Fatalf("expected sha256 mismatch error")
	}
	if err := EvaluateFileRule(rules[2], "checksum.bin", []byte("ok"), hash64); err != nil {
		t.Fatalf("expected matching sha256 to pass: %v", err)
	}
	if err := EvaluateFileRule(rules[3], "report.txt", []byte("ok"), hash64); err == nil {
		t.Fatalf("test_result rule must never be satisfied via EvaluateFileRule")
	}
	if err := EvaluateFileRule(rules[4], "report.txt", []byte("ok"), hash64); err == nil {
		t.Fatalf("unknown rule must never auto-pass")
	}
	if _, ok := NormalizeWorkspaceRulePath("../escape.txt"); ok {
		t.Fatalf("traversal path must be rejected")
	}
	if _, ok := NormalizeWorkspaceRulePath("/etc/passwd"); ok {
		t.Fatalf("absolute path must be rejected")
	}
}
