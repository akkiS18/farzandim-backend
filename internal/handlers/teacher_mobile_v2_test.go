package handlers

import (
	"strings"
	"testing"
)

func TestLoginAttemptTracker(t *testing.T) {
	tracker := &loginAttemptTracker{
		attempts: make(map[string]*loginAttemptState),
	}
	key := "school-1:AA1234567"

	if _, blocked := tracker.checkBlocked(key); blocked {
		t.Fatalf("expected fresh key not to be blocked")
	}

	for i := 1; i <= 4; i++ {
		rem, locked := tracker.recordFailure(key)
		if locked != 0 {
			t.Fatalf("attempt %d should not lock yet", i)
		}
		if rem != maxLoginAttempts-i {
			t.Fatalf("expected remaining %d, got %d", maxLoginAttempts-i, rem)
		}
		if _, blocked := tracker.checkBlocked(key); blocked {
			t.Fatalf("expected key not blocked after %d attempts", i)
		}
	}

	rem, locked := tracker.recordFailure(key)
	if rem != 0 || locked <= 0 {
		t.Fatalf("expected lock on 5th attempt, got rem=%d locked=%d", rem, locked)
	}
	if secs, blocked := tracker.checkBlocked(key); !blocked || secs <= 0 {
		t.Fatalf("expected key to be blocked after 5th attempt")
	}

	tracker.reset(key)
	if _, blocked := tracker.checkBlocked(key); blocked {
		t.Fatalf("expected reset to clear lock")
	}
}

func TestGenerateAccessCode6(t *testing.T) {
	seen := make(map[string]bool)
	ambiguous := "0O1IL"
	for i := 0; i < 40; i++ {
		code := generateAccessCode6()
		if len(code) != 6 {
			t.Fatalf("expected length 6, got %q", code)
		}
		if code != strings.ToUpper(code) {
			t.Fatalf("expected uppercase code, got %q", code)
		}
		for _, ch := range ambiguous {
			if strings.ContainsRune(code, ch) {
				t.Fatalf("unexpected ambiguous char %q in %q", ch, code)
			}
		}
		seen[code] = true
	}
	if len(seen) < 10 {
		t.Fatalf("expected randomness across 40 codes, only %d unique", len(seen))
	}
}

func TestSanitizeExcelSheetName(t *testing.T) {
	used := make(map[string]bool)
	first := sanitizeExcelSheetName("Matematika: 10-sinf / [A*B?]", used)
	if len([]rune(first)) > 31 {
		t.Fatalf("sheet name exceeded 31 chars: %q", first)
	}
	for _, bad := range []string{":", "/", "\\", "?", "*", "[", "]"} {
		if strings.Contains(first, bad) {
			t.Fatalf("sheet name still contains invalid char %q: %q", bad, first)
		}
	}

	second := sanitizeExcelSheetName("Matematika: 10-sinf / [A*B?]", used)
	if second == first {
		t.Fatalf("expected unique duplicate sheet name, got same %q", second)
	}
	if len([]rune(second)) > 31 {
		t.Fatalf("deduped sheet name exceeded 31 chars: %q", second)
	}

	empty := sanitizeExcelSheetName("???", used)
	if empty != "Fan" {
		t.Fatalf("expected fallback 'Fan', got %q", empty)
	}
}
