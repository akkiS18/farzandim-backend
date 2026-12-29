package services

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const googleJWKSURL = "https://www.googleapis.com/oauth2/v3/certs"

// GoogleIdentity holds verified user profile claims extracted from a Google ID token.
type GoogleIdentity struct {
	Sub           string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	FirstName     string `json:"first_name"`
	LastName      string `json:"last_name"`
	FullName      string `json:"full_name"`
	Picture       string `json:"picture"`
}

type googleJWKSResponse struct {
	Keys []struct {
		Kty string `json:"kty"`
		Alg string `json:"alg"`
		Use string `json:"use"`
		Kid string `json:"kid"`
		N   string `json:"n"`
		E   string `json:"e"`
	} `json:"keys"`
}

type googleIDTokenClaims struct {
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
	GivenName     string `json:"given_name"`
	FamilyName    string `json:"family_name"`
	Picture       string `json:"picture"`
	jwt.RegisteredClaims
}

var (
	googleJWKSMu      sync.RWMutex
	googleJWKSKeys    = map[string]*rsa.PublicKey{}
	googleJWKSExpires time.Time
	googleHTTPClient  = &http.Client{Timeout: 8 * time.Second}
)

func parseRSAPublicKey(nStr, eStr string) (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(nStr)
	if err != nil {
		return nil, fmt.Errorf("decode jwk modulus: %w", err)
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(eStr)
	if err != nil {
		return nil, fmt.Errorf("decode jwk exponent: %w", err)
	}
	if len(nBytes) == 0 || len(eBytes) == 0 {
		return nil, errors.New("empty jwk key parameters")
	}
	n := new(big.Int).SetBytes(nBytes)
	e := new(big.Int).SetBytes(eBytes).Int64()
	if e <= 0 || e > (1<<31-1) {
		return nil, errors.New("invalid jwk exponent")
	}
	return &rsa.PublicKey{N: n, E: int(e)}, nil
}

func fetchGooglePublicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	googleJWKSMu.RLock()
	if time.Now().Before(googleJWKSExpires) {
		if key, ok := googleJWKSKeys[kid]; ok {
			googleJWKSMu.RUnlock()
			return key, nil
		}
	}
	googleJWKSMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, googleJWKSURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := googleHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch google certs: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("google certs endpoint returned HTTP %d", resp.StatusCode)
	}

	var jwks googleJWKSResponse
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		return nil, fmt.Errorf("decode google certs: %w", err)
	}

	parsed := make(map[string]*rsa.PublicKey, len(jwks.Keys))
	for _, k := range jwks.Keys {
		if k.Kty != "RSA" || k.Kid == "" || k.N == "" || k.E == "" {
			continue
		}
		if pub, err := parseRSAPublicKey(k.N, k.E); err == nil {
			parsed[k.Kid] = pub
		}
	}
	if len(parsed) == 0 {
		return nil, errors.New("no valid RSA keys returned by google")
	}

	googleJWKSMu.Lock()
	googleJWKSKeys = parsed
	googleJWKSExpires = time.Now().Add(1 * time.Hour)
	googleJWKSMu.Unlock()

	key, ok := parsed[kid]
	if !ok {
		return nil, fmt.Errorf("google signing key %q not found", kid)
	}
	return key, nil
}

// VerifyGoogleIDToken verifies a Google ID token against Google's live JWKS certs and allowed client IDs.
func VerifyGoogleIDToken(ctx context.Context, rawToken string, allowedAudiences []string) (*GoogleIdentity, error) {
	if len(allowedAudiences) == 0 {
		return nil, errors.New("google OAuth client ID is not configured on the server")
	}
	keyFunc := func(token *jwt.Token) (interface{}, error) {
		kid, _ := token.Header["kid"].(string)
		if strings.TrimSpace(kid) == "" {
			return nil, errors.New("google id token missing kid header")
		}
		return fetchGooglePublicKey(ctx, kid)
	}
	return VerifyGoogleIDTokenWithKeyFunc(rawToken, allowedAudiences, keyFunc)
}

// VerifyGoogleIDTokenWithKeyFunc verifies RS256 signature, issuer, audience, expiry, and extracts GoogleIdentity.
func VerifyGoogleIDTokenWithKeyFunc(rawToken string, allowedAudiences []string, keyFunc jwt.Keyfunc) (*GoogleIdentity, error) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return nil, errors.New("google id token is empty")
	}
	if len(allowedAudiences) == 0 {
		return nil, errors.New("no allowed google OAuth audiences configured")
	}

	claims := &googleIDTokenClaims{}
	tok, err := jwt.ParseWithClaims(rawToken, claims, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return keyFunc(token)
	}, jwt.WithValidMethods([]string{"RS256"}))
	if err != nil || !tok.Valid {
		return nil, fmt.Errorf("invalid google id token: %w", err)
	}

	if claims.Issuer != "https://accounts.google.com" && claims.Issuer != "accounts.google.com" {
		return nil, fmt.Errorf("invalid google token issuer: %s", claims.Issuer)
	}

	audMatched := false
	for _, aud := range claims.Audience {
		for _, allowed := range allowedAudiences {
			if strings.TrimSpace(allowed) != "" && aud == strings.TrimSpace(allowed) {
				audMatched = true
				break
			}
		}
		if audMatched {
			break
		}
	}
	if !audMatched {
		return nil, errors.New("google id token audience mismatch")
	}

	sub := strings.TrimSpace(claims.Subject)
	if sub == "" {
		return nil, errors.New("google id token missing subject")
	}

	email := strings.ToLower(strings.TrimSpace(claims.Email))
	firstName := strings.TrimSpace(claims.GivenName)
	lastName := strings.TrimSpace(claims.FamilyName)
	fullName := strings.TrimSpace(claims.Name)
	if firstName == "" && fullName != "" {
		parts := strings.Fields(fullName)
		firstName = parts[0]
		if len(parts) > 1 && lastName == "" {
			lastName = strings.Join(parts[1:], " ")
		}
	}
	if fullName == "" {
		fullName = strings.TrimSpace(firstName + " " + lastName)
	}

	return &GoogleIdentity{
		Sub:           sub,
		Email:         email,
		EmailVerified: claims.EmailVerified,
		FirstName:     firstName,
		LastName:      lastName,
		FullName:      fullName,
		Picture:       strings.TrimSpace(claims.Picture),
	}, nil
}
