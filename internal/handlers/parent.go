package handlers

import (
	"crypto/rand"
	"database/sql"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/farzandim/backend/internal/audit"
	"github.com/farzandim/backend/internal/services"
	"github.com/farzandim/backend/internal/utils"
	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"golang.org/x/crypto/bcrypt"
)

type ParentHandler struct{}

func NewParentHandler() *ParentHandler {
	return &ParentHandler{}
}

type CreateParentRequest struct {
	FirstName    string  `json:"first_name" binding:"required"`
	LastName     string  `json:"last_name" binding:"required"`
	MiddleName   *string `json:"middle_name"`
	Passport     *string `json:"passport"`
	Phone        string  `json:"phone"`
	Email        *string `json:"email"`
	Password     string  `json:"password"`
	RelationType *string `json:"relation_type"`
}

// CreateAndLinkParent registers a parent user profile if not exists, and links it to a student
func (h *ParentHandler) CreateAndLinkParent(c *gin.Context) {
	studentIDStr := c.Param("id")
	studentID, err := strconv.Atoi(studentIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid student ID"})
		return
	}

	var req CreateParentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid fields", "details": err.Error()})
		return
	}

	if req.Passport == nil || strings.TrimSpace(*req.Passport) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Ota-onaning pasport seriyasi kiritilishi shart"})
		return
	}

	tenantDBVal, _ := c.Get("tenantDB")
	dbConn := tenantDBVal.(*sql.DB)

	userRoleVal, _ := c.Get("role")
	userRole := userRoleVal.(string)
	userIDVal, _ := c.Get("userID")
	userIDStr := userIDVal.(string)
	currentUserID, _ := strconv.Atoi(userIDStr)

	// 1. Get student class ID and actual students.id profile
	var actualStudentID, classID int
	err = dbConn.QueryRow("SELECT id, class_id FROM students WHERE (id = $1 OR user_id = $1) AND is_deleted = false", studentID).Scan(&actualStudentID, &classID)
	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusNotFound, gin.H{"error": "O'quvchi topilmadi yoki o'chirilgan"})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check student details", "details": err.Error()})
		}
		return
	}

	// 2. Authorization check: Admin or assigned main teacher of student's class
	if userRole != "ADMIN" {
		if userRole != "MAIN_TEACHER" && userRole != "SUBJECT_TEACHER" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: faqat admin va ushbu sinf rahbari ota-onani bog'lay oladi"})
			return
		}
		var isMain bool
		err = dbConn.QueryRow(`
			SELECT EXISTS(
				SELECT 1 FROM class_teachers 
				WHERE class_id = $1 AND teacher_id = $2 AND is_main_teacher = true AND is_deleted = false
			)
		`, classID, currentUserID).Scan(&isMain)
		if err != nil || !isMain {
			c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: siz ushbu sinf rahbari emassiz"})
			return
		}
	}

	tx, err := dbConn.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to begin transaction", "details": err.Error()})
		return
	}
	defer tx.Rollback()

	parentSvc := services.NewParentService()
	relType := "vasiy"
	if req.RelationType != nil && strings.TrimSpace(*req.RelationType) != "" {
		relType = strings.TrimSpace(*req.RelationType)
	}

	passwordlessInvite := strings.TrimSpace(req.Password) == ""
	effectivePassword := req.Password
	if passwordlessInvite {
		effectivePassword = generateAccessCode6() + generateAccessCode6()
	}

	res, err := parentSvc.CreateOrLinkParent(tx, services.ParentInput{
		FirstName:    req.FirstName,
		LastName:     req.LastName,
		MiddleName:   req.MiddleName,
		Passport:     req.Passport,
		Phone:        req.Phone,
		Email:        req.Email,
		Password:     effectivePassword,
		RelationType: relType,
		StudentID:    &actualStudentID,
	})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if res.AlreadyLinked {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Ushbu ota-ona allaqachon o'quvchiga bog'langan"})
		return
	}

	if res.IsNewUser {
		audit.LogChange(c, tx, audit.LogData{
			Action:    "CREATE",
			TableName: "users",
			RecordID:  strconv.Itoa(res.ParentID),
			NewValues: res.User,
		})
	}

	// Audit Log for link creation
	audit.LogChange(c, tx, audit.LogData{
		Action:    "CREATE",
		TableName: "student_parents",
		RecordID:  fmt.Sprintf("%d-%d", actualStudentID, res.ParentID),
		NewValues: map[string]int{
			"student_id": actualStudentID,
			"parent_id":  res.ParentID,
		},
	})

	var generatedCode *string
	var expiresAt *time.Time
	if res.IsNewUser || passwordlessInvite {
		code := generateAccessCode6()
		exp := time.Now().Add(7 * 24 * time.Hour)
		_, _ = tx.Exec(`UPDATE parent_access_codes SET is_used = true WHERE parent_id = $1 AND is_used = false`, res.ParentID)
		_, codeErr := tx.Exec(`
			INSERT INTO parent_access_codes (student_id, parent_id, parent_phone, code, is_used, expires_at)
			VALUES ($1, $2, $3, $4, false, $5)
		`, actualStudentID, res.ParentID, utils.NormalizePhone(req.Phone), code, exp)
		if codeErr == nil {
			generatedCode = &code
			expiresAt = &exp
		}
	}

	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save link transaction"})
		return
	}

	resp := gin.H{
		"message":     "Ota-ona muvaffaqiyatli bog'landi",
		"parent_id":   res.ParentID,
		"is_new_user": res.IsNewUser,
	}
	if generatedCode != nil {
		resp["access_code"] = *generatedCode
		resp["expires_at"] = expiresAt
	}
	c.JSON(http.StatusCreated, resp)
}

// ListStudentParents fetches all parents linked to a specific student
func (h *ParentHandler) ListStudentParents(c *gin.Context) {
	studentIDStr := c.Param("id")
	studentID, err := strconv.Atoi(studentIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid student ID"})
		return
	}

	tenantDBVal, _ := c.Get("tenantDB")
	dbConn := tenantDBVal.(*sql.DB)

	userRoleVal, _ := c.Get("role")
	userRole := userRoleVal.(string)
	userIDVal, _ := c.Get("userID")
	userIDStr := userIDVal.(string)
	currentUserID, _ := strconv.Atoi(userIDStr)

	// 1. Get student class ID and actual students.id profile
	var actualStudentID, classID int
	err = dbConn.QueryRow("SELECT id, class_id FROM students WHERE (id = $1 OR user_id = $1) AND is_deleted = false", studentID).Scan(&actualStudentID, &classID)
	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusNotFound, gin.H{"error": "O'quvchi topilmadi yoki o'chirilgan"})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to query student info", "details": err.Error()})
		}
		return
	}

	// 2. Authorization check: Admin or assigned main teacher of student's class
	if userRole != "ADMIN" {
		if userRole != "MAIN_TEACHER" && userRole != "SUBJECT_TEACHER" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: faqat admin va ushbu sinf rahbari ota-onalarni ko'ra oladi"})
			return
		}
		var isMain bool
		err = dbConn.QueryRow(`
			SELECT EXISTS(
				SELECT 1 FROM class_teachers 
				WHERE class_id = $1 AND teacher_id = $2 AND is_main_teacher = true AND is_deleted = false
			)
		`, classID, currentUserID).Scan(&isMain)
		if err != nil || !isMain {
			c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: siz ushbu sinf rahbari emassiz"})
			return
		}
	}

	// 3. Retrieve parents
	query := `
		SELECT u.id, u.email, u.phone, u.first_name, u.last_name, u.middle_name, u.passport, sp.relation_type, u.created_at
		FROM student_parents sp
		JOIN users u ON sp.parent_id = u.id
		WHERE sp.student_id = $1 AND u.is_deleted = false
		ORDER BY u.first_name, u.last_name`

	rows, err := dbConn.Query(query, actualStudentID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to query linked parents", "details": err.Error()})
		return
	}
	defer rows.Close()

	type ParentResponse struct {
		ID           int       `json:"id"`
		FirstName    string    `json:"first_name"`
		LastName     string    `json:"last_name"`
		MiddleName   *string   `json:"middle_name,omitempty"`
		Phone        string    `json:"phone"`
		Passport     *string   `json:"passport,omitempty"`
		Email        *string   `json:"email,omitempty"`
		RelationType string    `json:"relation_type"`
		CreatedAt    time.Time `json:"created_at"`
	}

	list := []ParentResponse{}
	for rows.Next() {
		var p ParentResponse
		var phoneNull, emailNull, middleNameNull, passportNull, relNull sql.NullString
		err := rows.Scan(&p.ID, &emailNull, &phoneNull, &p.FirstName, &p.LastName, &middleNameNull, &passportNull, &relNull, &p.CreatedAt)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to scan parent record", "details": err.Error()})
			return
		}
		if phoneNull.Valid {
			p.Phone = phoneNull.String
		}
		if emailNull.Valid {
			p.Email = &emailNull.String
		}
		if middleNameNull.Valid {
			p.MiddleName = &middleNameNull.String
		}
		if passportNull.Valid {
			p.Passport = &passportNull.String
		}
		if relNull.Valid {
			p.RelationType = relNull.String
		}
		list = append(list, p)
	}

	c.JSON(http.StatusOK, list)
}

// UnlinkParent removes the connection between parent and student
func (h *ParentHandler) UnlinkParent(c *gin.Context) {
	studentIDStr := c.Param("id")
	studentID, err := strconv.Atoi(studentIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid student ID"})
		return
	}

	parentIDStr := c.Param("parent_id")
	parentID, err := strconv.Atoi(parentIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid parent ID"})
		return
	}

	tenantDBVal, _ := c.Get("tenantDB")
	dbConn := tenantDBVal.(*sql.DB)

	userRoleVal, _ := c.Get("role")
	userRole := userRoleVal.(string)
	userIDVal, _ := c.Get("userID")
	userIDStr := userIDVal.(string)
	currentUserID, _ := strconv.Atoi(userIDStr)

	// 1. Get student class ID and actual students.id profile
	var actualStudentID, classID int
	err = dbConn.QueryRow("SELECT id, class_id FROM students WHERE (id = $1 OR user_id = $1) AND is_deleted = false", studentID).Scan(&actualStudentID, &classID)
	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusNotFound, gin.H{"error": "O'quvchi topilmadi yoki o'chirilgan"})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to query student details", "details": err.Error()})
		}
		return
	}

	// 2. Authorization check: Admin or assigned main teacher of student's class
	if userRole != "ADMIN" {
		if userRole != "MAIN_TEACHER" && userRole != "SUBJECT_TEACHER" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: faqat admin va ushbu sinf rahbari ota-onani o'chira oladi"})
			return
		}
		var isMain bool
		err = dbConn.QueryRow(`
			SELECT EXISTS(
				SELECT 1 FROM class_teachers 
				WHERE class_id = $1 AND teacher_id = $2 AND is_main_teacher = true AND is_deleted = false
			)
		`, classID, currentUserID).Scan(&isMain)
		if err != nil || !isMain {
			c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: siz ushbu sinf rahbari emassiz"})
			return
		}
	}

	tx, err := dbConn.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to begin transaction", "details": err.Error()})
		return
	}
	defer tx.Rollback()

	// 3. Verify link exists before deleting
	var linkExists bool
	err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM student_parents WHERE student_id = $1 AND parent_id = $2)", actualStudentID, parentID).Scan(&linkExists)
	if err != nil || !linkExists {
		c.JSON(http.StatusNotFound, gin.H{"error": "Bog'liqlik topilmadi"})
		return
	}

	// 4. Delete the link record
	_, err = tx.Exec("DELETE FROM student_parents WHERE student_id = $1 AND parent_id = $2", actualStudentID, parentID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete student parent link", "details": err.Error()})
		return
	}

	// Audit Log
	audit.LogChange(c, tx, audit.LogData{
		Action:    "DELETE",
		TableName: "student_parents",
		RecordID:  fmt.Sprintf("%d-%d", actualStudentID, parentID),
		OldValues: map[string]int{
			"student_id": actualStudentID,
			"parent_id":  parentID,
		},
	})

	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to commit unlink action"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Ota-ona o'quvchidan muvaffaqiyatli ajratildi"})
}

// DeleteParentPermanent permanently deletes a parent user from the database and removes all associations
func (h *ParentHandler) DeleteParentPermanent(c *gin.Context) {
	parentIDStr := c.Param("parent_id")
	parentID, err := strconv.Atoi(parentIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid parent ID"})
		return
	}

	tenantDBVal, _ := c.Get("tenantDB")
	dbConn := tenantDBVal.(*sql.DB)

	userRoleVal, _ := c.Get("role")
	userRole := userRoleVal.(string)
	userIDVal, _ := c.Get("userID")
	userIDStr := userIDVal.(string)
	currentUserID, _ := strconv.Atoi(userIDStr)

	// Authorization check: Admin or Main Teacher of ALL of the parent's children's classes
	if userRole != "ADMIN" {
		if userRole != "MAIN_TEACHER" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: faqat admin yoki tegishli barcha sinflar rahbari ota-onani butunlay o'chira oladi"})
			return
		}

		// 1. Check total children linked to this parent
		var totalChildren int
		err = dbConn.QueryRow(`
			SELECT COUNT(DISTINCT sp.student_id)
			FROM student_parents sp
			JOIN students s ON sp.student_id = s.id
			WHERE sp.parent_id = $1 AND s.is_deleted = false
		`, parentID).Scan(&totalChildren)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Farzandlar bog'liqligini tekshirishda xatolik"})
			return
		}

		if totalChildren == 0 {
			c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: bu ota-onaga hech qanday o'quvchi biriktirilmagan. Faqat maktab admini bunday profilni butunlay o'chira oladi"})
			return
		}

		// 2. Find any children in classes where the current teacher is NOT the main teacher
		rows, err := dbConn.Query(`
			SELECT s.first_name, s.last_name, c.name
			FROM student_parents sp
			JOIN students s ON sp.student_id = s.id
			JOIN classes c ON s.class_id = c.id
			WHERE sp.parent_id = $1 AND s.is_deleted = false
			  AND s.class_id NOT IN (
				  SELECT ct.class_id FROM class_teachers ct
				  WHERE ct.teacher_id = $2 AND ct.is_main_teacher = true AND ct.is_deleted = false
			  )
		`, parentID, currentUserID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Sinf huquqlarini tekshirishda xatolik"})
			return
		}
		defer rows.Close()

		var unmanagedChildren []string
		for rows.Next() {
			var fName, lName, cName string
			if err := rows.Scan(&fName, &lName, &cName); err == nil {
				unmanagedChildren = append(unmanagedChildren, fmt.Sprintf("%s %s (%s)", fName, lName, cName))
			}
		}

		if len(unmanagedChildren) > 0 {
			c.JSON(http.StatusForbidden, gin.H{
				"error": fmt.Sprintf("Ushbu ota-onani butunlay o'chirib bo'lmaydi! Chunki uning siz rahbarlik qilmaydigan boshqa sinfda ham farzandi bor: %s. Ota-onani butunlay o'chirish o'rniga, 'Farzanddan ajratish' (unlink) tugmasidan foydalaning.", strings.Join(unmanagedChildren, ", ")),
			})
			return
		}
	}

	tx, err := dbConn.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to begin transaction", "details": err.Error()})
		return
	}
	defer tx.Rollback()

	// Verify user exists and has PARENT role
	var roleName string
	var firstName, lastName string
	err = tx.QueryRow(`
		SELECT r.name, u.first_name, u.last_name
		FROM users u
		JOIN roles r ON u.role_id = r.id
		WHERE u.id = $1
	`, parentID).Scan(&roleName, &firstName, &lastName)
	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusNotFound, gin.H{"error": "Ota-ona topilmadi"})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to verify parent user", "details": err.Error()})
		}
		return
	}

	if roleName != "PARENT" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Faqat PARENT roldagi foydalanuvchini ushbu amal orqali o'chirish mumkin"})
		return
	}

	// 1. Delete relations
	if _, err := tx.Exec("DELETE FROM student_parents WHERE parent_id = $1", parentID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Ota-onaning o'quvchilar bilan bog'liqligini o'chirishda xatolik", "details": err.Error()})
		return
	}
	_, _ = tx.Exec("DELETE FROM parent_access_codes WHERE parent_phone = (SELECT phone FROM users WHERE id = $1 AND phone IS NOT NULL AND phone != '')", parentID)
	_, _ = tx.Exec("DELETE FROM menu_comments WHERE parent_id = $1 OR author_id = $1", parentID)
	_, _ = tx.Exec("DELETE FROM grade_comments WHERE author_id = $1", parentID)
	_, _ = tx.Exec("DELETE FROM announcement_poll_votes WHERE user_id = $1", parentID)
	_, _ = tx.Exec("UPDATE audit_logs SET user_id = NULL WHERE user_id = $1", parentID)

	// 2. Hard delete from users
	_, err = tx.Exec("DELETE FROM users WHERE id = $1 AND role_id = (SELECT id FROM roles WHERE name = 'PARENT')", parentID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Ota-onani bazadan o'chirishda xatolik", "details": err.Error()})
		return
	}

	// Audit Log
	audit.LogChange(c, tx, audit.LogData{
		Action:    "HARD_DELETE",
		TableName: "users",
		RecordID:  strconv.Itoa(parentID),
		OldValues: map[string]interface{}{
			"id":         parentID,
			"first_name": firstName,
			"last_name":  lastName,
			"role":       "PARENT",
		},
	})

	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to commit delete transaction"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": fmt.Sprintf("Ota-ona '%s %s' bazadan butunlay o'chirildi", firstName, lastName)})
}

type BatchUnlinkItem struct {
	StudentID int `json:"student_id"`
	ParentID  int `json:"parent_id"`
}

type BatchUnlinkRequest struct {
	Items []BatchUnlinkItem `json:"items"`
}

// BatchUnlinkParents unlinks multiple student-parent connections
func (h *ParentHandler) BatchUnlinkParents(c *gin.Context) {
	var req BatchUnlinkRequest
	if err := c.ShouldBindJSON(&req); err != nil || len(req.Items) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Ajratish uchun elementlar topilmadi"})
		return
	}

	tenantDBVal, _ := c.Get("tenantDB")
	dbConn := tenantDBVal.(*sql.DB)

	userRoleVal, _ := c.Get("role")
	userRole := userRoleVal.(string)
	userIDVal, _ := c.Get("userID")
	userIDStr := userIDVal.(string)
	currentUserID, _ := strconv.Atoi(userIDStr)

	tx, err := dbConn.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to begin transaction"})
		return
	}
	defer tx.Rollback()

	successCount := 0
	for _, it := range req.Items {
		if it.StudentID <= 0 || it.ParentID <= 0 {
			continue
		}

		if userRole != "ADMIN" {
			var isMain bool
			_ = tx.QueryRow(`
				SELECT EXISTS(
					SELECT 1 FROM students s
					JOIN class_teachers ct ON s.class_id = ct.class_id
					WHERE s.id = $1 AND ct.teacher_id = $2 AND ct.is_main_teacher = true AND ct.is_deleted = false
				)
			`, it.StudentID, currentUserID).Scan(&isMain)
			if !isMain {
				continue
			}
		}

		res, err := tx.Exec("DELETE FROM student_parents WHERE student_id = $1 AND parent_id = $2", it.StudentID, it.ParentID)
		if err == nil {
			if rowsAffected, _ := res.RowsAffected(); rowsAffected > 0 {
				successCount++
			}
		}
	}

	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to commit batch unlink"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message": fmt.Sprintf("%d ta ota-ona muvaffaqiyatli ajratildi", successCount),
		"count":   successCount,
	})
}

type BatchDeleteParentsRequest struct {
	ParentIDs []int `json:"parent_ids"`
}

// BatchDeleteParentsPermanent permanently deletes multiple parents from users table
func (h *ParentHandler) BatchDeleteParentsPermanent(c *gin.Context) {
	var req BatchDeleteParentsRequest
	if err := c.ShouldBindJSON(&req); err != nil || len(req.ParentIDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "O'chirish uchun ota-onalar ID lari kiritilmadi"})
		return
	}

	tenantDBVal, _ := c.Get("tenantDB")
	dbConn := tenantDBVal.(*sql.DB)

	userRoleVal, _ := c.Get("role")
	userRole := userRoleVal.(string)
	userIDVal, _ := c.Get("userID")
	userIDStr := userIDVal.(string)
	currentUserID, _ := strconv.Atoi(userIDStr)

	tx, err := dbConn.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to begin transaction"})
		return
	}
	defer tx.Rollback()

	successCount := 0
	skippedCount := 0
	for _, pId := range req.ParentIDs {
		if pId <= 0 {
			continue
		}

		if userRole != "ADMIN" {
			var unmanagedCount int
			_ = tx.QueryRow(`
				SELECT COUNT(*)
				FROM student_parents sp
				JOIN students s ON sp.student_id = s.id
				WHERE sp.parent_id = $1 AND s.is_deleted = false
				  AND s.class_id NOT IN (
					  SELECT ct.class_id FROM class_teachers ct
					  WHERE ct.teacher_id = $2 AND ct.is_main_teacher = true AND ct.is_deleted = false
				  )
			`, pId, currentUserID).Scan(&unmanagedCount)

			var managedCount int
			_ = tx.QueryRow(`
				SELECT COUNT(*)
				FROM student_parents sp
				JOIN students s ON sp.student_id = s.id
				JOIN class_teachers ct ON s.class_id = ct.class_id
				WHERE sp.parent_id = $1 AND s.is_deleted = false
				  AND ct.teacher_id = $2 AND ct.is_main_teacher = true AND ct.is_deleted = false
			`, pId, currentUserID).Scan(&managedCount)

			if unmanagedCount > 0 || managedCount == 0 {
				skippedCount++
				continue
			}
		}

		// Delete relations
		_, _ = tx.Exec("DELETE FROM student_parents WHERE parent_id = $1", pId)
		_, _ = tx.Exec("DELETE FROM parent_access_codes WHERE parent_phone = (SELECT phone FROM users WHERE id = $1 AND phone IS NOT NULL AND phone != '')", pId)
		_, _ = tx.Exec("DELETE FROM menu_comments WHERE parent_id = $1 OR author_id = $1", pId)
		_, _ = tx.Exec("DELETE FROM grade_comments WHERE author_id = $1", pId)
		_, _ = tx.Exec("DELETE FROM announcement_poll_votes WHERE user_id = $1", pId)
		_, _ = tx.Exec("UPDATE audit_logs SET user_id = NULL WHERE user_id = $1", pId)

		// Hard delete from users
		res, dErr := tx.Exec("DELETE FROM users WHERE id = $1 AND role_id = (SELECT id FROM roles WHERE name = 'PARENT')", pId)
		if dErr == nil {
			if rowsAffected, _ := res.RowsAffected(); rowsAffected > 0 {
				successCount++
			}
		}
	}

	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to commit batch delete"})
		return
	}

	var msg string
	if skippedCount > 0 {
		msg = fmt.Sprintf("%d ta ota-ona o'chirildi. %d ta ota-ona boshqa sinflarda ham farzandi borligi sababli o'chirilmadi.", successCount, skippedCount)
	} else {
		msg = fmt.Sprintf("%d ta ota-ona bazadan butunlay o'chirildi", successCount)
	}

	c.JSON(http.StatusOK, gin.H{
		"message": msg,
		"count":   successCount,
		"skipped": skippedCount,
	})
}

// UpdateParentRequest holds editable fields for a parent user
type UpdateParentRequest struct {
	FirstName  *string `json:"first_name"`
	LastName   *string `json:"last_name"`
	MiddleName *string `json:"middle_name"`
	Passport   *string `json:"passport"`
	Phone      *string `json:"phone"`
	Password   *string `json:"password"`
}

// UpdateParent updates a parent user's profile
func (h *ParentHandler) UpdateParent(c *gin.Context) {
	parentIDStr := c.Param("parent_id")
	parentID, err := strconv.Atoi(parentIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid parent ID"})
		return
	}

	var req UpdateParentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid fields", "details": err.Error()})
		return
	}

	tenantDBVal, _ := c.Get("tenantDB")
	dbConn := tenantDBVal.(*sql.DB)

	userRoleVal, _ := c.Get("role")
	userRole := userRoleVal.(string)
	userIDVal, _ := c.Get("userID")
	userIDStr := userIDVal.(string)
	currentUserID, _ := strconv.Atoi(userIDStr)

	// Verify parent exists and has PARENT role
	var parentRoleID int
	var parentRoleName string
	err = dbConn.QueryRow(`SELECT u.id, r.name FROM users u JOIN roles r ON u.role_id = r.id WHERE u.id = $1 AND u.is_deleted = false`, parentID).Scan(&parentRoleID, &parentRoleName)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Ota-ona topilmadi"})
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Ota-ona ma'lumotlarini olishda xatolik"})
		return
	}
	if parentRoleName != "PARENT" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Foydalanuvchi PARENT emas"})
		return
	}

	// Authorization: admin, parent themselves, or main teacher of any class this parent's student is in
	if userRole != "ADMIN" && currentUserID != parentID {
		var isMain bool
		err = dbConn.QueryRow(`
			SELECT EXISTS(
				SELECT 1 FROM class_teachers ct
				JOIN students s ON ct.class_id = s.class_id AND s.is_deleted = false
				JOIN student_parents sp ON sp.student_id = s.id
				WHERE sp.parent_id = $1 AND ct.teacher_id = $2 AND ct.is_main_teacher = true AND ct.is_deleted = false
			)`, parentID, currentUserID).Scan(&isMain)
		if err != nil || !isMain {
			c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: siz ushbu o'quvchining sinf rahbari emassiz"})
			return
		}
	}

	tx, err := dbConn.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Transaction failure"})
		return
	}
	defer tx.Rollback()

	// Read old values for audit
	var oldUser struct {
		FirstName  string
		LastName   string
		MiddleName *string
		Passport   *string
		Phone      *string
		RoleID     int
	}
	var oldPhoneNull, oldMiddleNull, oldPassportNull sql.NullString
	tx.QueryRow(`SELECT first_name, last_name, middle_name, passport, phone, role_id FROM users WHERE id = $1`, parentID).
		Scan(&oldUser.FirstName, &oldUser.LastName, &oldMiddleNull, &oldPassportNull, &oldPhoneNull, &oldUser.RoleID)
	if oldMiddleNull.Valid {
		oldUser.MiddleName = &oldMiddleNull.String
	}
	if oldPassportNull.Valid {
		oldUser.Passport = &oldPassportNull.String
	}
	if oldPhoneNull.Valid {
		oldUser.Phone = &oldPhoneNull.String
	}

	// Build dynamic update
	firstName := oldUser.FirstName
	if req.FirstName != nil && *req.FirstName != "" {
		firstName = *req.FirstName
	}

	lastName := oldUser.LastName
	if req.LastName != nil && *req.LastName != "" {
		lastName = *req.LastName
	}

	middleName := oldUser.MiddleName
	if req.MiddleName != nil {
		middleName = req.MiddleName
	}

	var normalizedPassport *string
	if req.Passport != nil {
		cleanPass := strings.TrimSpace(*req.Passport)
		if cleanPass != "" && cleanPass != "-" {
			normPass := NormalizeDocumentNo(cleanPass)
			normalizedPassport = &normPass
		}
	} else {
		normalizedPassport = oldUser.Passport
	}

	phone := ""
	if oldUser.Phone != nil {
		phone = *oldUser.Phone
	}
	if req.Phone != nil && *req.Phone != "" {
		phone = utils.NormalizePhone(*req.Phone)
	}

	setClauses := []string{"first_name = $1", "last_name = $2", "middle_name = $3", "passport = $4", "document_no = $4", "phone = $5", "updated_at = NOW()"}
	args := []interface{}{firstName, lastName, middleName, normalizedPassport, phone}

	if req.Password != nil && *req.Password != "" {
		hashed, hashErr := bcrypt.GenerateFromPassword([]byte(*req.Password), bcrypt.DefaultCost)
		if hashErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Parolni shifrlashda xatolik"})
			return
		}
		setClauses = append(setClauses, fmt.Sprintf("password_hash = $%d", len(args)+1))
		args = append(args, string(hashed))
	}
	args = append(args, parentID)

	updateQuery := fmt.Sprintf("UPDATE users SET %s WHERE id = $%d", strings.Join(setClauses, ", "), len(args))
	_, err = tx.Exec(updateQuery, args...)
	if err != nil {
		if strings.Contains(err.Error(), "unique constraint") || strings.Contains(err.Error(), "users_phone_key") {
			c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("Telefon raqam '%s' allaqachon ro'yxatdan o'tgan", phone)})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Ota-ona ma'lumotlarini yangilashda xatolik", "details": err.Error()})
		}
		return
	}

	audit.LogChange(c, tx, audit.LogData{
		Action:    "UPDATE",
		TableName: "users",
		RecordID:  strconv.Itoa(parentID),
		OldValues: oldUser,
		NewValues: map[string]interface{}{"first_name": firstName, "last_name": lastName, "middle_name": middleName, "passport": normalizedPassport, "phone": phone},
	})

	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to commit update"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"id":          parentID,
		"first_name":  firstName,
		"last_name":   lastName,
		"middle_name": middleName,
		"passport":    normalizedPassport,
		"phone":       phone,
	})
}

// GetParent retrieves a parent user's profile details from the database
func (h *ParentHandler) GetParent(c *gin.Context) {
	parentIDStr := c.Param("parent_id")
	parentID, err := strconv.Atoi(parentIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid parent ID"})
		return
	}

	userRole := c.GetString("role")
	currentUserID, _ := strconv.Atoi(c.GetString("userID"))

	if userRole != "ADMIN" {
		if userRole == "PARENT" {
			if currentUserID != parentID {
				c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: siz faqat shaxsiy profilingizni ko'rishingiz mumkin"})
				return
			}
		} else if userRole == "MAIN_TEACHER" || userRole == "SUBJECT_TEACHER" {
			tenantDBVal, exists := c.Get("tenantDB")
			if !exists {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Database connection missing"})
				return
			}
			dbConnCheck := tenantDBVal.(*sql.DB)
			var isMain bool
			err = dbConnCheck.QueryRow(`
				SELECT EXISTS(
					SELECT 1 FROM class_teachers ct
					JOIN students s ON ct.class_id = s.class_id AND s.is_deleted = false
					JOIN student_parents sp ON sp.student_id = s.id
					WHERE sp.parent_id = $1 AND ct.teacher_id = $2 AND ct.is_main_teacher = true AND ct.is_deleted = false
				)`, parentID, currentUserID).Scan(&isMain)
			if err != nil || !isMain {
				c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: siz ushbu o'quvchining sinf rahbari emassiz"})
				return
			}
		} else {
			c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan"})
			return
		}
	}

	tenantDBVal, _ := c.Get("tenantDB")
	dbConn := tenantDBVal.(*sql.DB)

	var user struct {
		ID         int     `json:"id"`
		FirstName  string  `json:"first_name"`
		LastName   string  `json:"last_name"`
		MiddleName *string `json:"middle_name"`
		Passport   *string `json:"passport"`
		Phone      *string `json:"phone"`
		Email      *string `json:"email"`
		Role       string  `json:"role"`
		TelegramID *string `json:"telegram_id"`
	}

	query := `
		SELECT u.id, u.first_name, u.last_name, u.middle_name, u.passport, u.phone, u.email, r.name, u.telegram_id
		FROM users u
		JOIN roles r ON u.role_id = r.id
		WHERE u.id = $1 AND u.is_deleted = false`

	var middleName, passport, phone, email, telegramID sql.NullString
	err = dbConn.QueryRow(query, parentID).Scan(
		&user.ID, &user.FirstName, &user.LastName, &middleName, &passport, &phone, &email, &user.Role, &telegramID,
	)

	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusNotFound, gin.H{"error": "Ota-ona topilmadi"})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Database query failed", "details": err.Error()})
		}
		return
	}

	if middleName.Valid {
		user.MiddleName = &middleName.String
	}
	if passport.Valid {
		user.Passport = &passport.String
	}
	if phone.Valid {
		user.Phone = &phone.String
	}
	if email.Valid {
		user.Email = &email.String
	}
	if telegramID.Valid {
		user.TelegramID = &telegramID.String
	}

	c.JSON(http.StatusOK, user)
}

type CheckParentPassportsRequest struct {
	Passports []string `json:"passports"`
}

type ParentChildInfo struct {
	StudentID int    `json:"student_id"`
	FullName  string `json:"full_name"`
	ClassName string `json:"class_name"`
}

type ExistingParentPassportInfo struct {
	ParentID   int               `json:"parent_id"`
	FirstName  string            `json:"first_name"`
	LastName   string            `json:"last_name"`
	MiddleName string            `json:"middle_name"`
	Phone      string            `json:"phone"`
	Passport   string            `json:"passport"`
	Children   []ParentChildInfo `json:"children"`
}

// CheckParentPassports returns existing PARENT users for a list of passport numbers along with their children
func (h *ParentHandler) CheckParentPassports(c *gin.Context) {
	var req CheckParentPassportsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}

	cleanPassports := []string{}
	reg, _ := regexp.Compile("[^a-z0-9]")
	for _, p := range req.Passports {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" && trimmed != "-" && !strings.EqualFold(trimmed, "yo'q") {
			norm := reg.ReplaceAllString(strings.ToLower(trimmed), "")
			if norm != "" {
				cleanPassports = append(cleanPassports, norm)
				cleanPassports = append(cleanPassports, strings.ToLower(trimmed))
			}
		}
	}

	if len(cleanPassports) == 0 {
		c.JSON(http.StatusOK, gin.H{})
		return
	}

	tenantDBVal, _ := c.Get("tenantDB")
	dbConn := tenantDBVal.(*sql.DB)

	rows, err := dbConn.Query(`
		SELECT u.id, u.first_name, u.last_name, COALESCE(u.middle_name, ''), COALESCE(u.phone, ''), COALESCE(u.passport, '')
		FROM users u
		JOIN roles r ON u.role_id = r.id
		WHERE r.name = 'PARENT' AND u.is_deleted = false
		  AND (LOWER(TRIM(u.passport)) = ANY($1) OR REGEXP_REPLACE(LOWER(u.passport), '[^a-z0-9]', '', 'g') = ANY($1))
	`, pq.Array(cleanPassports))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check parent passports", "details": err.Error()})
		return
	}
	defer rows.Close()

	result := make(map[string]ExistingParentPassportInfo)
	for rows.Next() {
		var p ExistingParentPassportInfo
		if err := rows.Scan(&p.ParentID, &p.FirstName, &p.LastName, &p.MiddleName, &p.Phone, &p.Passport); err == nil {
			p.Children = []ParentChildInfo{}
			// Query children for this parent
			childRows, cErr := dbConn.Query(`
				SELECT s.id, u.first_name || ' ' || u.last_name as full_name, COALESCE(c.name, 'Sinfatsiz')
				FROM student_parents sp
				JOIN students s ON sp.student_id = s.id AND s.is_deleted = false
				JOIN users u ON s.user_id = u.id AND u.is_deleted = false
				LEFT JOIN classes c ON s.class_id = c.id
				WHERE sp.parent_id = $1
			`, p.ParentID)
			if cErr == nil {
				for childRows.Next() {
					var child ParentChildInfo
					if scanErr := childRows.Scan(&child.StudentID, &child.FullName, &child.ClassName); scanErr == nil {
						p.Children = append(p.Children, child)
					}
				}
				childRows.Close()
			}

			normP := reg.ReplaceAllString(strings.ToLower(p.Passport), "")
			result[normP] = p
			result[strings.ToLower(strings.TrimSpace(p.Passport))] = p
		}
	}

	c.JSON(http.StatusOK, result)
}

type ResolveParentConflictRequest struct {
	ParentID   int    `json:"parent_id" binding:"required"`
	FirstName  string `json:"first_name"`
	LastName   string `json:"last_name"`
	MiddleName string `json:"middle_name"`
	Phone      string `json:"phone"`
}

// ResolveParentConflict updates an existing parent's details in DB with Excel data
func (h *ParentHandler) ResolveParentConflict(c *gin.Context) {
	userRole := c.GetString("role")
	if userRole != "ADMIN" && userRole != "MAIN_TEACHER" && userRole != "SUBJECT_TEACHER" {
		c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: faqat admin yoki sinf rahbari ota-ona ma'lumotlarini yangilay oladi"})
		return
	}

	var req ResolveParentConflictRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}

	tenantDBVal, _ := c.Get("tenantDB")
	dbConn := tenantDBVal.(*sql.DB)

	if userRole != "ADMIN" {
		currentUserID, _ := strconv.Atoi(c.GetString("userID"))
		var isMain bool
		err := dbConn.QueryRow(`
			SELECT EXISTS(
				SELECT 1 FROM class_teachers
				WHERE teacher_id = $1 AND is_main_teacher = true AND is_deleted = false
			)
		`, currentUserID).Scan(&isMain)
		if err != nil || !isMain {
			c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: faqat sinf rahbari yoki admin ushbu amalni bajara oladi"})
			return
		}
	}

	var isParent bool
	err := dbConn.QueryRow(`
		SELECT EXISTS(
			SELECT 1 FROM users u
			JOIN roles r ON u.role_id = r.id
			WHERE u.id = $1 AND r.name = 'PARENT' AND u.is_deleted = false
		)
	`, req.ParentID).Scan(&isParent)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Foydalanuvchini tekshirishda xatolik"})
		return
	}
	if !isParent {
		c.JSON(http.StatusNotFound, gin.H{"error": "Ota-ona topilmadi"})
		return
	}

	tx, err := dbConn.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Transaction failure"})
		return
	}
	defer tx.Rollback()

	// Update parent user in DB
	_, err = tx.Exec(`
		UPDATE users 
		SET first_name = $1, last_name = $2, middle_name = $3, phone = $4, updated_at = NOW()
		WHERE id = $5 AND is_deleted = false
	`, strings.TrimSpace(req.FirstName), strings.TrimSpace(req.LastName), strings.TrimSpace(req.MiddleName), strings.TrimSpace(req.Phone), req.ParentID)

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Ota-ona ma'lumotlarini yangilashda xatolik", "details": err.Error()})
		return
	}

	audit.LogChange(c, tx, audit.LogData{
		Action:    "UPDATE",
		TableName: "users",
		RecordID:  strconv.Itoa(req.ParentID),
		NewValues: map[string]interface{}{"first_name": req.FirstName, "last_name": req.LastName, "middle_name": req.MiddleName, "phone": req.Phone},
	})

	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to commit conflict resolution"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Ota-ona ma'lumotlari muvaffaqiyatli yangilandi!"})
}

const accessCodeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

func generateAccessCode6() string {
	b := make([]byte, 6)
	max := big.NewInt(int64(len(accessCodeAlphabet)))
	for i := 0; i < 6; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			b[i] = accessCodeAlphabet[i%len(accessCodeAlphabet)]
		} else {
			b[i] = accessCodeAlphabet[n.Int64()]
		}
	}
	return string(b)
}

func (h *ParentHandler) authorizeParentAccessCodeActor(c *gin.Context, dbConn *sql.DB, parentID int) bool {
	userRoleVal, _ := c.Get("role")
	userRole, _ := userRoleVal.(string)
	if userRole == "ADMIN" {
		return true
	}
	if userRole != "MAIN_TEACHER" && userRole != "SUBJECT_TEACHER" {
		return false
	}
	userIDVal, _ := c.Get("userID")
	currentUserID, _ := strconv.Atoi(fmt.Sprintf("%v", userIDVal))
	var allowed bool
	err := dbConn.QueryRow(`
		SELECT EXISTS(
			SELECT 1
			FROM student_parents sp
			JOIN students s ON s.id = sp.student_id AND s.is_deleted = false
			JOIN class_teachers ct ON ct.class_id = s.class_id AND ct.teacher_id = $2 AND ct.is_main_teacher = true AND ct.is_deleted = false
			WHERE sp.parent_id = $1
		)
	`, parentID, currentUserID).Scan(&allowed)
	return err == nil && allowed
}

// GenerateParentAccessCode creates (or rotates) a 6-character login invite code for a parent.
func (h *ParentHandler) GenerateParentAccessCode(c *gin.Context) {
	parentID, err := strconv.Atoi(c.Param("parent_id"))
	if err != nil || parentID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri ota-ona ID"})
		return
	}
	dbConn := c.MustGet("tenantDB").(*sql.DB)

	if !h.authorizeParentAccessCodeActor(c, dbConn, parentID) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan: faqat admin yoki sinf rahbari kod yarata oladi"})
		return
	}

	var firstName, lastName string
	var phoneNull sql.NullString
	err = dbConn.QueryRow(`
		SELECT u.first_name, u.last_name, u.phone
		FROM users u
		JOIN roles r ON r.id = u.role_id
		WHERE u.id = $1 AND r.name = 'PARENT' AND u.is_deleted = false
	`, parentID).Scan(&firstName, &lastName, &phoneNull)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Ota-ona topilmadi"})
		return
	}

	var primaryStudentID sql.NullInt64
	_ = dbConn.QueryRow(`
		SELECT sp.student_id
		FROM student_parents sp
		JOIN students s ON s.id = sp.student_id AND s.is_deleted = false
		WHERE sp.parent_id = $1
		ORDER BY sp.created_at ASC LIMIT 1
	`, parentID).Scan(&primaryStudentID)

	tx, err := dbConn.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Tranzaksiya xatoligi"})
		return
	}
	defer tx.Rollback()

	_, _ = tx.Exec(`UPDATE parent_access_codes SET is_used = true WHERE parent_id = $1 AND is_used = false`, parentID)

	code := generateAccessCode6()
	expiresAt := time.Now().Add(7 * 24 * time.Hour)
	var stuArg interface{}
	if primaryStudentID.Valid {
		stuArg = primaryStudentID.Int64
	}
	_, err = tx.Exec(`
		INSERT INTO parent_access_codes (student_id, parent_id, parent_phone, code, is_used, expires_at)
		VALUES ($1, $2, $3, $4, false, $5)
	`, stuArg, parentID, phoneNull.String, code, expiresAt)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Kirish kodi yaratishda xatolik", "details": err.Error()})
		return
	}

	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Kodni saqlashda xatolik"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"parent_id":   parentID,
		"parent_name": strings.TrimSpace(firstName + " " + lastName),
		"phone":       phoneNull.String,
		"code":        code,
		"expires_at":  expiresAt,
		"active":      true,
	})
}

// GetParentAccessCode returns the current active (unused, unexpired) access code for a parent.
func (h *ParentHandler) GetParentAccessCode(c *gin.Context) {
	parentID, err := strconv.Atoi(c.Param("parent_id"))
	if err != nil || parentID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri ota-ona ID"})
		return
	}
	dbConn := c.MustGet("tenantDB").(*sql.DB)

	if !h.authorizeParentAccessCodeActor(c, dbConn, parentID) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Ruxsat berilmagan"})
		return
	}

	var code string
	var expiresAt, createdAt time.Time
	err = dbConn.QueryRow(`
		SELECT code, expires_at, created_at
		FROM parent_access_codes
		WHERE parent_id = $1 AND is_used = false AND expires_at > NOW()
		ORDER BY created_at DESC
		LIMIT 1
	`, parentID).Scan(&code, &expiresAt, &createdAt)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusOK, gin.H{
			"parent_id": parentID,
			"active":    false,
		})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Kodni olishda xatolik", "details": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"parent_id":  parentID,
		"active":     true,
		"code":       code,
		"expires_at": expiresAt,
		"created_at": createdAt,
	})
}
