package services

import (
	"crypto/rand"
	"math/big"
	"strings"
)

// Unambiguous uppercase alphanumeric alphabet (excludes 0, 1, O, I, L).
const StudentKeyAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

// GenerateStudentKey creates a cryptographically random 8-character key formatted as XXXX-XXXX.
func GenerateStudentKey() (string, error) {
	max := big.NewInt(int64(len(StudentKeyAlphabet)))
	raw := make([]byte, 8)
	for i := 0; i < 8; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		raw[i] = StudentKeyAlphabet[n.Int64()]
	}
	return string(raw[:4]) + "-" + string(raw[4:]), nil
}

// NormalizeStudentKey strips spaces/hyphens and uppercases the input.
// 8-character student keys are formatted as XXXX-XXXX; 6-character legacy invite codes remain XXXXXX.
func NormalizeStudentKey(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	clean := b.String()
	if len(clean) == 8 {
		return clean[:4] + "-" + clean[4:]
	}
	return clean
}
