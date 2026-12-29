package services

import (
	"strings"
	"testing"
)

func TestGenerateStudentKey(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		k, err := GenerateStudentKey()
		if err != nil {
			t.Fatalf("GenerateStudentKey failed: %v", err)
		}
		if len(k) != 9 || k[4] != '-' {
			t.Fatalf("expected XXXX-XXXX format, got %q", k)
		}
		for idx, ch := range k {
			if idx == 4 {
				continue
			}
			if !strings.ContainsRune(StudentKeyAlphabet, ch) {
				t.Fatalf("character %q not in allowed unambiguous alphabet", ch)
			}
		}
		if seen[k] {
			t.Fatalf("duplicate key generated: %q", k)
		}
		seen[k] = true
	}
}

func TestNormalizeStudentKey(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"k7p9-m2qx", "K7P9-M2QX"},
		{" k7p9 m2qx ", "K7P9-M2QX"},
		{"K7P9M2QX", "K7P9-M2QX"},
		{" ab 12 cd ", "AB12CD"},
	}
	for _, tc := range cases {
		if got := NormalizeStudentKey(tc.in); got != tc.want {
			t.Errorf("NormalizeStudentKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
