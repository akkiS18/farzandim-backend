package services

import (
	"crypto/rand"
	"crypto/rsa"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestVerifyGoogleIDTokenWithKeyFunc(t *testing.T) {
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate rsa key: %v", err)
	}
	keyFunc := func(token *jwt.Token) (interface{}, error) {
		return &privKey.PublicKey, nil
	}

	sign := func(claims googleIDTokenClaims) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "test-kid"
		s, err := tok.SignedString(privKey)
		if err != nil {
			t.Fatalf("failed to sign token: %v", err)
		}
		return s
	}

	validToken := sign(googleIDTokenClaims{
		Email:         "Parent@Gmail.com",
		EmailVerified: true,
		GivenName:     "Aziz",
		FamilyName:    "Karimov",
		Name:          "Aziz Karimov",
		Picture:       "https://lh3.googleusercontent.com/pic",
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   "google-sub-123",
			Issuer:    "https://accounts.google.com",
			Audience:  jwt.ClaimStrings{"my-web-client-id.apps.googleusercontent.com"},
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})

	identity, err := VerifyGoogleIDTokenWithKeyFunc(validToken, []string{"my-web-client-id.apps.googleusercontent.com"}, keyFunc)
	if err != nil {
		t.Fatalf("expected valid token to succeed, got: %v", err)
	}
	if identity.Sub != "google-sub-123" || identity.Email != "parent@gmail.com" || identity.FirstName != "Aziz" || identity.LastName != "Karimov" {
		t.Fatalf("unexpected identity: %+v", identity)
	}

	// Wrong audience -> error
	if _, err := VerifyGoogleIDTokenWithKeyFunc(validToken, []string{"other-client-id"}, keyFunc); err == nil {
		t.Error("expected audience mismatch error")
	}

	// Wrong issuer -> error
	badIssuer := sign(googleIDTokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   "google-sub-123",
			Issuer:    "https://evil.example.com",
			Audience:  jwt.ClaimStrings{"my-web-client-id.apps.googleusercontent.com"},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	if _, err := VerifyGoogleIDTokenWithKeyFunc(badIssuer, []string{"my-web-client-id.apps.googleusercontent.com"}, keyFunc); err == nil {
		t.Error("expected invalid issuer error")
	}

	// Expired -> error
	expired := sign(googleIDTokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   "google-sub-123",
			Issuer:    "https://accounts.google.com",
			Audience:  jwt.ClaimStrings{"my-web-client-id.apps.googleusercontent.com"},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Minute)),
		},
	})
	if _, err := VerifyGoogleIDTokenWithKeyFunc(expired, []string{"my-web-client-id.apps.googleusercontent.com"}, keyFunc); err == nil {
		t.Error("expected expired token error")
	}

	// Missing sub -> error
	noSub := sign(googleIDTokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "accounts.google.com",
			Audience:  jwt.ClaimStrings{"my-web-client-id.apps.googleusercontent.com"},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	if _, err := VerifyGoogleIDTokenWithKeyFunc(noSub, []string{"my-web-client-id.apps.googleusercontent.com"}, keyFunc); err == nil {
		t.Error("expected missing subject error")
	}
}
