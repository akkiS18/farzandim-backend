package handlers

import (
	"database/sql"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/xuri/excelize/v2"
)

func safeString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

type ReportHandler struct{}

func NewReportHandler() *ReportHandler {
	return &ReportHandler{}
}

func (h *ReportHandler) ExportSocialPassport(c *gin.Context) {
	tenantDB, exists := c.Get("tenantDB")
	if !exists {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database connection not found"})
		return
	}
	db := tenantDB.(*sql.DB)

	classIDStr := c.Query("class_id")
	if classIDStr == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "class_id is required"})
		return
	}

	classID, err := strconv.Atoi(classIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid class_id"})
		return
	}

	var className string
	err = db.QueryRow("SELECT name FROM classes WHERE id = $1 AND is_deleted = false", classID).Scan(&className)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Class not found"})
		return
	}

	// The report holds passport numbers and phones: only ADMIN and the class's main teacher may export it.
	role, _ := c.Get("role")
	if role != "ADMIN" {
		userIDVal, _ := c.Get("userID")
		userIDStr, _ := userIDVal.(string)
		currentUserID, _ := strconv.Atoi(userIDStr)
		var isMain bool
		err = db.QueryRow(`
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

	query := `
		SELECT 
			s.id AS student_id,
			u.first_name, u.last_name, u.middle_name,
			s.ina, s.address, s.birthdate, s.enrollment_date,
			pu.id AS parent_id,
			pu.first_name AS p_first, pu.last_name AS p_last, pu.middle_name AS p_middle,
			pu.passport AS p_passport, pu.phone AS p_phone,
			sp.relation_type
		FROM students s
		JOIN users u ON s.user_id = u.id
		LEFT JOIN student_parents sp ON s.id = sp.student_id
		LEFT JOIN users pu ON sp.parent_id = pu.id AND pu.is_deleted = false
		WHERE s.class_id = $1 AND s.is_deleted = false AND u.is_deleted = false
		ORDER BY u.last_name, u.first_name, s.id
	`
	rows, err := db.Query(query, classID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to query students"})
		return
	}
	defer rows.Close()

	type ParentInfo struct {
		FirstName  string
		LastName   string
		MiddleName string
		Passport   string
		Phone      string
		Relation   string
	}

	type StudentInfo struct {
		ID             int
		FirstName      string
		LastName       string
		MiddleName     string
		INA            string
		Address        string
		Birthdate      string
		EnrollmentDate string
		Parents        []ParentInfo
	}

	studentMap := make(map[int]*StudentInfo)
	var studentOrder []int

	for rows.Next() {
		var sID int
		var sFirst, sLast string
		var sMiddle, sINA, sAddress, sBirthdate, sEnrollmentDate *string
		var pID *int
		var pFirst, pLast, pMiddle, pPassport, pPhone, pRelation *string

		err := rows.Scan(
			&sID, &sFirst, &sLast, &sMiddle,
			&sINA, &sAddress, &sBirthdate, &sEnrollmentDate,
			&pID, &pFirst, &pLast, &pMiddle,
			&pPassport, &pPhone, &pRelation,
		)
		if err != nil {
			continue
		}

		if _, ok := studentMap[sID]; !ok {
			studentMap[sID] = &StudentInfo{
				ID:             sID,
				FirstName:      sFirst,
				LastName:       sLast,
				MiddleName:     safeString(sMiddle),
				INA:            safeString(sINA),
				Address:        safeString(sAddress),
				Birthdate:      safeString(sBirthdate),
				EnrollmentDate: safeString(sEnrollmentDate),
			}
			studentOrder = append(studentOrder, sID)
		}

		if pID != nil {
			studentMap[sID].Parents = append(studentMap[sID].Parents, ParentInfo{
				FirstName:  safeString(pFirst),
				LastName:   safeString(pLast),
				MiddleName: safeString(pMiddle),
				Passport:   safeString(pPassport),
				Phone:      safeString(pPhone),
				Relation:   safeString(pRelation),
			})
		}
	}

	f := excelize.NewFile()
	sheet := "Ijtimoiy pasport"
	f.SetSheetName("Sheet1", sheet)

	f.MergeCell(sheet, "A1", "O1")
	f.SetCellValue(sheet, "A1", fmt.Sprintf("%s sinf o'quvchilarining ijtimoiy pasporti", className))
	
	styleTitle, _ := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Bold: true, Size: 14},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "center"},
	})
	f.SetCellStyle(sheet, "A1", "O1", styleTitle)

	headers := []string{
		"T/r", "Sinf", "Familiyasi", "Ismi", "Sharifi", "Tug'ilgan sana",
		"Metrika / Pasport", "Yashash manzili", "Otasi F.I.Sh", "Otasi Pasport", "Otasi Tel",
		"Onasi F.I.Sh", "Onasi Pasport", "Onasi Tel", "Maktabga kirish sanasi",
	}

	for i, h := range headers {
		cell, _ := excelize.CoordinatesToCellName(i+1, 2)
		f.SetCellValue(sheet, cell, h)
	}

	styleHeader, _ := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Bold: true},
		Fill:      excelize.Fill{Type: "pattern", Color: []string{"#E0E0E0"}, Pattern: 1},
		Border:    []excelize.Border{{Type: "left", Color: "000000", Style: 1}, {Type: "top", Color: "000000", Style: 1}, {Type: "bottom", Color: "000000", Style: 1}, {Type: "right", Color: "000000", Style: 1}},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "center", WrapText: true},
	})
	f.SetCellStyle(sheet, "A2", "O2", styleHeader)

	f.SetColWidth(sheet, "A", "A", 5)
	f.SetColWidth(sheet, "B", "B", 10)
	f.SetColWidth(sheet, "C", "D", 20)
	f.SetColWidth(sheet, "E", "G", 15)
	f.SetColWidth(sheet, "H", "H", 30)
	f.SetColWidth(sheet, "I", "I", 25)
	f.SetColWidth(sheet, "J", "K", 15)
	f.SetColWidth(sheet, "L", "L", 25)
	f.SetColWidth(sheet, "M", "O", 15)

	rowIdx := 3
	styleBorder, _ := f.NewStyle(&excelize.Style{
		Border: []excelize.Border{{Type: "left", Color: "000000", Style: 1}, {Type: "top", Color: "000000", Style: 1}, {Type: "bottom", Color: "000000", Style: 1}, {Type: "right", Color: "000000", Style: 1}},
	})

	for i, sID := range studentOrder {
		student := studentMap[sID]
		f.SetCellValue(sheet, fmt.Sprintf("A%d", rowIdx), i+1)
		f.SetCellValue(sheet, fmt.Sprintf("B%d", rowIdx), className)
		f.SetCellValue(sheet, fmt.Sprintf("C%d", rowIdx), student.LastName)
		f.SetCellValue(sheet, fmt.Sprintf("D%d", rowIdx), student.FirstName)
		f.SetCellValue(sheet, fmt.Sprintf("E%d", rowIdx), student.MiddleName)
		
		bd := student.Birthdate
		if len(bd) >= 10 {
			bd = bd[:10]
		}
		f.SetCellValue(sheet, fmt.Sprintf("F%d", rowIdx), bd)
		f.SetCellValue(sheet, fmt.Sprintf("G%d", rowIdx), student.INA)
		f.SetCellValue(sheet, fmt.Sprintf("H%d", rowIdx), student.Address)

		var father, mother ParentInfo
		for _, p := range student.Parents {
			rel := strings.ToLower(p.Relation)
			if strings.Contains(rel, "ota") || strings.Contains(rel, "father") {
				father = p
			} else if strings.Contains(rel, "ona") || strings.Contains(rel, "mother") {
				mother = p
			} else {
				if father.FirstName == "" {
					father = p
				}
			}
		}
		
		fatherName := ""
		if father.FirstName != "" {
			fatherName = fmt.Sprintf("%s %s %s", father.LastName, father.FirstName, father.MiddleName)
		}
		motherName := ""
		if mother.FirstName != "" {
			motherName = fmt.Sprintf("%s %s %s", mother.LastName, mother.FirstName, mother.MiddleName)
		}

		f.SetCellValue(sheet, fmt.Sprintf("I%d", rowIdx), strings.TrimSpace(fatherName))
		f.SetCellValue(sheet, fmt.Sprintf("J%d", rowIdx), father.Passport)
		f.SetCellValue(sheet, fmt.Sprintf("K%d", rowIdx), father.Phone)
		
		f.SetCellValue(sheet, fmt.Sprintf("L%d", rowIdx), strings.TrimSpace(motherName))
		f.SetCellValue(sheet, fmt.Sprintf("M%d", rowIdx), mother.Passport)
		f.SetCellValue(sheet, fmt.Sprintf("N%d", rowIdx), mother.Phone)

		ed := student.EnrollmentDate
		if len(ed) >= 10 {
			ed = ed[:10]
		}
		f.SetCellValue(sheet, fmt.Sprintf("O%d", rowIdx), ed)

		f.SetCellStyle(sheet, fmt.Sprintf("A%d", rowIdx), fmt.Sprintf("O%d", rowIdx), styleBorder)
		rowIdx++
	}

	fileName := fmt.Sprintf("ijtimoiy_pasport_%s.xlsx", className)
	c.Header("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", fileName))

	if err := f.Write(c.Writer); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to write file"})
	}
}

func sanitizeExcelSheetName(name string, used map[string]bool) string {
	replacer := strings.NewReplacer(":", " ", "/", " ", "\\", " ", "?", "", "*", "", "[", "(", "]", ")", "'", "")
	cleaned := strings.TrimSpace(replacer.Replace(name))
	if cleaned == "" {
		cleaned = "Fan"
	}
	runes := []rune(cleaned)
	if len(runes) > 31 {
		cleaned = string(runes[:31])
	}
	candidate := cleaned
	idx := 2
	for used[strings.ToLower(candidate)] {
		suffix := fmt.Sprintf(" %d", idx)
		maxBase := 31 - len([]rune(suffix))
		baseRunes := []rune(cleaned)
		if len(baseRunes) > maxBase {
			baseRunes = baseRunes[:maxBase]
		}
		candidate = string(baseRunes) + suffix
		idx++
	}
	used[strings.ToLower(candidate)] = true
	return candidate
}

// ExportJournalExcel generates a multi-sheet .xlsx class journal across one or more subjects.
func (h *ReportHandler) ExportJournalExcel(c *gin.Context) {
	dbConn := c.MustGet("tenantDB").(*sql.DB)
	role := c.GetString("role")
	currentUserID, _ := strconv.Atoi(c.GetString("userID"))

	classID, err := strconv.Atoi(c.Query("class_id"))
	if err != nil || classID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "class_id parametri majburiy"})
		return
	}

	endStr := strings.TrimSpace(c.Query("end_date"))
	if endStr == "" {
		endStr = time.Now().Format("2006-01-02")
	}
	startStr := strings.TrimSpace(c.Query("start_date"))
	if startStr == "" {
		if ed, err := time.Parse("2006-01-02", endStr); err == nil {
			startStr = ed.AddDate(0, 0, -29).Format("2006-01-02")
		} else {
			startStr = time.Now().AddDate(0, 0, -29).Format("2006-01-02")
		}
	}
	if _, err := time.Parse("2006-01-02", startStr); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "start_date noto'g'ri formatda (YYYY-MM-DD)"})
		return
	}
	if _, err := time.Parse("2006-01-02", endStr); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "end_date noto'g'ri formatda (YYYY-MM-DD)"})
		return
	}

	var isMainTeacher bool
	var isAssigned bool
	if role == "ADMIN" {
		isMainTeacher = true
		isAssigned = true
	} else {
		_ = dbConn.QueryRow(`
			SELECT EXISTS(SELECT 1 FROM class_teachers WHERE class_id = $1 AND teacher_id = $2 AND is_deleted = false),
			       EXISTS(SELECT 1 FROM class_teachers WHERE class_id = $1 AND teacher_id = $2 AND is_main_teacher = true AND is_deleted = false)
		`, classID, currentUserID).Scan(&isAssigned, &isMainTeacher)
		if !isAssigned {
			c.JSON(http.StatusForbidden, gin.H{"error": "Siz ushbu sinfga biriktirilmagansiz"})
			return
		}
	}

	var className string
	if err := dbConn.QueryRow(`SELECT name FROM classes WHERE id = $1 AND is_deleted = false`, classID).Scan(&className); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Sinf topilmadi"})
		return
	}

	var filterSubjectIDs []int64
	if rawSubs := strings.TrimSpace(c.Query("subject_ids")); rawSubs != "" {
		for _, part := range strings.Split(rawSubs, ",") {
			if sid, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && sid > 0 {
				filterSubjectIDs = append(filterSubjectIDs, sid)
			}
		}
	}

	type subjInfo struct {
		ID   int
		Name string
	}
	var subjects []subjInfo
	var sRows *sql.Rows
	if isMainTeacher {
		if len(filterSubjectIDs) > 0 {
			sRows, err = dbConn.Query(`SELECT id, name FROM subjects WHERE id = ANY($1) AND is_deleted = false ORDER BY name`, pq.Int64Array(filterSubjectIDs))
		} else {
			sRows, err = dbConn.Query(`
				SELECT DISTINCT s.id, s.name
				FROM subjects s
				LEFT JOIN class_teachers ct ON ct.subject_id = s.id AND ct.class_id = $1 AND ct.is_deleted = false
				LEFT JOIN class_schedules cs ON cs.subject_id = s.id AND cs.class_id = $1 AND cs.is_deleted = false
				WHERE s.is_deleted = false AND (ct.id IS NOT NULL OR cs.id IS NOT NULL)
				ORDER BY s.name
			`, classID)
		}
	} else {
		if len(filterSubjectIDs) > 0 {
			sRows, err = dbConn.Query(`
				SELECT DISTINCT s.id, s.name
				FROM subjects s
				JOIN class_teachers ct ON ct.subject_id = s.id AND ct.class_id = $1 AND ct.teacher_id = $2 AND ct.is_deleted = false
				WHERE s.is_deleted = false AND s.id = ANY($3)
				ORDER BY s.name
			`, classID, currentUserID, pq.Int64Array(filterSubjectIDs))
		} else {
			sRows, err = dbConn.Query(`
				SELECT DISTINCT s.id, s.name
				FROM subjects s
				JOIN class_teachers ct ON ct.subject_id = s.id AND ct.class_id = $1 AND ct.teacher_id = $2 AND ct.is_deleted = false
				WHERE s.is_deleted = false
				ORDER BY s.name
			`, classID, currentUserID)
		}
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Fanlarni olishda xatolik", "details": err.Error()})
		return
	}
	for sRows.Next() {
		var s subjInfo
		if sRows.Scan(&s.ID, &s.Name) == nil {
			subjects = append(subjects, s)
		}
	}
	sRows.Close()

	if len(subjects) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Eksport qilish uchun fanlar topilmadi"})
		return
	}

	type stuInfo struct {
		ID       int
		FullName string
	}
	var students []stuInfo
	stuRows, err := dbConn.Query(`
		SELECT s.id, TRIM(u.last_name || ' ' || u.first_name || COALESCE(' ' || u.middle_name, ''))
		FROM students s
		JOIN users u ON u.id = s.user_id
		WHERE s.class_id = $1 AND s.is_deleted = false AND u.is_deleted = false
		ORDER BY u.last_name ASC, u.first_name ASC
	`, classID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "O'quvchilarni olishda xatolik", "details": err.Error()})
		return
	}
	for stuRows.Next() {
		var st stuInfo
		if stuRows.Scan(&st.ID, &st.FullName) == nil {
			students = append(students, st)
		}
	}
	stuRows.Close()

	f := excelize.NewFile()
	defer f.Close()

	headerStyle, _ := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Bold: true, Size: 11, Color: "#0F172A"},
		Fill:      excelize.Fill{Type: "pattern", Color: []string{"#F1F5F9"}, Pattern: 1},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "center", WrapText: true},
		Border: []excelize.Border{
			{Type: "left", Color: "#CBD5E1", Style: 1},
			{Type: "top", Color: "#CBD5E1", Style: 1},
			{Type: "bottom", Color: "#CBD5E1", Style: 1},
			{Type: "right", Color: "#CBD5E1", Style: 1},
		},
	})
	cellStyle, _ := f.NewStyle(&excelize.Style{
		Alignment: &excelize.Alignment{Vertical: "center"},
		Border: []excelize.Border{
			{Type: "left", Color: "#E2E8F0", Style: 1},
			{Type: "top", Color: "#E2E8F0", Style: 1},
			{Type: "bottom", Color: "#E2E8F0", Style: 1},
			{Type: "right", Color: "#E2E8F0", Style: 1},
		},
	})

	usedSheets := make(map[string]bool)
	for _, subj := range subjects {
		sheetName := sanitizeExcelSheetName(subj.Name, usedSheets)
		_, _ = f.NewSheet(sheetName)

		dateSet := make(map[string]bool)
		// Map[studentID][dateStr] -> []values
		cellVals := make(map[int]map[string][]string)
		attPlus := make(map[int]int)
		attMinus := make(map[int]int)
		sumMastery := make(map[int]float64)
		cntMastery := make(map[int]int)

		gRows, err := dbConn.Query(`
			SELECT g.student_id, to_char(g.grade_date::date, 'YYYY-MM-DD'), g.grade_type, g.value, g.numeric_value
			FROM grades g
			JOIN students s ON s.id = g.student_id
			WHERE s.class_id = $1 AND g.subject_id = $2
			  AND g.is_deleted = false
			  AND g.grade_date::date BETWEEN $3::date AND $4::date
			ORDER BY g.grade_date ASC, g.id ASC
		`, classID, subj.ID, startStr, endStr)
		if err == nil {
			for gRows.Next() {
				var sid int
				var dStr, gType, val string
				var numVal sql.NullFloat64
				if gRows.Scan(&sid, &dStr, &gType, &val, &numVal) == nil {
					dateSet[dStr] = true
					if cellVals[sid] == nil {
						cellVals[sid] = make(map[string][]string)
					}
					cellVals[sid][dStr] = append(cellVals[sid][dStr], val)
					switch gType {
					case "ATTENDANCE":
						if val == "+" {
							attPlus[sid]++
						} else if val == "-" {
							attMinus[sid]++
						}
					case "MASTERY":
						if numVal.Valid {
							sumMastery[sid] += numVal.Float64
							cntMastery[sid]++
						}
					}
				}
			}
			gRows.Close()
		}

		dates := make([]string, 0, len(dateSet))
		for d := range dateSet {
			dates = append(dates, d)
		}
		sort.Strings(dates)

		// Title Banner Row 1
		f.SetCellValue(sheetName, "A1", fmt.Sprintf("%s — %s (%s dan %s gacha)", className, subj.Name, startStr, endStr))

		// Header Row 2
		f.SetCellValue(sheetName, "A2", "№")
		f.SetCellValue(sheetName, "B2", "O'quvchi F.I.Sh")
		f.SetColWidth(sheetName, "A", "A", 6)
		f.SetColWidth(sheetName, "B", "B", 32)

		colIdx := 3
		for _, dStr := range dates {
			colName, _ := excelize.ColumnNumberToName(colIdx)
			label := dStr
			if parsed, perr := time.Parse("2006-01-02", dStr); perr == nil {
				label = parsed.Format("02.01")
			}
			f.SetCellValue(sheetName, colName+"2", label)
			f.SetColWidth(sheetName, colName, colName, 8)
			colIdx++
		}
		plusCol, _ := excelize.ColumnNumberToName(colIdx)
		minusCol, _ := excelize.ColumnNumberToName(colIdx + 1)
		avgCol, _ := excelize.ColumnNumberToName(colIdx + 2)
		f.SetCellValue(sheetName, plusCol+"2", "Keldi (+)")
		f.SetCellValue(sheetName, minusCol+"2", "Kelmadi (-)")
		f.SetCellValue(sheetName, avgCol+"2", "O'rtacha")
		f.SetColWidth(sheetName, plusCol, avgCol, 12)
		f.SetCellStyle(sheetName, "A2", avgCol+"2", headerStyle)
		f.SetRowHeight(sheetName, 2, 24)

		for i, st := range students {
			r := i + 3
			f.SetCellValue(sheetName, fmt.Sprintf("A%d", r), i+1)
			f.SetCellValue(sheetName, fmt.Sprintf("B%d", r), st.FullName)
			cPos := 3
			for _, dStr := range dates {
				colName, _ := excelize.ColumnNumberToName(cPos)
				if vals := cellVals[st.ID][dStr]; len(vals) > 0 {
					f.SetCellValue(sheetName, fmt.Sprintf("%s%d", colName, r), strings.Join(vals, "/"))
				}
				cPos++
			}
			f.SetCellValue(sheetName, fmt.Sprintf("%s%d", plusCol, r), attPlus[st.ID])
			f.SetCellValue(sheetName, fmt.Sprintf("%s%d", minusCol, r), attMinus[st.ID])
			if cntMastery[st.ID] > 0 {
				avg := math.Round((sumMastery[st.ID]/float64(cntMastery[st.ID]))*10) / 10
				f.SetCellValue(sheetName, fmt.Sprintf("%s%d", avgCol, r), avg)
			} else {
				f.SetCellValue(sheetName, fmt.Sprintf("%s%d", avgCol, r), "—")
			}
			f.SetCellStyle(sheetName, fmt.Sprintf("A%d", r), fmt.Sprintf("%s%d", avgCol, r), cellStyle)
		}
	}

	_ = f.DeleteSheet("Sheet1")

	fileName := fmt.Sprintf("jurnal_%s_%s_%s.xlsx", strings.ReplaceAll(className, " ", "_"), startStr, endStr)
	c.Header("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", fileName))

	if err := f.Write(c.Writer); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Excel faylni yozishda xatolik"})
	}
}
