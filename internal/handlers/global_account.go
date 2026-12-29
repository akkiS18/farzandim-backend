package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/farzandim/backend/internal/config"
	"github.com/farzandim/backend/internal/db"
	"github.com/farzandim/backend/internal/middleware"
	"github.com/farzandim/backend/internal/services"
	"github.com/farzandim/backend/internal/utils"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

const (
	globalParentRole = "GLOBAL_PARENT"
	publicGamesRole  = "PUBLIC_GAME"
	publicSchoolID   = "public"
	publicSchoolName = "Farzandim Games"
)

type keyAttemptState struct {
	failures    int
	lockedUntil time.Time
}

type keyAttemptLimiter struct {
	mu      sync.Mutex
	entries map[string]*keyAttemptState
}

func newKeyAttemptLimiter() *keyAttemptLimiter {
	return &keyAttemptLimiter{entries: map[string]*keyAttemptState{}}
}

func (l *keyAttemptLimiter) checkBlocked(key string) (int, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.entries[key]
	if !ok {
		return 0, false
	}
	if time.Now().After(st.lockedUntil) && !st.lockedUntil.IsZero() {
		delete(l.entries, key)
		return 0, false
	}
	if st.failures >= 5 && time.Now().Before(st.lockedUntil) {
		return int(time.Until(st.lockedUntil).Seconds()) + 1, true
	}
	return 0, false
}

func (l *keyAttemptLimiter) recordFailure(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.entries[key]
	if !ok {
		st = &keyAttemptState{}
		l.entries[key] = st
	}
	st.failures++
	if st.failures >= 5 {
		st.lockedUntil = time.Now().Add(15 * time.Minute)
	}
}

func (l *keyAttemptLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, key)
}

type GlobalAccountHandler struct {
	jwtSecret             string
	googleClientIDs       []string
	gamesAPIURL           string
	internalServiceSecret string
	keyLimiter            *keyAttemptLimiter
	summaryClient         *http.Client
	mergeClient           *http.Client
}

func NewGlobalAccountHandler(cfg *config.Config) *GlobalAccountHandler {
	return &GlobalAccountHandler{
		jwtSecret:             cfg.JWTSecret,
		googleClientIDs:       cfg.GoogleClientIDs,
		gamesAPIURL:           cfg.GamesAPIURL,
		internalServiceSecret: cfg.InternalServiceSecret,
		keyLimiter:            newKeyAttemptLimiter(),
		summaryClient:         &http.Client{Timeout: 5 * time.Second},
		mergeClient:           &http.Client{Timeout: 15 * time.Second},
	}
}

type GlobalUserDTO struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	AvatarURL string `json:"avatar_url"`
}

type GlobalChildDTO struct {
	ID                   string  `json:"id"`
	FirstName            string  `json:"first_name"`
	LastName             string  `json:"last_name"`
	FullName             string  `json:"full_name"`
	GradeLevel           int     `json:"grade_level"`
	Source               string  `json:"source"`
	PublicGamesStudentID int64   `json:"public_games_student_id"`
	SchoolID             *string `json:"school_id"`
	SchoolName           string  `json:"school_name"`
	SchoolSubdomain      string  `json:"school_subdomain"`
	SchoolStudentID      *int    `json:"school_student_id"`
	SchoolClassName      string  `json:"school_class_name"`
	Role                 string  `json:"role"`
	ShareKey             string  `json:"share_key,omitempty"`
}

type LinkedSchoolDTO struct {
	SchoolID       string `json:"school_id"`
	SchoolName     string `json:"school_name"`
	Subdomain      string `json:"subdomain"`
	TenantParentID int    `json:"tenant_parent_id"`
}

func (h *GlobalAccountHandler) signJWT(userID, role, schoolID, tokenType string, dur time.Duration) (string, error) {
	claims := &middleware.Claims{
		UserID:    userID,
		Role:      role,
		SchoolID:  schoolID,
		TokenType: tokenType,
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(dur)),
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(h.jwtSecret))
}

func (h *GlobalAccountHandler) fetchPlayerSummary(ctx context.Context, schoolID string, studentID int64) (xp, level int) {
	xp, level = 0, 1
	if strings.TrimSpace(h.gamesAPIURL) == "" || strings.TrimSpace(h.internalServiceSecret) == "" || studentID <= 0 {
		return
	}
	url := fmt.Sprintf("%s/api/games/internal/player-summary?school_id=%s&student_id=%d", h.gamesAPIURL, schoolID, studentID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return
	}
	req.Header.Set("X-Internal-Secret", h.internalServiceSecret)
	resp, err := h.summaryClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	var out struct {
		XP    int `json:"xp"`
		Level int `json:"level"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) == nil {
		xp = out.XP
		if out.Level > 0 {
			level = out.Level
		}
	}
	return
}

func (h *GlobalAccountHandler) callGamesMerge(ctx context.Context, fromPublicID int64, toSchoolID string, toSchoolStudentID int, toStudentName, toClassName, toSchoolName string, toParentID int) (map[string]interface{}, error) {
	if strings.TrimSpace(h.gamesAPIURL) == "" || strings.TrimSpace(h.internalServiceSecret) == "" {
		return map[string]interface{}{"merged": false, "skipped": true}, nil
	}
	payload := map[string]interface{}{
		"from_school_id":  publicSchoolID,
		"from_student_id": fromPublicID,
		"to_school_id":    toSchoolID,
		"to_student_id":   toSchoolStudentID,
		"to_student_name": toStudentName,
		"to_class_name":   toClassName,
		"to_school_name":  toSchoolName,
		"to_parent_id":    toParentID,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.gamesAPIURL+"/api/games/internal/merge-player", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Secret", h.internalServiceSecret)
	resp, err := h.mergeClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("games merge request failed: %w", err)
	}
	defer resp.Body.Close()

	var result map[string]interface{}
	_ = json.NewDecoder(resp.Body).Decode(&result)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("games merge returned HTTP %d", resp.StatusCode)
		if e, ok := result["error"].(string); ok && e != "" {
			msg = e
		}
		return nil, errors.New(msg)
	}
	return result, nil
}

func (h *GlobalAccountHandler) loadUserChildren(userID string) ([]GlobalChildDTO, error) {
	rows, err := db.CentralDB.Query(`
		SELECT c.id, c.first_name, c.last_name, c.grade_level, c.source,
		       c.public_games_student_id, c.school_id, c.school_student_id,
		       COALESCE(c.school_class_name, ''), uc.role,
		       COALESCE((
		           SELECT sk.key_code FROM student_keys sk
		           WHERE sk.global_child_id = c.id
		             AND sk.target_type = 'PUBLIC_CHILD'
		             AND sk.revoked_at IS NULL
		             AND (sk.expires_at IS NULL OR sk.expires_at > NOW())
		           ORDER BY sk.created_at DESC LIMIT 1
		       ), '')
		FROM global_user_children uc
		JOIN global_children c ON c.id = uc.global_child_id
		WHERE uc.global_user_id = $1
		ORDER BY c.created_at ASC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	children := []GlobalChildDTO{}
	for rows.Next() {
		var ch GlobalChildDTO
		var schoolIDNull sql.NullString
		var schoolStudentIDNull sql.NullInt64
		if err := rows.Scan(
			&ch.ID, &ch.FirstName, &ch.LastName, &ch.GradeLevel, &ch.Source,
			&ch.PublicGamesStudentID, &schoolIDNull, &schoolStudentIDNull,
			&ch.SchoolClassName, &ch.Role, &ch.ShareKey,
		); err != nil {
			continue
		}
		ch.FullName = strings.TrimSpace(ch.FirstName + " " + ch.LastName)
		if schoolIDNull.Valid && schoolIDNull.String != "" {
			sid := schoolIDNull.String
			ch.SchoolID = &sid
			ch.SchoolName, ch.SchoolSubdomain = db.FindSchoolMetaByID(sid)
		} else {
			ch.SchoolName = publicSchoolName
			ch.SchoolSubdomain = publicSchoolID
		}
		if schoolStudentIDNull.Valid {
			stID := int(schoolStudentIDNull.Int64)
			ch.SchoolStudentID = &stID
		}
		children = append(children, ch)
	}
	return children, nil
}

func (h *GlobalAccountHandler) loadLinkedSchools(userID string) ([]LinkedSchoolDTO, error) {
	rows, err := db.CentralDB.Query(`
		SELECT school_id, tenant_parent_id
		FROM global_user_school_links
		WHERE global_user_id = $1
		ORDER BY linked_at ASC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	links := []LinkedSchoolDTO{}
	for rows.Next() {
		var l LinkedSchoolDTO
		if err := rows.Scan(&l.SchoolID, &l.TenantParentID); err != nil {
			continue
		}
		l.SchoolName, l.Subdomain = db.FindSchoolMetaByID(l.SchoolID)
		links = append(links, l)
	}
	return links, nil
}

func (h *GlobalAccountHandler) loadTenantParentStudents(schoolID string, tenantParentID int) ([]services.SchoolStudentCandidate, error) {
	tdb, err := db.TenantConnManager.GetTenantDB(schoolID)
	if err != nil {
		return nil, err
	}
	schoolName, _ := db.FindSchoolMetaByID(schoolID)
	rows, err := tdb.Query(`
		SELECT s.id, COALESCE(u.first_name, ''), COALESCE(u.last_name, ''), COALESCE(c.name, '')
		FROM student_parents sp
		JOIN students s ON s.id = sp.student_id AND s.is_deleted = false
		JOIN users u ON u.id = s.user_id AND u.is_deleted = false
		LEFT JOIN classes c ON c.id = s.class_id AND c.is_deleted = false
		WHERE sp.parent_id = $1
		ORDER BY u.first_name, u.last_name
	`, tenantParentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	students := []services.SchoolStudentCandidate{}
	for rows.Next() {
		var st services.SchoolStudentCandidate
		if err := rows.Scan(&st.SchoolStudentID, &st.FirstName, &st.LastName, &st.ClassName); err != nil {
			continue
		}
		st.SchoolID = schoolID
		st.SchoolName = schoolName
		st.FullName = strings.TrimSpace(st.FirstName + " " + st.LastName)
		students = append(students, st)
	}
	return students, nil
}

func (h *GlobalAccountHandler) computePendingSuggestions(ctx context.Context, children []GlobalChildDTO, schoolStudents []services.SchoolStudentCandidate) ([]services.SchoolStudentCandidate, []services.MergeSuggestion) {
	alreadyLinked := map[string]bool{}
	unlinked := []services.UnlinkedChildCandidate{}
	for _, ch := range children {
		if ch.Source == "SCHOOL" && ch.SchoolID != nil && ch.SchoolStudentID != nil {
			alreadyLinked[fmt.Sprintf("%s:%d", *ch.SchoolID, *ch.SchoolStudentID)] = true
		} else if ch.Source == "PUBLIC_GAMES" {
			xp, lvl := h.fetchPlayerSummary(ctx, publicSchoolID, ch.PublicGamesStudentID)
			unlinked = append(unlinked, services.UnlinkedChildCandidate{
				GlobalChildID:        ch.ID,
				PublicGamesStudentID: ch.PublicGamesStudentID,
				FirstName:            ch.FirstName,
				LastName:             ch.LastName,
				FullName:             ch.FullName,
				GradeLevel:           ch.GradeLevel,
				XP:                   xp,
				Level:                lvl,
			})
		}
	}

	unattached := []services.SchoolStudentCandidate{}
	for _, st := range schoolStudents {
		if !alreadyLinked[fmt.Sprintf("%s:%d", st.SchoolID, st.SchoolStudentID)] {
			unattached = append(unattached, st)
		}
	}

	suggestions := services.SuggestChildMerges(unattached, unlinked, 0.65)
	return unattached, suggestions
}

func (h *GlobalAccountHandler) collectAllPendingSchoolStudents(links []LinkedSchoolDTO) []services.SchoolStudentCandidate {
	var all []services.SchoolStudentCandidate
	for _, l := range links {
		if sts, err := h.loadTenantParentStudents(l.SchoolID, l.TenantParentID); err == nil {
			all = append(all, sts...)
		}
	}
	return all
}

func (h *GlobalAccountHandler) generateUniqueStudentKey() (string, error) {
	for i := 0; i < 10; i++ {
		code, err := services.GenerateStudentKey()
		if err != nil {
			return "", err
		}
		var exists bool
		if err := db.CentralDB.QueryRow(`SELECT EXISTS(SELECT 1 FROM student_keys WHERE key_code = $1)`, code).Scan(&exists); err != nil {
			return "", err
		}
		if !exists {
			return code, nil
		}
	}
	return "", errors.New("could not generate unique student key")
}

func (h *GlobalAccountHandler) requireCentralDB(c *gin.Context) bool {
	if db.CentralDB == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Central database is not available"})
		return false
	}
	return true
}

// GoogleAuth verifies a Google ID token, creates/updates a global parent user, and returns central JWTs.
func (h *GlobalAccountHandler) GoogleAuth(c *gin.Context) {
	if !h.requireCentralDB(c) {
		return
	}
	var req struct {
		IDToken string `json:"id_token" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Google ID token is required"})
		return
	}

	identity, err := services.VerifyGoogleIDToken(c.Request.Context(), req.IDToken, h.googleClientIDs)
	if err != nil {
		log.Printf("[GLOBAL AUTH] google token verification failed: %v", err)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Google hisobini tasdiqlab bo'lmadi: " + err.Error()})
		return
	}

	var u GlobalUserDTO
	err = db.CentralDB.QueryRow(`
		INSERT INTO global_users (google_sub, email, first_name, last_name, avatar_url, updated_at)
		VALUES ($1, NULLIF($2, ''), $3, $4, $5, NOW())
		ON CONFLICT (google_sub) DO UPDATE SET
			email = COALESCE(NULLIF(EXCLUDED.email, ''), global_users.email),
			first_name = COALESCE(NULLIF(EXCLUDED.first_name, ''), global_users.first_name),
			last_name = COALESCE(NULLIF(EXCLUDED.last_name, ''), global_users.last_name),
			avatar_url = COALESCE(NULLIF(EXCLUDED.avatar_url, ''), global_users.avatar_url),
			updated_at = NOW()
		RETURNING id, COALESCE(email, ''), first_name, last_name, avatar_url
	`, identity.Sub, identity.Email, identity.FirstName, identity.LastName, identity.Picture).Scan(
		&u.ID, &u.Email, &u.FirstName, &u.LastName, &u.AvatarURL,
	)
	if err != nil {
		// Fallback match by email if an existing row didn't have google_sub populated
		if identity.Email != "" {
			err = db.CentralDB.QueryRow(`
				UPDATE global_users
				SET google_sub = $1,
				    first_name = COALESCE(NULLIF($2, ''), first_name),
				    last_name = COALESCE(NULLIF($3, ''), last_name),
				    avatar_url = COALESCE(NULLIF($4, ''), avatar_url),
				    updated_at = NOW()
				WHERE LOWER(email) = $5
				RETURNING id, COALESCE(email, ''), first_name, last_name, avatar_url
			`, identity.Sub, identity.FirstName, identity.LastName, identity.Picture, strings.ToLower(identity.Email)).Scan(
				&u.ID, &u.Email, &u.FirstName, &u.LastName, &u.AvatarURL,
			)
		}
	}
	if err != nil {
		log.Printf("[GLOBAL AUTH] upsert global_users failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Foydalanuvchi hisobini yaratishda xatolik"})
		return
	}

	accessToken, err := h.signJWT(u.ID, globalParentRole, "", "access", 24*time.Hour)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Token yaratishda xatolik"})
		return
	}
	refreshToken, err := h.signJWT(u.ID, globalParentRole, "", "refresh", 365*24*time.Hour)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Refresh token yaratishda xatolik"})
		return
	}

	children, _ := h.loadUserChildren(u.ID)
	links, _ := h.loadLinkedSchools(u.ID)
	allSchoolStudents := h.collectAllPendingSchoolStudents(links)
	unattachedStudents, suggestions := h.computePendingSuggestions(c.Request.Context(), children, allSchoolStudents)

	c.JSON(http.StatusOK, gin.H{
		"token":                     accessToken,
		"refresh_token":             refreshToken,
		"user":                      u,
		"children":                  children,
		"linked_schools":            links,
		"unattached_school_students": unattachedStudents,
		"pending_merge_suggestions": suggestions,
	})
}

// RefreshGlobalToken exchanges a valid GLOBAL_PARENT refresh JWT for fresh tokens.
func (h *GlobalAccountHandler) RefreshGlobalToken(c *gin.Context) {
	if !h.requireCentralDB(c) {
		return
	}
	var req struct {
		RefreshToken string `json:"refresh_token" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Refresh token is required"})
		return
	}

	claims := &middleware.Claims{}
	tok, err := jwt.ParseWithClaims(strings.TrimSpace(req.RefreshToken), claims, func(token *jwt.Token) (interface{}, error) {
		return []byte(h.jwtSecret), nil
	}, jwt.WithValidMethods([]string{"HS256"}))
	if err != nil || !tok.Valid || claims.TokenType != "refresh" || claims.Role != globalParentRole {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or expired refresh token"})
		return
	}

	var exists bool
	if err := db.CentralDB.QueryRow(`SELECT EXISTS(SELECT 1 FROM global_users WHERE id = $1)`, claims.UserID).Scan(&exists); err != nil || !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Global user account not found"})
		return
	}

	accessToken, err := h.signJWT(claims.UserID, globalParentRole, "", "access", 24*time.Hour)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to issue access token"})
		return
	}
	refreshToken, err := h.signJWT(claims.UserID, globalParentRole, "", "refresh", 365*24*time.Hour)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to issue refresh token"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"token":         accessToken,
		"refresh_token": refreshToken,
	})
}

// GetMe returns the parent's global profile, all children, linked schools, and pending school student matches.
func (h *GlobalAccountHandler) GetMe(c *gin.Context) {
	if !h.requireCentralDB(c) {
		return
	}
	userID := c.GetString("userID")
	var u GlobalUserDTO
	err := db.CentralDB.QueryRow(`
		SELECT id, COALESCE(email, ''), first_name, last_name, avatar_url
		FROM global_users WHERE id = $1
	`, userID).Scan(&u.ID, &u.Email, &u.FirstName, &u.LastName, &u.AvatarURL)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Foydalanuvchi topilmadi"})
		return
	}

	children, _ := h.loadUserChildren(userID)
	links, _ := h.loadLinkedSchools(userID)
	allSchoolStudents := h.collectAllPendingSchoolStudents(links)
	unattachedStudents, suggestions := h.computePendingSuggestions(c.Request.Context(), children, allSchoolStudents)

	c.JSON(http.StatusOK, gin.H{
		"user":                       u,
		"children":                   children,
		"linked_schools":             links,
		"unattached_school_students": unattachedStudents,
		"pending_merge_suggestions":  suggestions,
	})
}

// CreateChild creates a new games-only child profile and issues a shareable key for adding a 2nd parent.
func (h *GlobalAccountHandler) CreateChild(c *gin.Context) {
	if !h.requireCentralDB(c) {
		return
	}
	userID := c.GetString("userID")
	var req struct {
		FirstName  string `json:"first_name" binding:"required"`
		LastName   string `json:"last_name"`
		GradeLevel int    `json:"grade_level"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Farzand ismini kiriting"})
		return
	}
	firstName := strings.TrimSpace(req.FirstName)
	lastName := strings.TrimSpace(req.LastName)
	if firstName == "" || len([]rune(firstName)) > 60 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Farzand ismini to'g'ri kiriting"})
		return
	}
	grade := req.GradeLevel
	if grade < 1 || grade > 11 {
		grade = 1
	}

	tx, err := db.CentralDB.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Tranzaksiya xatosi"})
		return
	}
	defer tx.Rollback()

	var ch GlobalChildDTO
	err = tx.QueryRow(`
		INSERT INTO global_children (first_name, last_name, grade_level, source)
		VALUES ($1, $2, $3, 'PUBLIC_GAMES')
		RETURNING id, first_name, last_name, grade_level, source, public_games_student_id
	`, firstName, lastName, grade).Scan(
		&ch.ID, &ch.FirstName, &ch.LastName, &ch.GradeLevel, &ch.Source, &ch.PublicGamesStudentID,
	)
	if err != nil {
		log.Printf("[GLOBAL CHILD] insert failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Farzand profilini yaratishda xatolik"})
		return
	}

	if _, err := tx.Exec(`
		INSERT INTO global_user_children (global_user_id, global_child_id, role)
		VALUES ($1, $2, 'OWNER')
	`, userID, ch.ID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Farzandni hisobga biriktirishda xatolik"})
		return
	}

	keyCode, err := h.generateUniqueStudentKey()
	if err == nil {
		_, _ = tx.Exec(`
			INSERT INTO student_keys (key_code, target_type, global_child_id, created_by)
			VALUES ($1, 'PUBLIC_CHILD', $2, $3)
		`, keyCode, ch.ID, userID)
		ch.ShareKey = keyCode
	}

	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Saqlashda xatolik"})
		return
	}

	ch.FullName = strings.TrimSpace(ch.FirstName + " " + ch.LastName)
	ch.SchoolName = publicSchoolName
	ch.SchoolSubdomain = publicSchoolID
	ch.Role = "OWNER"

	children, _ := h.loadUserChildren(userID)
	c.JSON(http.StatusCreated, gin.H{
		"child":     ch,
		"share_key": ch.ShareKey,
		"children":  children,
	})
}

// CreateOrRotateChildShareKey revokes old share keys for a child and generates a new 24h key.
func (h *GlobalAccountHandler) CreateOrRotateChildShareKey(c *gin.Context) {
	if !h.requireCentralDB(c) {
		return
	}
	userID := c.GetString("userID")
	childID := strings.TrimSpace(c.Param("id"))

	var hasAccess bool
	if err := db.CentralDB.QueryRow(`
		SELECT EXISTS(SELECT 1 FROM global_user_children WHERE global_user_id = $1 AND global_child_id = $2)
	`, userID, childID).Scan(&hasAccess); err != nil || !hasAccess {
		c.JSON(http.StatusForbidden, gin.H{"error": "Ushbu farzand profiliga ruxsat yo'q"})
		return
	}

	keyCode, err := h.generateUniqueStudentKey()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Kalit yaratishda xatolik"})
		return
	}

	expiresAt := time.Now().Add(24 * time.Hour)
	_, _ = db.CentralDB.Exec(`
		UPDATE student_keys SET revoked_at = NOW()
		WHERE global_child_id = $1 AND target_type = 'PUBLIC_CHILD' AND revoked_at IS NULL
	`, childID)

	if _, err := db.CentralDB.Exec(`
		INSERT INTO student_keys (key_code, target_type, global_child_id, created_by, expires_at)
		VALUES ($1, 'PUBLIC_CHILD', $2, $3, $4)
	`, keyCode, childID, userID, expiresAt); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Kalitni saqlashda xatolik"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"key_code":   keyCode,
		"expires_at": expiresAt,
	})
}

// LinkByKey links either a PUBLIC_CHILD share key, a SCHOOL_STUDENT key, or a legacy 6-char parent access code.
func (h *GlobalAccountHandler) LinkByKey(c *gin.Context) {
	if !h.requireCentralDB(c) {
		return
	}
	userID := c.GetString("userID")
	limiterKey := userID + ":" + c.ClientIP()
	if secs, blocked := h.keyLimiter.checkBlocked(limiterKey); blocked {
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error":                "Juda ko'p noto'g'ri urinishlar. 15 daqiqadan so'ng qayta urinib ko'ring",
			"locked_until_seconds": secs,
		})
		return
	}

	var req struct {
		Key string `json:"key" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Kalit kodini kiriting"})
		return
	}
	normKey := services.NormalizeStudentKey(req.Key)
	if len(normKey) < 6 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Kalit kodi noto'g'ri formatda"})
		return
	}

	// 1. Check central student_keys table
	var targetType string
	var schoolIDNull sql.NullString
	var schoolStudentIDNull sql.NullInt64
	var globalChildIDNull sql.NullString
	err := db.CentralDB.QueryRow(`
		SELECT target_type, school_id, school_student_id, global_child_id
		FROM student_keys
		WHERE key_code = $1
		  AND revoked_at IS NULL
		  AND (expires_at IS NULL OR expires_at > NOW())
	`, normKey).Scan(&targetType, &schoolIDNull, &schoolStudentIDNull, &globalChildIDNull)
	if err == nil {
		h.keyLimiter.reset(limiterKey)
		if targetType == "PUBLIC_CHILD" && globalChildIDNull.Valid {
			_, _ = db.CentralDB.Exec(`
				INSERT INTO global_user_children (global_user_id, global_child_id, role)
				VALUES ($1, $2, 'LINKED_PARENT')
				ON CONFLICT DO NOTHING
			`, userID, globalChildIDNull.String)
			children, _ := h.loadUserChildren(userID)
			var added *GlobalChildDTO
			for i := range children {
				if children[i].ID == globalChildIDNull.String {
					added = &children[i]
					break
				}
			}
			c.JSON(http.StatusOK, gin.H{
				"type":     "PUBLIC_CHILD",
				"child":    added,
				"children": children,
			})
			return
		}

		if targetType == "SCHOOL_STUDENT" && schoolIDNull.Valid && schoolStudentIDNull.Valid {
			sid := schoolIDNull.String
			stID := int(schoolStudentIDNull.Int64)
			tdb, tErr := db.TenantConnManager.GetTenantDB(sid)
			if tErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Maktab bazasiga ulanib bo'lmadi"})
				return
			}
			var stFirst, stLast, className string
			if qErr := tdb.QueryRow(`
				SELECT COALESCE(u.first_name, ''), COALESCE(u.last_name, ''), COALESCE(cl.name, '')
				FROM students s
				JOIN users u ON u.id = s.user_id AND u.is_deleted = false
				LEFT JOIN classes cl ON cl.id = s.class_id AND cl.is_deleted = false
				WHERE s.id = $1 AND s.is_deleted = false
			`, stID).Scan(&stFirst, &stLast, &className); qErr != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "O'quvchi topilmadi"})
				return
			}
			schoolName, subdomain := db.FindSchoolMetaByID(sid)

			// Link primary parent if exists in school DB
			var parentID int
			_ = tdb.QueryRow(`
				SELECT sp.parent_id FROM student_parents sp
				JOIN users u ON u.id = sp.parent_id
				WHERE sp.student_id = $1 AND u.is_deleted = false
				ORDER BY sp.created_at ASC LIMIT 1
			`, stID).Scan(&parentID)
			if parentID > 0 {
				_, _ = db.CentralDB.Exec(`
					INSERT INTO global_user_school_links (global_user_id, school_id, tenant_parent_id)
					VALUES ($1, $2, $3)
					ON CONFLICT (global_user_id, school_id) DO UPDATE SET tenant_parent_id = EXCLUDED.tenant_parent_id
				`, userID, sid, parentID)
			}

			schoolStudents := []services.SchoolStudentCandidate{{
				SchoolID:        sid,
				SchoolName:      schoolName,
				SchoolStudentID: stID,
				FirstName:       stFirst,
				LastName:        stLast,
				FullName:        strings.TrimSpace(stFirst + " " + stLast),
				ClassName:       className,
			}}
			children, _ := h.loadUserChildren(userID)
			unattached, suggestions := h.computePendingSuggestions(c.Request.Context(), children, schoolStudents)

			c.JSON(http.StatusOK, gin.H{
				"type":              "SCHOOL_STUDENT",
				"school":            LinkedSchoolDTO{SchoolID: sid, SchoolName: schoolName, Subdomain: subdomain, TenantParentID: parentID},
				"school_students":   unattached,
				"merge_suggestions": suggestions,
				"children":          children,
			})
			return
		}
	}

	// 2. Fallback: check existing 6-char parent_access_codes across active schools
	if len(normKey) == 6 {
		rows, rErr := db.CentralDB.Query("SELECT id FROM schools WHERE is_deleted = false")
		if rErr == nil {
			defer rows.Close()
			for rows.Next() {
				var sid string
				if rows.Scan(&sid) != nil || sid == "" {
					continue
				}
				tdb, tErr := db.TenantConnManager.GetTenantDB(sid)
				if tErr != nil {
					continue
				}
				var codeID int
				var parentIDNull, studentIDNull sql.NullInt64
				qErr := tdb.QueryRow(`
					SELECT id, parent_id, student_id
					FROM parent_access_codes
					WHERE UPPER(TRIM(code)) = $1
					  AND is_used = false
					  AND expires_at > NOW()
					ORDER BY created_at DESC LIMIT 1
				`, normKey).Scan(&codeID, &parentIDNull, &studentIDNull)
				if qErr != nil {
					continue
				}
				parentID := 0
				if parentIDNull.Valid && parentIDNull.Int64 > 0 {
					parentID = int(parentIDNull.Int64)
				} else if studentIDNull.Valid && studentIDNull.Int64 > 0 {
					_ = tdb.QueryRow(`
						SELECT sp.parent_id FROM student_parents sp
						JOIN users u ON u.id = sp.parent_id
						WHERE sp.student_id = $1 AND u.is_deleted = false
						ORDER BY sp.created_at ASC LIMIT 1
					`, studentIDNull.Int64).Scan(&parentID)
				}
				if parentID == 0 {
					continue
				}

				_, _ = tdb.Exec(`UPDATE parent_access_codes SET is_used = true, used_at = NOW() WHERE id = $1`, codeID)
				_, _ = db.CentralDB.Exec(`
					INSERT INTO global_user_school_links (global_user_id, school_id, tenant_parent_id)
					VALUES ($1, $2, $3)
					ON CONFLICT (global_user_id, school_id) DO UPDATE SET tenant_parent_id = EXCLUDED.tenant_parent_id
				`, userID, sid, parentID)

				h.keyLimiter.reset(limiterKey)
				schoolName, subdomain := db.FindSchoolMetaByID(sid)
				schoolStudents, _ := h.loadTenantParentStudents(sid, parentID)
				children, _ := h.loadUserChildren(userID)
				unattached, suggestions := h.computePendingSuggestions(c.Request.Context(), children, schoolStudents)

				c.JSON(http.StatusOK, gin.H{
					"type":              "SCHOOL_LINKED",
					"school":            LinkedSchoolDTO{SchoolID: sid, SchoolName: schoolName, Subdomain: subdomain, TenantParentID: parentID},
					"school_students":   unattached,
					"merge_suggestions": suggestions,
					"children":          children,
				})
				return
			}
		}
	}

	h.keyLimiter.recordFailure(limiterKey)
	c.JSON(http.StatusNotFound, gin.H{"error": "Kalit topilmadi, bekor qilingan yoki muddati tugagan"})
}

// LinkSchoolByPassport verifies a parent's school passport/phone + password, links the school to their Google account,
// and returns name-similarity merge suggestions against their unlinked games-only children.
func (h *GlobalAccountHandler) LinkSchoolByPassport(c *gin.Context) {
	if !h.requireCentralDB(c) {
		return
	}
	userID := c.GetString("userID")
	var req struct {
		SchoolID   string `json:"school_id"`
		DocumentNo string `json:"document_no"`
		Phone      string `json:"phone"`
		Password   string `json:"password" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Parol va pasport/telefon kiritilishi shart"})
		return
	}

	docClean := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(req.DocumentNo), " ", ""))
	phoneClean := strings.TrimSpace(req.Phone)
	if docClean == "" && phoneClean == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Pasport seriyasi yoki telefon raqamini kiriting"})
		return
	}

	schoolID := strings.TrimSpace(req.SchoolID)
	if schoolID == "" {
		identifier := docClean
		if identifier == "" {
			identifier = phoneClean
		}
		resolvedID, err := db.FindSchoolIDByUserIdentifier(identifier)
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		schoolID = resolvedID
	}

	tdb, err := db.TenantConnManager.GetTenantDB(schoolID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Maktab bazasi topilmadi"})
		return
	}

	var tenantParentID int
	var passwordHash, roleName string
	if docClean != "" {
		err = tdb.QueryRow(`
			SELECT u.id, u.password_hash, r.name
			FROM users u
			JOIN roles r ON u.role_id = r.id
			WHERE (UPPER(REPLACE(COALESCE(u.document_no, ''), ' ', '')) = $1
			    OR UPPER(REPLACE(COALESCE(u.passport, ''), ' ', '')) = $1)
			  AND u.is_deleted = false
			LIMIT 1
		`, docClean).Scan(&tenantParentID, &passwordHash, &roleName)
	} else {
		normPhone := utils.NormalizePhone(phoneClean)
		err = tdb.QueryRow(`
			SELECT u.id, u.password_hash, r.name
			FROM users u
			JOIN roles r ON u.role_id = r.id
			WHERE u.phone = $1 AND u.is_deleted = false
			LIMIT 1
		`, normPhone).Scan(&tenantParentID, &passwordHash, &roleName)
	}
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Ushbu maktabda bunday ota-ona topilmadi"})
		return
	}
	if !strings.EqualFold(roleName, "PARENT") {
		c.JSON(http.StatusForbidden, gin.H{"error": "Faqat ota-ona hisobini ulash mumkin"})
		return
	}

	attemptID := docClean
	if attemptID == "" {
		attemptID = utils.NormalizePhone(phoneClean)
	}
	attemptKey := schoolID + ":" + attemptID
	if lockedSecs, blocked := loginAttempts.checkBlocked(attemptKey); blocked {
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error":                "Juda ko'p noto'g'ri urinishlar. Birozdan so'ng qayta urinib ko'ring",
			"locked_until_seconds": lockedSecs,
		})
		return
	}

	bcryptSemaphore <- struct{}{}
	cmpErr := bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(req.Password))
	<-bcryptSemaphore
	if cmpErr != nil {
		loginAttempts.recordFailure(attemptKey)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Parol noto'g'ri"})
		return
	}
	loginAttempts.reset(attemptKey)

	if _, err := db.CentralDB.Exec(`
		INSERT INTO global_user_school_links (global_user_id, school_id, tenant_parent_id)
		VALUES ($1, $2, $3)
		ON CONFLICT (global_user_id, school_id) DO UPDATE SET tenant_parent_id = EXCLUDED.tenant_parent_id
	`, userID, schoolID, tenantParentID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Maktabni bog'lashda xatolik"})
		return
	}

	schoolName, subdomain := db.FindSchoolMetaByID(schoolID)
	schoolStudents, _ := h.loadTenantParentStudents(schoolID, tenantParentID)
	children, _ := h.loadUserChildren(userID)
	unattached, suggestions := h.computePendingSuggestions(c.Request.Context(), children, schoolStudents)

	c.JSON(http.StatusOK, gin.H{
		"school":            LinkedSchoolDTO{SchoolID: schoolID, SchoolName: schoolName, Subdomain: subdomain, TenantParentID: tenantParentID},
		"school_students":   unattached,
		"merge_suggestions": suggestions,
		"children":          children,
	})
}

func (h *GlobalAccountHandler) verifyParentOwnsSchoolStudent(userID, schoolID string, schoolStudentID int) (tenantParentID int, firstName, lastName, className string, ok bool) {
	if err := db.CentralDB.QueryRow(`
		SELECT tenant_parent_id FROM global_user_school_links
		WHERE global_user_id = $1 AND school_id = $2
	`, userID, schoolID).Scan(&tenantParentID); err != nil || tenantParentID <= 0 {
		return 0, "", "", "", false
	}
	tdb, err := db.TenantConnManager.GetTenantDB(schoolID)
	if err != nil {
		return 0, "", "", "", false
	}
	err = tdb.QueryRow(`
		SELECT COALESCE(u.first_name, ''), COALESCE(u.last_name, ''), COALESCE(cl.name, '')
		FROM student_parents sp
		JOIN students s ON s.id = sp.student_id AND s.is_deleted = false
		JOIN users u ON u.id = s.user_id AND u.is_deleted = false
		LEFT JOIN classes cl ON cl.id = s.class_id AND cl.is_deleted = false
		WHERE sp.parent_id = $1 AND sp.student_id = $2
	`, tenantParentID, schoolStudentID).Scan(&firstName, &lastName, &className)
	if err != nil {
		return 0, "", "", "", false
	}
	return tenantParentID, firstName, lastName, className, true
}

// MergeChild merges an unlinked games-only child with an explicitly confirmed school student.
func (h *GlobalAccountHandler) MergeChild(c *gin.Context) {
	if !h.requireCentralDB(c) {
		return
	}
	userID := c.GetString("userID")
	var req struct {
		GlobalChildID   string `json:"global_child_id" binding:"required"`
		SchoolID        string `json:"school_id" binding:"required"`
		SchoolStudentID int    `json:"school_student_id" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.SchoolStudentID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Birlashtirish ma'lumotlari to'liq emas"})
		return
	}

	var publicStudentID int64
	var source string
	if err := db.CentralDB.QueryRow(`
		SELECT c.public_games_student_id, c.source
		FROM global_user_children uc
		JOIN global_children c ON c.id = uc.global_child_id
		WHERE uc.global_user_id = $1 AND c.id = $2
	`, userID, req.GlobalChildID).Scan(&publicStudentID, &source); err != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "Farzand profili topilmadi yoki ruxsat yo'q"})
		return
	}
	if source != "PUBLIC_GAMES" {
		c.JSON(http.StatusConflict, gin.H{"error": "Ushbu farzand profili allaqachon maktabga biriktirilgan"})
		return
	}

	tenantParentID, stFirst, stLast, className, ok := h.verifyParentOwnsSchoolStudent(userID, req.SchoolID, req.SchoolStudentID)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"error": "Maktab o'quvchisi sizning hisobingizga biriktirilmagan"})
		return
	}

	schoolName, _ := db.FindSchoolMetaByID(req.SchoolID)
	fullName := strings.TrimSpace(stFirst + " " + stLast)

	mergeStats, err := h.callGamesMerge(c.Request.Context(), publicStudentID, req.SchoolID, req.SchoolStudentID, fullName, className, schoolName, tenantParentID)
	if err != nil {
		log.Printf("[GLOBAL MERGE] games backend merge failed: %v", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "O'yin natijalarini birlashtirishda xatolik: " + err.Error()})
		return
	}

	snapJSON, _ := json.Marshal(mergeStats)
	tx, err := db.CentralDB.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Tranzaksiya xatosi"})
		return
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`
		UPDATE global_children
		SET source = 'SCHOOL',
		    school_id = $1,
		    school_student_id = $2,
		    school_class_name = $3,
		    first_name = COALESCE(NULLIF($4, ''), first_name),
		    last_name = COALESCE(NULLIF($5, ''), last_name),
		    updated_at = NOW()
		WHERE id = $6
	`, req.SchoolID, req.SchoolStudentID, className, stFirst, stLast, req.GlobalChildID); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "Ushbu maktab o'quvchisi boshqa profilga birlashtirilgan"})
		return
	}

	if _, err := tx.Exec(`
		INSERT INTO child_merge_history (from_global_child_id, from_public_student_id, to_school_id, to_school_student_id, merged_by_user_id, snapshot_json)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb)
		ON CONFLICT (from_global_child_id, to_school_id, to_school_student_id) DO NOTHING
	`, req.GlobalChildID, publicStudentID, req.SchoolID, req.SchoolStudentID, userID, string(snapJSON)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Birlashtirish tarixini saqlashda xatolik"})
		return
	}

	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Saqlashda xatolik"})
		return
	}

	children, _ := h.loadUserChildren(userID)
	c.JSON(http.StatusOK, gin.H{
		"merged":      true,
		"merge_stats": mergeStats,
		"children":    children,
	})
}

// AttachSchoolStudentSeparate adds a school student as a separate global_child without merging.
func (h *GlobalAccountHandler) AttachSchoolStudentSeparate(c *gin.Context) {
	if !h.requireCentralDB(c) {
		return
	}
	userID := c.GetString("userID")
	var req struct {
		SchoolID        string `json:"school_id" binding:"required"`
		SchoolStudentID int    `json:"school_student_id" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.SchoolStudentID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "O'quvchi ma'lumotlari noto'g'ri"})
		return
	}

	_, stFirst, stLast, className, ok := h.verifyParentOwnsSchoolStudent(userID, req.SchoolID, req.SchoolStudentID)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"error": "Maktab o'quvchisi sizning hisobingizga biriktirilmagan"})
		return
	}

	var childID string
	err := db.CentralDB.QueryRow(`
		INSERT INTO global_children (first_name, last_name, source, school_id, school_student_id, school_class_name)
		VALUES ($1, $2, 'SCHOOL', $3, $4, $5)
		ON CONFLICT (school_id, school_student_id) WHERE school_id IS NOT NULL AND school_student_id IS NOT NULL
		DO UPDATE SET
			first_name = EXCLUDED.first_name,
			last_name = EXCLUDED.last_name,
			school_class_name = EXCLUDED.school_class_name,
			updated_at = NOW()
		RETURNING id
	`, stFirst, stLast, req.SchoolID, req.SchoolStudentID, className).Scan(&childID)
	if err != nil {
		log.Printf("[GLOBAL ATTACH] upsert school child failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "O'quvchini qo'shishda xatolik"})
		return
	}

	_, _ = db.CentralDB.Exec(`
		INSERT INTO global_user_children (global_user_id, global_child_id, role)
		VALUES ($1, $2, 'OWNER')
		ON CONFLICT DO NOTHING
	`, userID, childID)

	children, _ := h.loadUserChildren(userID)
	c.JSON(http.StatusOK, gin.H{
		"child_id": childID,
		"children": children,
	})
}

// CreateSchoolSession mints a short-lived tenant PARENT JWT for one of the parent's linked schools.
func (h *GlobalAccountHandler) CreateSchoolSession(c *gin.Context) {
	if !h.requireCentralDB(c) {
		return
	}
	userID := c.GetString("userID")
	schoolID := strings.TrimSpace(c.Param("schoolId"))

	var tenantParentID int
	if err := db.CentralDB.QueryRow(`
		SELECT tenant_parent_id FROM global_user_school_links
		WHERE global_user_id = $1 AND school_id = $2
	`, userID, schoolID).Scan(&tenantParentID); err != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "Ushbu maktab hisobingizga ulanmagan"})
		return
	}

	tdb, err := db.TenantConnManager.GetTenantDB(schoolID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Maktab bazasiga ulanib bo'lmadi"})
		return
	}
	var firstName, lastName string
	var passportNull, phoneNull sql.NullString
	if err := tdb.QueryRow(`
		SELECT COALESCE(first_name, ''), COALESCE(last_name, ''), passport, phone
		FROM users WHERE id = $1 AND is_deleted = false
	`, tenantParentID).Scan(&firstName, &lastName, &passportNull, &phoneNull); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Maktab bazasida ota-ona topilmadi"})
		return
	}

	token, err := h.signJWT(strconv.Itoa(tenantParentID), "PARENT", schoolID, "access", 24*time.Hour)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Token yaratishda xatolik"})
		return
	}
	refreshToken, err := h.signJWT(strconv.Itoa(tenantParentID), "PARENT", schoolID, "refresh", 365*24*time.Hour)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Refresh token yaratishda xatolik"})
		return
	}

	schoolName, subdomain := db.FindSchoolMetaByID(schoolID)
	c.JSON(http.StatusOK, gin.H{
		"token":         token,
		"refresh_token": refreshToken,
		"user": gin.H{
			"id":               tenantParentID,
			"first_name":       firstName,
			"last_name":        lastName,
			"role":             "PARENT",
			"school_id":        schoolID,
			"school_name":      schoolName,
			"school_subdomain": subdomain,
			"passport":         passportNull.String,
			"phone":            phoneNull.String,
		},
	})
}

// CreateGamesSession mints a games-ready JWT for either a PUBLIC_GAMES child or a SCHOOL-linked child.
func (h *GlobalAccountHandler) CreateGamesSession(c *gin.Context) {
	if !h.requireCentralDB(c) {
		return
	}
	userID := c.GetString("userID")
	var req struct {
		GlobalChildID string `json:"global_child_id" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "global_child_id is required"})
		return
	}

	children, err := h.loadUserChildren(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Farzandlarni yuklashda xatolik"})
		return
	}
	var target *GlobalChildDTO
	for i := range children {
		if children[i].ID == req.GlobalChildID {
			target = &children[i]
			break
		}
	}
	if target == nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "Farzand profiliga ruxsat yo'q"})
		return
	}

	if target.Source == "SCHOOL" && target.SchoolID != nil && target.SchoolStudentID != nil {
		var tenantParentID int
		if err := db.CentralDB.QueryRow(`
			SELECT tenant_parent_id FROM global_user_school_links
			WHERE global_user_id = $1 AND school_id = $2
		`, userID, *target.SchoolID).Scan(&tenantParentID); err == nil && tenantParentID > 0 {
			token, tErr := h.signJWT(strconv.Itoa(tenantParentID), "PARENT", *target.SchoolID, "access", 24*time.Hour)
			if tErr == nil {
				c.JSON(http.StatusOK, gin.H{
					"token":      token,
					"school_id":  *target.SchoolID,
					"student_id": *target.SchoolStudentID,
					"role":       "PARENT",
					"child":      target,
				})
				return
			}
		}
	}

	token, err := h.signJWT(strconv.FormatInt(target.PublicGamesStudentID, 10), publicGamesRole, publicSchoolID, "access", 30*24*time.Hour)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "O'yin tokenini yaratishda xatolik"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"token":      token,
		"school_id":  publicSchoolID,
		"student_id": target.PublicGamesStudentID,
		"role":       publicGamesRole,
		"child":      target,
	})
}

// GetOrCreateSchoolStudentKey returns an existing active student key or auto-creates one (Teacher/Admin).
func (h *GlobalAccountHandler) GetOrCreateSchoolStudentKey(c *gin.Context) {
	if !h.requireCentralDB(c) {
		return
	}
	studentID, err := strconv.Atoi(c.Param("id"))
	if err != nil || studentID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid student ID"})
		return
	}
	schoolID := c.GetString("currentSchoolID")
	if schoolID == "" {
		schoolID = c.GetString("schoolID")
	}

	var keyCode string
	qErr := db.CentralDB.QueryRow(`
		SELECT key_code FROM student_keys
		WHERE school_id = $1 AND school_student_id = $2
		  AND target_type = 'SCHOOL_STUDENT'
		  AND revoked_at IS NULL
		  AND (expires_at IS NULL OR expires_at > NOW())
		ORDER BY created_at DESC LIMIT 1
	`, schoolID, studentID).Scan(&keyCode)
	if qErr == nil && keyCode != "" {
		c.JSON(http.StatusOK, gin.H{"student_id": studentID, "school_id": schoolID, "key_code": keyCode})
		return
	}

	newKey, err := h.generateUniqueStudentKey()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Kalit yaratishda xatolik"})
		return
	}
	if _, err := db.CentralDB.Exec(`
		INSERT INTO student_keys (key_code, target_type, school_id, school_student_id, created_by)
		VALUES ($1, 'SCHOOL_STUDENT', $2, $3, $4)
	`, newKey, schoolID, studentID, c.GetString("userID")); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Kalitni saqlashda xatolik"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"student_id": studentID, "school_id": schoolID, "key_code": newKey})
}

// RotateSchoolStudentKey revokes any existing active student key and generates a new one.
func (h *GlobalAccountHandler) RotateSchoolStudentKey(c *gin.Context) {
	if !h.requireCentralDB(c) {
		return
	}
	studentID, err := strconv.Atoi(c.Param("id"))
	if err != nil || studentID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid student ID"})
		return
	}
	schoolID := c.GetString("currentSchoolID")
	if schoolID == "" {
		schoolID = c.GetString("schoolID")
	}

	_, _ = db.CentralDB.Exec(`
		UPDATE student_keys SET revoked_at = NOW()
		WHERE school_id = $1 AND school_student_id = $2
		  AND target_type = 'SCHOOL_STUDENT' AND revoked_at IS NULL
	`, schoolID, studentID)

	newKey, err := h.generateUniqueStudentKey()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Kalit yaratishda xatolik"})
		return
	}
	if _, err := db.CentralDB.Exec(`
		INSERT INTO student_keys (key_code, target_type, school_id, school_student_id, created_by)
		VALUES ($1, 'SCHOOL_STUDENT', $2, $3, $4)
	`, newKey, schoolID, studentID, c.GetString("userID")); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Kalitni saqlashda xatolik"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"student_id": studentID, "school_id": schoolID, "key_code": newKey})
}
