package handlers

import (
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/farzandim/backend/internal/analytics"
	"github.com/farzandim/backend/internal/audit"
	"github.com/farzandim/backend/internal/db"
	"github.com/farzandim/backend/internal/middleware"
	"github.com/farzandim/backend/internal/utils"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

const (
	maxLoginAttempts = 5
	loginLockWindow  = 15 * time.Minute

	// Initial password of new parent accounts; the app asks to change it at first login.
	initialParentPassword = "123456"
)

type loginAttemptState struct {
	failures    int
	lockedUntil time.Time
	lastFailed  time.Time
}

type loginAttemptTracker struct {
	mu       sync.Mutex
	attempts map[string]*loginAttemptState
}

var loginAttempts = &loginAttemptTracker{
	attempts: make(map[string]*loginAttemptState),
}

func (t *loginAttemptTracker) checkBlocked(key string) (int, bool) {
	if key == "" {
		return 0, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	state, ok := t.attempts[key]
	if !ok {
		return 0, false
	}
	now := time.Now()
	if !state.lockedUntil.IsZero() {
		if now.Before(state.lockedUntil) {
			secs := int(state.lockedUntil.Sub(now).Seconds())
			if secs < 1 {
				secs = 1
			}
			return secs, true
		}
		// Lock expired: clear state
		delete(t.attempts, key)
		return 0, false
	}
	if !state.lastFailed.IsZero() && now.Sub(state.lastFailed) > loginLockWindow {
		delete(t.attempts, key)
	}
	return 0, false
}

func (t *loginAttemptTracker) recordFailure(key string) (remaining int, lockedSeconds int) {
	if key == "" {
		return maxLoginAttempts, 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	state, ok := t.attempts[key]
	if !ok || (!state.lastFailed.IsZero() && now.Sub(state.lastFailed) > loginLockWindow) {
		state = &loginAttemptState{}
		t.attempts[key] = state
	}
	state.failures++
	state.lastFailed = now
	if state.failures >= maxLoginAttempts {
		state.lockedUntil = now.Add(loginLockWindow)
		return 0, int(loginLockWindow.Seconds())
	}
	return maxLoginAttempts - state.failures, 0
}

func (t *loginAttemptTracker) reset(key string) {
	if key == "" {
		return
	}
	t.mu.Lock()
	delete(t.attempts, key)
	t.mu.Unlock()
}

var bcryptSemaphore chan struct{}

func init() {
	// Limit bcrypt operations to half of the CPU cores (minimum 2)
	cores := runtime.GOMAXPROCS(0)
	limit := cores / 2
	if limit < 2 {
		limit = 2
	}
	bcryptSemaphore = make(chan struct{}, limit)
}

type AuthHandler struct {
	jwtSecret string
}

func NewAuthHandler(jwtSecret string) *AuthHandler {
	return &AuthHandler{jwtSecret: jwtSecret}
}

type SuperAdminRegisterRequest struct {
	Email     *string `json:"email"`
	Phone     string  `json:"phone" binding:"required"`
	Password  string  `json:"password" binding:"required"`
	FirstName string  `json:"first_name" binding:"required"`
	LastName  string  `json:"last_name" binding:"required"`
}

type LoginRequest struct {
	Phone      string `json:"phone"`
	DocumentNo string `json:"document_no"`
	Password   string `json:"password" binding:"required"`
}

type ChangePasswordRequest struct {
	OldPassword string `json:"old_password" binding:"required"`
	NewPassword string `json:"new_password" binding:"required"`
}

type VerifyPasswordRequest struct {
	Password string `json:"password" binding:"required"`
}

func (h *AuthHandler) VerifyPassword(c *gin.Context) {
	var req VerifyPasswordRequest
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Password) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Parol kiritilishi shart"})
		return
	}

	userIDVal, exists := c.Get("userID")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized: User ID missing"})
		return
	}
	userIDStr, ok := userIDVal.(string)
	if !ok || strings.TrimSpace(userIDStr) == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized: Invalid User ID"})
		return
	}

	tenantDBVal, exists := c.Get("tenantDB")
	if !exists || tenantDBVal == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Tenant database mapping failure"})
		return
	}
	tenantDB, ok := tenantDBVal.(*sql.DB)
	if !ok || tenantDB == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Tenant database mapping failure"})
		return
	}

	schoolID := c.GetString("currentSchoolID")
	attemptKey := "verify:" + schoolID + ":" + userIDStr
	if lockedSecs, blocked := loginAttempts.checkBlocked(attemptKey); blocked {
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error":                "Juda ko'p noto'g'ri urinishlar. Birozdan so'ng qayta urinib ko'ring",
			"error_code":           "TOO_MANY_ATTEMPTS",
			"remaining_attempts":   0,
			"max_attempts":         maxLoginAttempts,
			"locked_until_seconds": lockedSecs,
		})
		return
	}

	userID, err := strconv.Atoi(userIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Malformed User ID"})
		return
	}

	var passwordHash string
	err = tenantDB.QueryRow(
		"SELECT password_hash FROM users WHERE id = $1 AND is_deleted = false",
		userID,
	).Scan(&passwordHash)
	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Foydalanuvchi topilmadi"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Parolni tekshirishda xatolik"})
		return
	}

	bcryptSemaphore <- struct{}{}
	err = bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(req.Password))
	<-bcryptSemaphore

	if err != nil {
		remaining, lockedSecs := loginAttempts.recordFailure(attemptKey)
		if lockedSecs > 0 {
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error":                "Juda ko'p noto'g'ri urinishlar. 15 daqiqadan so'ng qayta urinib ko'ring",
				"error_code":           "TOO_MANY_ATTEMPTS",
				"remaining_attempts":   0,
				"max_attempts":         maxLoginAttempts,
				"locked_until_seconds": lockedSecs,
			})
			return
		}
		c.JSON(http.StatusForbidden, gin.H{
			"error":              "Kiritilgan parol noto'g'ri",
			"error_code":         "INVALID_PASSWORD",
			"remaining_attempts": remaining,
			"max_attempts":       maxLoginAttempts,
		})
		return
	}

	loginAttempts.reset(attemptKey)
	c.JSON(http.StatusOK, gin.H{"verified": true})
}

func (h *AuthHandler) ChangePassword(c *gin.Context) {
	var req ChangePasswordRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body", "details": err.Error()})
		return
	}

	roleVal, exists := c.Get("role")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized: Role missing"})
		return
	}
	role := roleVal.(string)

	userIDVal, exists := c.Get("userID")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized: User ID missing"})
		return
	}
	userIDStr := userIDVal.(string)

	if role == "SUPER_ADMIN" {
		if err := utils.ValidateAdminPassword(req.NewPassword); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		// Super Admin password change in Central DB
		var passwordHash string
		err := db.CentralDB.QueryRow(
			"SELECT password_hash FROM super_admins WHERE id = $1 AND is_deleted = false",
			userIDStr,
		).Scan(&passwordHash)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Super Admin not found or error occurred"})
			return
		}

		if err := bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(req.OldPassword)); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Eski parol noto'g'ri"})
			return
		}

		newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to encrypt new credentials"})
			return
		}

		result, err := db.CentralDB.ExecContext(c.Request.Context(),
			"UPDATE super_admins SET password_hash = $1, auth_version = auth_version + 1, updated_at = NOW() WHERE id = $2 AND password_hash = $3 AND auth_version = $4 AND is_deleted = false",
			string(newHash), userIDStr, passwordHash, c.GetInt("authVersion"),
		)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update password"})
			return
		}

		if changed, _ := result.RowsAffected(); changed != 1 {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Session changed; sign in again"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "Parol muvaffaqiyatli o'zgartirildi"})
		return
	}

	// For Tenant Users
	tenantDBVal, exists := c.Get("tenantDB")
	if !exists {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Tenant database mapping failure"})
		return
	}
	tenantDB := tenantDBVal.(*sql.DB)

	userID, err := strconv.Atoi(userIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Malformed User ID"})
		return
	}

	tx, err := tenantDB.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Baza tranzaksiyasini boshlab bo'lmadi"})
		return
	}
	defer tx.Rollback()

	var passwordHash string
	err = tx.QueryRow(
		"SELECT password_hash FROM users WHERE id = $1 AND is_deleted = false",
		userID,
	).Scan(&passwordHash)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Foydalanuvchi topilmadi"})
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(req.OldPassword)); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Eski parol noto'g'ri"})
		return
	}

	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to encrypt new credentials"})
		return
	}

	_, err = tx.Exec(
		"UPDATE users SET password_hash = $1, password_reset_required = false, updated_at = NOW() WHERE id = $2",
		string(newHash), userID,
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Parolni yangilashda xatolik", "details": err.Error()})
		return
	}

	// Log change
	audit.LogChange(c, tx, audit.LogData{
		Action:    "UPDATE",
		TableName: "users",
		RecordID:  strconv.Itoa(userID),
		OldValues: map[string]interface{}{"password_status": "old"},
		NewValues: map[string]interface{}{"password_status": "changed"},
	})

	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Tranzaksiyani yakunlab bo'lmadi (Commit)"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Parol muvaffaqiyatli o'zgartirildi"})
}

func (h *AuthHandler) RegisterSuperAdmin(c *gin.Context) {
	if c.GetString("role") != "SUPER_ADMIN" || c.GetInt("authVersion") < 1 {
		c.JSON(http.StatusForbidden, gin.H{"error": "Active super-admin access required"})
		return
	}
	var req SuperAdminRegisterRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	req.FirstName = strings.TrimSpace(req.FirstName)
	req.LastName = strings.TrimSpace(req.LastName)
	req.Phone = utils.NormalizePhone(req.Phone)
	if req.FirstName == "" || req.LastName == "" || len(req.Phone) < 9 || len(req.Phone) > 15 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Valid name and phone are required"})
		return
	}
	if err := utils.ValidateAdminPassword(req.Password); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to encrypt credentials"})
		return
	}

	superAdminID := uuid.New()
	_, err = db.CentralDB.Exec(
		`INSERT INTO super_admins (id, email, phone, password_hash, first_name, last_name) 
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		superAdminID, req.Email, req.Phone, string(hashedPassword), req.FirstName, req.LastName,
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to write super admin record"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"message": "Super Admin registered successfully",
		"id":      superAdminID,
	})
}

func (h *AuthHandler) LoginSuperAdmin(c *gin.Context) {
	var req LoginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	var id uuid.UUID
	var passwordHash string
	var authVersion int
	var firstName, lastName string
	err := db.CentralDB.QueryRow(
		`SELECT id, password_hash, first_name, last_name, auth_version FROM super_admins 
		 WHERE (phone = $1 OR REGEXP_REPLACE(phone, '\D', '', 'g') = REGEXP_REPLACE($1, '\D', '', 'g')) AND is_deleted = false`,
		req.Phone,
	).Scan(&id, &passwordHash, &firstName, &lastName, &authVersion)

	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Telefon yoki parol noto‘g‘ri"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to query Super Admin"})
		return
	}

	bcryptSemaphore <- struct{}{}
	err = bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(req.Password))
	<-bcryptSemaphore

	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Telefon yoki parol noto‘g‘ri"})
		return
	}

	// Super-admin sessions: 30-minute access, 7-day refresh; DB version revokes both.
	token, err := h.generateJWTWithVersion(id.String(), "SUPER_ADMIN", "", "access", 30*time.Minute, authVersion)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to issue auth token"})
		return
	}
	refreshToken, err := h.generateJWTWithVersion(id.String(), "SUPER_ADMIN", "", "refresh", 7*24*time.Hour, authVersion)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to issue refresh token"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"token":         token,
		"refresh_token": refreshToken,
		"user": gin.H{
			"id":         id,
			"first_name": firstName,
			"last_name":  lastName,
			"role":       "SUPER_ADMIN",
		},
	})
}

func canUseInitialParentPassword(role, password string, passwordResetRequired bool) bool {
	return role == "PARENT" && passwordResetRequired && password == initialParentPassword
}

func (h *AuthHandler) LoginTenantUser(c *gin.Context) {
	var req LoginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	schoolIDVal, exists := c.Get("currentSchoolID")
	if !exists {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Dynamic tenant routing failed: School context missing"})
		return
	}
	schoolID := schoolIDVal.(string)

	tenantDBVal, exists := c.Get("tenantDB")
	if !exists {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Tenant database mapping failure"})
		return
	}
	tenantDB := tenantDBVal.(*sql.DB)

	var userID int
	var passwordHash string
	var firstName, lastName string
	var roleName string
	var passportNull, phoneNull, docNoNull sql.NullString
	var passwordResetRequired bool

	docNoClean := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(req.DocumentNo), " ", ""))
	phoneClean := strings.TrimSpace(req.Phone)

	// If phone input contains a passport format (e.g. AD1234567 or AA 1234567), treat it as document_no
	if docNoClean == "" && phoneClean != "" && regexp.MustCompile(`(?i)^[A-Z]{2}\s*\d{7}$`).MatchString(phoneClean) {
		docNoClean = strings.ToUpper(strings.ReplaceAll(phoneClean, " ", ""))
	}

	var err error
	if docNoClean != "" {
		query := `
			SELECT u.id, u.password_hash, u.first_name, u.last_name, r.name, u.passport, u.phone, u.document_no, u.password_reset_required 
			FROM users u 
			JOIN roles r ON u.role_id = r.id 
			WHERE (
				UPPER(TRIM(u.document_no)) = $1 
				OR UPPER(TRIM(u.passport)) = $1 
			) AND u.is_deleted = false`
		err = tenantDB.QueryRow(query, docNoClean).Scan(&userID, &passwordHash, &firstName, &lastName, &roleName, &passportNull, &phoneNull, &docNoNull, &passwordResetRequired)
		if err == sql.ErrNoRows {
			if altSchoolID, findErr := db.FindSchoolIDByUserIdentifier(docNoClean); findErr == nil && altSchoolID != "" && altSchoolID != schoolID {
				if altDB, dbErr := db.TenantConnManager.GetTenantDB(altSchoolID); dbErr == nil {
					schoolID = altSchoolID
					tenantDB = altDB
					err = tenantDB.QueryRow(query, docNoClean).Scan(&userID, &passwordHash, &firstName, &lastName, &roleName, &passportNull, &phoneNull, &docNoNull, &passwordResetRequired)
				}
			}
		}
		if err != nil {
			if err == sql.ErrNoRows {
				c.JSON(http.StatusNotFound, gin.H{
					"error":      "Ushbu pasport seriyasiga ega foydalanuvchi topilmadi",
					"error_code": "PASSPORT_NOT_FOUND",
				})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to query tenant user", "details": err.Error()})
			return
		}
	} else if phoneClean != "" {
		normPhone := utils.NormalizePhone(phoneClean)
		query := `
			SELECT u.id, u.password_hash, u.first_name, u.last_name, r.name, u.passport, u.phone, u.document_no, u.password_reset_required 
			FROM users u 
			JOIN roles r ON u.role_id = r.id 
			WHERE (u.phone = $1 OR REGEXP_REPLACE(u.phone, '\D', '', 'g') = $1) AND u.is_deleted = false`
		err = tenantDB.QueryRow(query, normPhone).Scan(&userID, &passwordHash, &firstName, &lastName, &roleName, &passportNull, &phoneNull, &docNoNull, &passwordResetRequired)
		if err == sql.ErrNoRows {
			if altSchoolID, findErr := db.FindSchoolIDByUserIdentifier(phoneClean); findErr == nil && altSchoolID != "" && altSchoolID != schoolID {
				if altDB, dbErr := db.TenantConnManager.GetTenantDB(altSchoolID); dbErr == nil {
					schoolID = altSchoolID
					tenantDB = altDB
					err = tenantDB.QueryRow(query, normPhone).Scan(&userID, &passwordHash, &firstName, &lastName, &roleName, &passportNull, &phoneNull, &docNoNull, &passwordResetRequired)
				}
			}
		}
		if err != nil {
			if err == sql.ErrNoRows {
				c.JSON(http.StatusNotFound, gin.H{
					"error":      "Ushbu telefon raqamiga ega foydalanuvchi topilmadi",
					"error_code": "PHONE_NOT_FOUND",
				})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to query tenant user", "details": err.Error()})
			return
		}
	} else {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Pasport seriyasi yoki telefon raqami kiritilishi shart"})
		return
	}

	attemptIdentifier := docNoClean
	if attemptIdentifier == "" {
		attemptIdentifier = utils.NormalizePhone(phoneClean)
	}
	attemptKey := schoolID + ":" + attemptIdentifier
	if lockedSecs, blocked := loginAttempts.checkBlocked(attemptKey); blocked {
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error":                "Juda ko'p noto'g'ri urinishlar. Birozdan so'ng qayta urinib ko'ring",
			"error_code":           "TOO_MANY_ATTEMPTS",
			"remaining_attempts":   0,
			"max_attempts":         maxLoginAttempts,
			"locked_until_seconds": lockedSecs,
		})
		return
	}

	bcryptSemaphore <- struct{}{}
	err = bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(req.Password))
	<-bcryptSemaphore

	if err != nil {
		// Parents imported with an auto-generated password may use the initial password, but only
		// until they set their own. Otherwise anyone knowing a passport number could take the account over.
		if canUseInitialParentPassword(roleName, req.Password, passwordResetRequired) {
			newHash, hashErr := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
			if hashErr == nil {
				_, _ = tenantDB.Exec("UPDATE users SET password_hash = $1 WHERE id = $2", string(newHash), userID)
				err = nil
			}
		}
	}

	if err != nil {
		remaining, lockedSecs := loginAttempts.recordFailure(attemptKey)
		if lockedSecs > 0 {
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error":                "Juda ko'p noto'g'ri urinishlar. 15 daqiqadan so'ng qayta urinib ko'ring",
				"error_code":           "TOO_MANY_ATTEMPTS",
				"remaining_attempts":   0,
				"max_attempts":         maxLoginAttempts,
				"locked_until_seconds": lockedSecs,
			})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{
			"error":              "Kiritilgan parol noto'g'ri",
			"error_code":         "INVALID_PASSWORD",
			"remaining_attempts": remaining,
			"max_attempts":       maxLoginAttempts,
		})
		return
	}

	loginAttempts.reset(attemptKey)

	// Generate tenant user JWT tokens (Access: 24h, Refresh: 365d)
	token, err := h.generateJWT(strconv.Itoa(userID), roleName, schoolID, "access", 24*time.Hour)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to issue auth token"})
		return
	}
	refreshToken, err := h.generateJWT(strconv.Itoa(userID), roleName, schoolID, "refresh", 365*24*time.Hour)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to issue refresh token"})
		return
	}

	var passport *string
	if passportNull.Valid {
		passport = &passportNull.String
	}
	var phone *string
	if phoneNull.Valid {
		phone = &phoneNull.String
	}

	schoolName, schoolSubdomain := db.FindSchoolMetaByID(schoolID)
	analytics.TrackLogin(schoolID, userID, roleName)

	c.JSON(http.StatusOK, gin.H{
		"token":         token,
		"refresh_token": refreshToken,
		"user": gin.H{
			"id":                      userID,
			"first_name":              firstName,
			"last_name":               lastName,
			"role":                    roleName,
			"school_id":               schoolID,
			"school_name":             schoolName,
			"school_subdomain":        schoolSubdomain,
			"passport":                passport,
			"phone":                   phone,
			"password_reset_required": passwordResetRequired,
		},
	})
}

type RefreshTokenRequest struct {
	RefreshToken string `json:"refresh_token" binding:"required"`
}

func (h *AuthHandler) RefreshToken(c *gin.Context) {
	var req RefreshTokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Refresh token is required"})
		return
	}

	claims := &middleware.Claims{}
	token, err := jwt.ParseWithClaims(req.RefreshToken, claims, func(token *jwt.Token) (interface{}, error) {
		return []byte(h.jwtSecret), nil
	}, jwt.WithValidMethods([]string{"HS256"}))

	if err != nil || !token.Valid {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or expired refresh token"})
		return
	}

	if claims.TokenType != "refresh" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Token is not a valid refresh token"})
		return
	}

	// Super Admin refresh
	if claims.Role == "SUPER_ADMIN" {
		var authVersion int
		err := db.CentralDB.QueryRowContext(c.Request.Context(), "SELECT auth_version FROM super_admins WHERE id = $1 AND is_deleted = false", claims.UserID).Scan(&authVersion)
		c.Header("Cache-Control", "no-store")
		if err != nil && err != sql.ErrNoRows {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Authentication service unavailable"})
			return
		}
		if err != nil || authVersion < 1 || claims.AuthVersion != authVersion {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Super admin account inactive or deleted"})
			return
		}

		newAccessToken, err := h.generateJWTWithVersion(claims.UserID, "SUPER_ADMIN", "", "access", 30*time.Minute, authVersion)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to issue access token"})
			return
		}
		newRefreshToken, err := h.generateJWTWithVersion(claims.UserID, "SUPER_ADMIN", "", "refresh", 7*24*time.Hour, authVersion)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to issue refresh token"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"token":         newAccessToken,
			"refresh_token": newRefreshToken,
		})
		return
	}

	// Tenant User refresh
	if claims.SchoolID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "School context missing in refresh token"})
		return
	}

	tDB, err := db.TenantConnManager.GetTenantDB(claims.SchoolID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to connect to school database"})
		return
	}

	userID, err := strconv.Atoi(claims.UserID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID in token"})
		return
	}

	// The role always comes from the database: a refresh token must not keep a role that was taken away.
	currentRole, err := middleware.CurrentTenantRole(c.Request.Context(), tDB, userID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Foydalanuvchini tekshirib bo'lmadi, qayta urinib ko'ring"})
		return
	}
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Foydalanuvchi hisobi o'chirilgan yoki faol emas"})
		return
	}

	newAccessToken, err := h.generateJWT(claims.UserID, currentRole, claims.SchoolID, "access", 24*time.Hour)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to issue access token"})
		return
	}
	newRefreshToken, err := h.generateJWT(claims.UserID, currentRole, claims.SchoolID, "refresh", 365*24*time.Hour)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to issue refresh token"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"token":         newAccessToken,
		"refresh_token": newRefreshToken,
	})
}

func (h *AuthHandler) generateJWT(userID, role, schoolID, tokenType string, duration time.Duration) (string, error) {
	return h.generateJWTWithVersion(userID, role, schoolID, tokenType, duration, 0)
}

func (h *AuthHandler) generateJWTWithVersion(userID, role, schoolID, tokenType string, duration time.Duration, authVersion int) (string, error) {
	expirationTime := time.Now().Add(duration)
	claims := &middleware.Claims{
		AuthVersion: authVersion,
		UserID:    userID,
		Role:      role,
		SchoolID:  schoolID,
		TokenType: tokenType,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(expirationTime),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString([]byte(h.jwtSecret))
}


// Logout revokes this super-admin's sessions on every device.
func (h *AuthHandler) LogoutSuperAdmin(c *gin.Context) {
	result, err := db.CentralDB.ExecContext(c.Request.Context(),
		"UPDATE super_admins SET auth_version = auth_version + 1, updated_at = NOW() WHERE id = $1 AND auth_version = $2 AND is_deleted = false",
		c.GetString("userID"), c.GetInt("authVersion"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not revoke sessions; try again"})
		return
	}
	if changed, _ := result.RowsAffected(); changed != 1 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Session already expired"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "All super-admin sessions revoked"})
}

type VerifyParentAccessCodeRequest struct {
	Code string `json:"code" binding:"required"`
}

type RedeemParentAccessCodeRequest struct {
	Code     string `json:"code" binding:"required"`
	Password string `json:"password" binding:"required"`
	Phone    string `json:"phone"`
}

type resolvedParentCode struct {
	CodeID     int
	ParentID   int
	ExpiresAt  time.Time
	FirstName  string
	LastName   string
	Phone      string
	Passport   string
	SchoolID   string
	TenantDB   *sql.DB
}

func (h *AuthHandler) findParentAccessCode(c *gin.Context, rawCode string) (*resolvedParentCode, error) {
	code := strings.ToUpper(strings.TrimSpace(rawCode))
	if code == "" {
		return nil, sql.ErrNoRows
	}

	queryCodeInTenant := func(schoolID string, tdb *sql.DB) (*resolvedParentCode, error) {
		var res resolvedParentCode
		var parentIDNull, studentIDNull sql.NullInt64
		var phoneNull, passportNull sql.NullString
		err := tdb.QueryRow(`
			SELECT pac.id, pac.parent_id, pac.student_id, pac.expires_at
			FROM parent_access_codes pac
			WHERE UPPER(TRIM(pac.code)) = $1
			  AND pac.is_used = false
			  AND pac.expires_at > NOW()
			ORDER BY pac.created_at DESC
			LIMIT 1
		`, code).Scan(&res.CodeID, &parentIDNull, &studentIDNull, &res.ExpiresAt)
		if err != nil {
			return nil, err
		}

		parentID := 0
		if parentIDNull.Valid && parentIDNull.Int64 > 0 {
			parentID = int(parentIDNull.Int64)
		} else if studentIDNull.Valid && studentIDNull.Int64 > 0 {
			// Legacy fallback: find primary parent linked to student
			_ = tdb.QueryRow(`
				SELECT sp.parent_id FROM student_parents sp
				JOIN users u ON u.id = sp.parent_id
				WHERE sp.student_id = $1 AND u.is_deleted = false
				ORDER BY sp.created_at ASC LIMIT 1
			`, studentIDNull.Int64).Scan(&parentID)
		}
		if parentID == 0 {
			return nil, sql.ErrNoRows
		}

		err = tdb.QueryRow(`
			SELECT u.first_name, u.last_name, u.phone, u.passport
			FROM users u
			JOIN roles r ON u.role_id = r.id
			WHERE u.id = $1 AND r.name = 'PARENT' AND u.is_deleted = false
		`, parentID).Scan(&res.FirstName, &res.LastName, &phoneNull, &passportNull)
		if err != nil {
			return nil, err
		}
		res.ParentID = parentID
		res.Phone = phoneNull.String
		res.Passport = passportNull.String
		res.SchoolID = schoolID
		res.TenantDB = tdb
		return &res, nil
	}

	if tdbVal, ok := c.Get("tenantDB"); ok {
		if sidVal, ok2 := c.Get("schoolID"); ok2 {
			if found, err := queryCodeInTenant(sidVal.(string), tdbVal.(*sql.DB)); err == nil {
				return found, nil
			}
		}
	}

	if db.CentralDB != nil {
		rows, err := db.CentralDB.Query("SELECT id FROM schools WHERE is_deleted = false")
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var sid string
				if rows.Scan(&sid) == nil && sid != "" {
					if tdb, err := db.TenantConnManager.GetTenantDB(sid); err == nil {
						if found, ferr := queryCodeInTenant(sid, tdb); ferr == nil {
							return found, nil
						}
					}
				}
			}
		}
	}

	return nil, sql.ErrNoRows
}

// VerifyParentAccessCode validates a 6-character parent invite code and returns parent + children preview.
func (h *AuthHandler) VerifyParentAccessCode(c *gin.Context) {
	var req VerifyParentAccessCodeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Kirish kodi kiritilishi shart"})
		return
	}

	resolved, err := h.findParentAccessCode(c, req.Code)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":      "Kod noto'g'ri, ishlatilgan yoki muddati tugagan",
			"error_code": "INVALID_OR_EXPIRED_CODE",
		})
		return
	}

	type childPreview struct {
		ID        int    `json:"id"`
		FullName  string `json:"full_name"`
		ClassName string `json:"class_name"`
	}
	children := []childPreview{}
	cRows, err := resolved.TenantDB.Query(`
		SELECT s.id, TRIM(u.first_name || ' ' || u.last_name), COALESCE(c.name, '')
		FROM student_parents sp
		JOIN students s ON s.id = sp.student_id AND s.is_deleted = false
		JOIN users u ON u.id = s.user_id AND u.is_deleted = false
		LEFT JOIN classes c ON c.id = s.class_id AND c.is_deleted = false
		WHERE sp.parent_id = $1
		ORDER BY u.first_name, u.last_name
	`, resolved.ParentID)
	if err == nil {
		defer cRows.Close()
		for cRows.Next() {
			var ch childPreview
			if cRows.Scan(&ch.ID, &ch.FullName, &ch.ClassName) == nil {
				children = append(children, ch)
			}
		}
	}

	schoolName, schoolSubdomain := db.FindSchoolMetaByID(resolved.SchoolID)
	c.JSON(http.StatusOK, gin.H{
		"valid":            true,
		"parent_id":        resolved.ParentID,
		"first_name":       resolved.FirstName,
		"last_name":        resolved.LastName,
		"full_name":        strings.TrimSpace(resolved.FirstName + " " + resolved.LastName),
		"phone":            resolved.Phone,
		"passport":         resolved.Passport,
		"school_id":        resolved.SchoolID,
		"school_name":      schoolName,
		"school_subdomain": schoolSubdomain,
		"expires_at":       resolved.ExpiresAt,
		"children":         children,
	})
}

// RedeemParentAccessCode sets the parent's password, marks the code used, and issues JWT tokens.
func (h *AuthHandler) RedeemParentAccessCode(c *gin.Context) {
	var req RedeemParentAccessCodeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Kod va yangi parol kiritilishi shart"})
		return
	}
	if len(strings.TrimSpace(req.Password)) < 4 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Parol kamida 4 ta belgidan iborat bo'lishi kerak"})
		return
	}

	resolved, err := h.findParentAccessCode(c, req.Code)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":      "Kod noto'g'ri, ishlatilgan yoki muddati tugagan",
			"error_code": "INVALID_OR_EXPIRED_CODE",
		})
		return
	}

	bcryptSemaphore <- struct{}{}
	hashBytes, hashErr := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	<-bcryptSemaphore
	if hashErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Parolni xeshlashda xatolik"})
		return
	}

	tx, err := resolved.TenantDB.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Tranzaksiya boshlashda xatolik"})
		return
	}
	defer tx.Rollback()

	res, err := tx.Exec(`
		UPDATE parent_access_codes
		SET is_used = true, used_at = NOW()
		WHERE id = $1 AND is_used = false AND expires_at > NOW()
	`, resolved.CodeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Kodni tasdiqlashda xatolik"})
		return
	}
	if aff, _ := res.RowsAffected(); aff == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "Kod allaqachon ishlatilgan yoki muddati tugagan"})
		return
	}

	phoneToSet := strings.TrimSpace(req.Phone)
	if phoneToSet != "" && strings.TrimSpace(resolved.Phone) == "" {
		norm := utils.NormalizePhone(phoneToSet)
		_, err = tx.Exec(`
			UPDATE users SET password_hash = $1, password_reset_required = false, phone = $2, updated_at = NOW()
			WHERE id = $3 AND is_deleted = false
		`, string(hashBytes), norm, resolved.ParentID)
		resolved.Phone = norm
	} else {
		_, err = tx.Exec(`
			UPDATE users SET password_hash = $1, password_reset_required = false, updated_at = NOW()
			WHERE id = $2 AND is_deleted = false
		`, string(hashBytes), resolved.ParentID)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Parolni saqlashda xatolik"})
		return
	}

	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "O'zgarishlarni saqlashda xatolik"})
		return
	}

	token, err := h.generateJWT(strconv.Itoa(resolved.ParentID), "PARENT", resolved.SchoolID, "access", 24*time.Hour)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to issue auth token"})
		return
	}
	refreshToken, err := h.generateJWT(strconv.Itoa(resolved.ParentID), "PARENT", resolved.SchoolID, "refresh", 365*24*time.Hour)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to issue refresh token"})
		return
	}

	schoolName, schoolSubdomain := db.FindSchoolMetaByID(resolved.SchoolID)
	var passportPtr *string
	if resolved.Passport != "" {
		passportPtr = &resolved.Passport
	}
	var phonePtr *string
	if resolved.Phone != "" {
		phonePtr = &resolved.Phone
	}

	analytics.TrackLogin(resolved.SchoolID, resolved.ParentID, "PARENT")

	c.JSON(http.StatusOK, gin.H{
		"token":         token,
		"refresh_token": refreshToken,
		"user": gin.H{
			"id":                      resolved.ParentID,
			"first_name":              resolved.FirstName,
			"last_name":               resolved.LastName,
			"role":                    "PARENT",
			"school_id":               resolved.SchoolID,
			"school_name":             schoolName,
			"school_subdomain":        schoolSubdomain,
			"passport":                passportPtr,
			"phone":                   phonePtr,
			"password_reset_required": false,
		},
	})
}
