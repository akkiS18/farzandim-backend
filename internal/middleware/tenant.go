package middleware

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/farzandim/backend/internal/db"
	"github.com/gin-gonic/gin"
)

func TenantMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctxUserID := strings.TrimSpace(c.GetString("userID"))
		ctxSchoolID := strings.TrimSpace(c.GetString("schoolID"))
		headerSchoolID := strings.TrimSpace(c.GetHeader("X-School-ID"))

		var schoolID string
		if ctxUserID != "" {
			// Authenticated requests MUST be strictly bound to the signed JWT's school_id.
			if ctxSchoolID == "" {
				c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: token maktabga biriktirilmagan"})
				c.Abort()
				return
			}
			if headerSchoolID != "" && !strings.EqualFold(headerSchoolID, ctxSchoolID) {
				c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: boshqa maktab ma'lumotlariga kirish taqiqlangan"})
				c.Abort()
				return
			}
			schoolID = ctxSchoolID
		} else {
			// 1. Unauthenticated endpoints (login, parent-access, ping): resolve from header first.
			schoolID = headerSchoolID

			// 2. Fall back to resolving school dynamically by request subdomain (skip generic non-school subdomains like games/localhost on login)
			subdomain := extractSubdomain(c)
			isLoginPath := strings.HasSuffix(c.Request.URL.Path, "/login")
			isGenericSubdomain := subdomain == "localhost" || subdomain == "games" || subdomain == "api" || subdomain == "www"

			if schoolID == "" && !(isLoginPath && isGenericSubdomain) {
				resolvedID, err := db.FindSchoolIDBySubdomain(subdomain)
				if err == nil && resolvedID != "" {
					schoolID = resolvedID
				} else {
					log.Printf("[TENANT RESOLUTION WARNING] Subdomain '%s' resolution error: %v", subdomain, err)
				}
			}

			// 3. If still empty and this is a login request, try auto-resolving school by user identifier (phone or passport)
			if schoolID == "" && isLoginPath {
				bodyBytes, err := io.ReadAll(c.Request.Body)
				if err == nil && len(bodyBytes) > 0 {
					c.Request.Body = io.NopCloser(bytes.NewBuffer(bodyBytes)) // restore body for downstream handlers
					var loginReq struct {
						Phone      string `json:"phone"`
						DocumentNo string `json:"document_no"`
					}
					if json.Unmarshal(bodyBytes, &loginReq) == nil {
						identifier := loginReq.DocumentNo
						if identifier == "" {
							identifier = loginReq.Phone
						}
						if identifier != "" {
							if autoSchoolID, err := db.FindSchoolIDByUserIdentifier(identifier); err == nil && autoSchoolID != "" {
								schoolID = autoSchoolID
								log.Printf("[TENANT AUTO-RESOLVE] User '%s' auto-routed to school ID '%s'", identifier, autoSchoolID)
							}
						}
					}
				}
				// If auto-resolve didn't match a unique school on localhost, fall back to subdomain resolution
				if schoolID == "" && isGenericSubdomain {
					if resolvedID, err := db.FindSchoolIDBySubdomain(subdomain); err == nil && resolvedID != "" {
						schoolID = resolvedID
					}
				}
			}
		}

		if schoolID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Tenant routing failed: Could not determine school database from subdomain, headers, or token context"})
			c.Abort()
			return
		}

		// 3. Resolve database connection pool from the manager
		tenantDB, err := db.TenantConnManager.GetTenantDB(schoolID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{
				"error":   "Failed to route request to tenant database",
				"details": err.Error(),
			})
			c.Abort()
			return
		}

		// The token only proves who the user is. Role and account state come from the database,
		// so a demoted or deleted user loses access at once, not when the token expires.
		if ctxUserID != "" {
			userID, convErr := strconv.Atoi(ctxUserID)
			if convErr != nil {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid or expired token"})
				return
			}
			role, roleErr := CurrentTenantRole(c.Request.Context(), tenantDB, userID)
			if errors.Is(roleErr, sql.ErrNoRows) {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Foydalanuvchi hisobi o'chirilgan yoki faol emas"})
				return
			}
			if roleErr != nil {
				c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "Foydalanuvchini tekshirib bo'lmadi, qayta urinib ko'ring"})
				return
			}
			c.Set("role", role)
		}

		// 4. Set the DB pool in the request context for handlers to consume
		c.Set("tenantDB", tenantDB)
		c.Set("currentSchoolID", schoolID)

		c.Next()
	}
}

// CurrentTenantRole returns the role an active user has now, or sql.ErrNoRows if there is no such user.
func CurrentTenantRole(ctx context.Context, tenantDB *sql.DB, userID int) (string, error) {
	var role string
	err := tenantDB.QueryRowContext(ctx,
		"SELECT r.name FROM users u JOIN roles r ON r.id = u.role_id WHERE u.id = $1 AND u.is_deleted = false",
		userID).Scan(&role)
	return role, err
}

func extractSubdomain(c *gin.Context) string {
	rawURL := c.GetHeader("Origin")
	if rawURL == "" {
		rawURL = c.GetHeader("Referer")
	}

	var host string
	if rawURL != "" {
		if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
			host = u.Host
		}
	}

	if host == "" {
		host = c.GetHeader("X-Forwarded-Host")
	}
	if host == "" {
		host = c.Request.Host
	}

	if idx := strings.Index(host, ":"); idx != -1 {
		host = host[:idx]
	}

	if host == "localhost" || host == "127.0.0.1" || strings.HasPrefix(host, "::1") {
		return "localhost"
	}

	parts := strings.Split(host, ".")
	if len(parts) >= 3 {
		// e.g. test_school.akademx.uz -> test_school
		return parts[0]
	}

	return host
}
