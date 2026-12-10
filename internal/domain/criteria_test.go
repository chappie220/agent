package domain

import "testing"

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
