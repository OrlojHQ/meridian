package domain

import (
	"strings"
	"testing"
)

func TestNormalizeWorkQueueTitle(t *testing.T) {
	t.Parallel()
	got, err := NormalizeWorkQueueTitle("  Split   auth\nmigration  ")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "Split auth migration" {
		t.Fatalf("got %q", got)
	}
	for _, bad := range []string{"", "   ", "bad\x00title", "bad\x07bell", strings.Repeat("a", WorkQueueMaxTitleBytes+1)} {
		if _, err := NormalizeWorkQueueTitle(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestValidateWorkQueuePrompt(t *testing.T) {
	t.Parallel()
	if _, _, err := ValidateWorkQueuePrompt("", ""); err == nil {
		t.Fatal("expected error when both prompt and issueRef are empty")
	}
	if _, issue, err := ValidateWorkQueuePrompt("", " #316 "); err != nil || issue != "#316" {
		t.Fatalf("issueRef-only failed: %q, %v", issue, err)
	}
	if _, _, err := ValidateWorkQueuePrompt(strings.Repeat("x", WorkQueueMaxPromptBytes+1), ""); err == nil {
		t.Fatal("expected error for oversized prompt")
	}
	if _, _, err := ValidateWorkQueuePrompt("ok", "bad\nref"); err == nil {
		t.Fatal("expected error for multiline issueRef")
	}
}

func TestHasWorkQueueCycle(t *testing.T) {
	t.Parallel()
	items := []WorkQueueItem{
		{ID: "a"},
		{ID: "b", AfterItemID: "a"},
		{ID: "c", AfterItemID: "b"},
	}
	if !HasWorkQueueCycle(items, "a", "a") {
		t.Fatal("self cycle should be detected")
	}
	if !HasWorkQueueCycle(items, "a", "c") {
		t.Fatal("indirect cycle a -> c -> b -> a should be detected")
	}
	if HasWorkQueueCycle(items, "d", "c") {
		t.Fatal("valid new dependency d -> c flagged as cycle")
	}
}
