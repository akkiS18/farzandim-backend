package handlers

import (
	"database/sql"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/farzandim/backend/internal/analytics"
	"github.com/farzandim/backend/internal/db"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var analyticsLoc = time.FixedZone("Asia/Tashkent", 5*3600)

var validAnalyticsRoles = []struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}{
	{Code: "PARENT", Label: "Ota-onalar"},
	{Code: "STUDENT", Label: "O'quvchilar"},
	{Code: "MAIN_TEACHER", Label: "Sinf rahbarlari"},
	{Code: "SUBJECT_TEACHER", Label: "Fan o'qituvchilari"},
	{Code: "ADMIN", Label: "Adminlar"},
}

type schoolUserCounts struct {
	Total  int
	ByRole map[string]int
}

type cachedSchoolUserCount struct {
	counts    schoolUserCounts
	expiresAt time.Time
}

type AnalyticsHandler struct {
	mu             sync.RWMutex
	userCountCache map[string]cachedSchoolUserCount
}

func NewAnalyticsHandler() *AnalyticsHandler {
	return &AnalyticsHandler{
		userCountCache: make(map[string]cachedSchoolUserCount),
	}
}

type analyticsFilters struct {
	StartDate string
	EndDate   string
	StartTime time.Time
	EndTime   time.Time
	SchoolID  string
	Role      string
	ClassID   int
	StudentID int
	Feature   string
}

func isAllowedRole(r string) bool {
	for _, vr := range validAnalyticsRoles {
		if vr.Code == r {
			return true
		}
	}
	return false
}

func parseAnalyticsFilters(c *gin.Context, requireSchool bool) (*analyticsFilters, bool) {
	nowLocal := time.Now().In(analyticsLoc)
	todayStr := nowLocal.Format("2006-01-02")
	defaultStartStr := nowLocal.AddDate(0, 0, -29).Format("2006-01-02")

	startStr := strings.TrimSpace(c.Query("start_date"))
	endStr := strings.TrimSpace(c.Query("end_date"))
	if startStr == "" {
		startStr = defaultStartStr
	}
	if endStr == "" {
		endStr = todayStr
	}

	startT, err := time.Parse("2006-01-02", startStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri start_date formati (YYYY-MM-DD kutilmoqda)"})
		return nil, false
	}
	endT, err := time.Parse("2006-01-02", endStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri end_date formati (YYYY-MM-DD kutilmoqda)"})
		return nil, false
	}
	if startT.After(endT) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "start_date end_date'dan katta bo'lishi mumkin emas"})
		return nil, false
	}
	if endT.Sub(startT) > 366*24*time.Hour {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Sana oralig'i 366 kundan oshmasligi kerak"})
		return nil, false
	}

	schoolID := strings.TrimSpace(c.Query("school_id"))
	if requireSchool && schoolID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "school_id majburiy"})
		return nil, false
	}
	if schoolID != "" {
		if _, err := uuid.Parse(schoolID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri school_id UUID formati"})
			return nil, false
		}
	}

	role := strings.ToUpper(strings.TrimSpace(c.Query("role")))
	if role != "" && !isAllowedRole(role) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri role filtri"})
		return nil, false
	}

	var classID int
	if raw := strings.TrimSpace(c.Query("class_id")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri class_id"})
			return nil, false
		}
		classID = v
	}

	var studentID int
	if raw := strings.TrimSpace(c.Query("student_id")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri student_id"})
			return nil, false
		}
		studentID = v
	}

	feature := strings.ToUpper(strings.TrimSpace(c.Query("feature")))
	if feature != "" && !analytics.IsValidFeature(feature) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri feature filtri"})
		return nil, false
	}

	return &analyticsFilters{
		StartDate: startStr,
		EndDate:   endStr,
		StartTime: startT,
		EndTime:   endT,
		SchoolID:  schoolID,
		Role:      role,
		ClassID:   classID,
		StudentID: studentID,
		Feature:   feature,
	}, true
}

type schoolMeta struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func fetchActiveSchools() ([]schoolMeta, error) {
	rows, err := db.CentralDB.Query("SELECT id::text, name FROM schools WHERE is_deleted = false ORDER BY name ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []schoolMeta
	for rows.Next() {
		var s schoolMeta
		if err := rows.Scan(&s.ID, &s.Name); err == nil {
			list = append(list, s)
		}
	}
	return list, rows.Err()
}

func (h *AnalyticsHandler) getSchoolUserCounts(schoolIDs []string) map[string]schoolUserCounts {
	out := make(map[string]schoolUserCounts, len(schoolIDs))
	now := time.Now()
	var missing []string

	h.mu.RLock()
	for _, id := range schoolIDs {
		if entry, ok := h.userCountCache[id]; ok && now.Before(entry.expiresAt) {
			out[id] = entry.counts
		} else {
			missing = append(missing, id)
		}
	}
	h.mu.RUnlock()

	if len(missing) == 0 || db.TenantConnManager == nil {
		return out
	}

	fetched := make(map[string]schoolUserCounts, len(missing))
	for _, id := range missing {
		counts := schoolUserCounts{ByRole: make(map[string]int)}
		tDB, err := db.TenantConnManager.GetTenantDB(id)
		if err == nil && tDB != nil {
			rows, qErr := tDB.Query(`
				SELECT r.name, count(*)
				FROM users u
				JOIN roles r ON r.id = u.role_id
				WHERE u.is_deleted = false
				GROUP BY r.name
			`)
			if qErr == nil {
				for rows.Next() {
					var roleName string
					var cnt int
					if sErr := rows.Scan(&roleName, &cnt); sErr == nil {
						counts.ByRole[roleName] = cnt
						counts.Total += cnt
					}
				}
				rows.Close()
			}
		}
		fetched[id] = counts
		out[id] = counts
	}

	h.mu.Lock()
	exp := time.Now().Add(5 * time.Minute)
	for id, c := range fetched {
		h.userCountCache[id] = cachedSchoolUserCount{counts: c, expiresAt: exp}
	}
	h.mu.Unlock()

	return out
}

func registeredCountForRole(c schoolUserCounts, role string) int {
	if role == "" {
		return c.Total
	}
	return c.ByRole[role]
}

// GetFilters returns schools, features, roles, and (when school_id is specified) classes & students.
func (h *AnalyticsHandler) GetFilters(c *gin.Context) {
	schools, err := fetchActiveSchools()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Maktablar ro'yxatini yuklab bo'lmadi"})
		return
	}
	if schools == nil {
		schools = []schoolMeta{}
	}

	schoolID := strings.TrimSpace(c.Query("school_id"))
	if schoolID != "" {
		if _, err := uuid.Parse(schoolID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri school_id UUID formati"})
			return
		}
	}

	var classID int
	if raw := strings.TrimSpace(c.Query("class_id")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri class_id"})
			return
		}
		classID = v
	}

	type filterClass struct {
		ID           int    `json:"id"`
		Name         string `json:"name"`
		Level        int    `json:"level"`
		StudentCount int    `json:"student_count"`
	}
	type filterStudent struct {
		ID        int    `json:"id"`
		UserID    int    `json:"user_id"`
		FullName  string `json:"full_name"`
		ClassID   int    `json:"class_id"`
		ClassName string `json:"class_name"`
	}

	classes := []filterClass{}
	students := []filterStudent{}

	if schoolID != "" && db.TenantConnManager != nil {
		tDB, err := db.TenantConnManager.GetTenantDB(schoolID)
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Maktab topilmadi"})
			return
		}

		cRows, err := tDB.Query(`
			SELECT c.id, c.name, c.level, COUNT(s.id) AS student_count
			FROM classes c
			LEFT JOIN students s ON s.class_id = c.id AND s.is_deleted = false
			WHERE c.is_deleted = false
			GROUP BY c.id, c.name, c.level
			ORDER BY c.level ASC, c.name ASC
		`)
		if err == nil {
			for cRows.Next() {
				var item filterClass
				if cRows.Scan(&item.ID, &item.Name, &item.Level, &item.StudentCount) == nil {
					classes = append(classes, item)
				}
			}
			cRows.Close()
		}

		sQuery := `
			SELECT s.id, COALESCE(s.user_id, 0),
			       TRIM(CONCAT_WS(' ', u.last_name, u.first_name, NULLIF(u.middle_name, ''))),
			       COALESCE(s.class_id, 0), COALESCE(c.name, '')
			FROM students s
			JOIN users u ON u.id = s.user_id
			LEFT JOIN classes c ON c.id = s.class_id AND c.is_deleted = false
			WHERE s.is_deleted = false AND u.is_deleted = false
		`
		var sArgs []interface{}
		if classID > 0 {
			sQuery += " AND s.class_id = $1"
			sArgs = append(sArgs, classID)
		}
		sQuery += " ORDER BY c.level ASC NULLS LAST, c.name ASC, u.last_name ASC, u.first_name ASC"

		sRows, err := tDB.Query(sQuery, sArgs...)
		if err == nil {
			for sRows.Next() {
				var item filterStudent
				if sRows.Scan(&item.ID, &item.UserID, &item.FullName, &item.ClassID, &item.ClassName) == nil {
					students = append(students, item)
				}
			}
			sRows.Close()
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"schools":  schools,
		"features": analytics.FeatureCatalog(),
		"roles":    validAnalyticsRoles,
		"classes":  classes,
		"students": students,
	})
}

func buildUserDailyWhere(f *analyticsFilters, startDate, endDate string) (string, []interface{}) {
	where := "activity_date BETWEEN $1::date AND $2::date"
	args := []interface{}{startDate, endDate}
	if f.SchoolID != "" {
		args = append(args, f.SchoolID)
		where += fmt.Sprintf(" AND school_id = $%d::uuid", len(args))
	}
	if f.Role != "" {
		args = append(args, f.Role)
		where += fmt.Sprintf(" AND user_role = $%d", len(args))
	}
	return where, args
}

func buildDailyStatsWhere(f *analyticsFilters, startDate, endDate string, includeFeature bool) (string, []interface{}) {
	where := "activity_date BETWEEN $1::date AND $2::date"
	args := []interface{}{startDate, endDate}
	if f.SchoolID != "" {
		args = append(args, f.SchoolID)
		where += fmt.Sprintf(" AND school_id = $%d::uuid", len(args))
	}
	if f.Role != "" {
		args = append(args, f.Role)
		where += fmt.Sprintf(" AND user_role = $%d", len(args))
	}
	if f.ClassID > 0 {
		args = append(args, f.ClassID)
		where += fmt.Sprintf(" AND class_id = $%d", len(args))
	}
	if f.StudentID > 0 {
		args = append(args, f.StudentID)
		where += fmt.Sprintf(" AND student_id = $%d", len(args))
	}
	if includeFeature && f.Feature != "" {
		args = append(args, f.Feature)
		where += fmt.Sprintf(" AND feature_code = $%d", len(args))
	}
	return where, args
}

// GetOverview returns KPI summary, daily trend, purpose breakdown, role breakdown, and school comparison.
func (h *AnalyticsHandler) GetOverview(c *gin.Context) {
	f, ok := parseAnalyticsFilters(c, false)
	if !ok {
		return
	}

	schools, err := fetchActiveSchools()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Maktablarni yuklab bo'lmadi"})
		return
	}

	schoolMap := make(map[string]string, len(schools))
	var targetSchoolIDs []string
	for _, s := range schools {
		schoolMap[s.ID] = s.Name
		if f.SchoolID == "" || f.SchoolID == s.ID {
			targetSchoolIDs = append(targetSchoolIDs, s.ID)
		}
	}

	userCountsMap := h.getSchoolUserCounts(targetSchoolIDs)
	totalRegistered := 0
	for _, id := range targetSchoolIDs {
		totalRegistered += registeredCountForRole(userCountsMap[id], f.Role)
	}

	nowLocal := time.Now().In(analyticsLoc)
	todayStr := nowLocal.Format("2006-01-02")
	wauStartStr := nowLocal.AddDate(0, 0, -6).Format("2006-01-02")

	var activeUsers, totalVisits, totalRequests int
	var dauToday, wau7d int

	type trendPoint struct {
		Date        string `json:"date"`
		ActiveUsers int    `json:"active_users"`
		Visits      int    `json:"visits"`
		Requests    int    `json:"requests"`
	}
	trendByDate := make(map[string]trendPoint)

	type rolePoint struct {
		Role        string `json:"role"`
		Label       string `json:"label"`
		ActiveUsers int    `json:"active_users"`
		Visits      int    `json:"visits"`
		Requests    int    `json:"requests"`
	}
	roleMap := make(map[string]rolePoint)

	type schoolAgg struct {
		ActiveUsers int
		Visits      int
		Requests    int
		LastSeen    *time.Time
	}
	schoolAggMap := make(map[string]schoolAgg)

	simpleMode := f.ClassID == 0 && f.StudentID == 0 && f.Feature == ""

	if simpleMode {
		where, args := buildUserDailyWhere(f, f.StartDate, f.EndDate)
		_ = db.CentralDB.QueryRow(`
			SELECT COUNT(DISTINCT (school_id::text || ':' || user_id::text)),
			       COALESCE(SUM(session_count), 0),
			       COALESCE(SUM(request_count), 0)
			FROM usage_user_daily
			WHERE `+where, args...,
		).Scan(&activeUsers, &totalVisits, &totalRequests)

		dauWhere, dauArgs := buildUserDailyWhere(f, todayStr, todayStr)
		_ = db.CentralDB.QueryRow(`
			SELECT COUNT(DISTINCT (school_id::text || ':' || user_id::text))
			FROM usage_user_daily
			WHERE `+dauWhere, dauArgs...,
		).Scan(&dauToday)

		wauWhere, wauArgs := buildUserDailyWhere(f, wauStartStr, todayStr)
		_ = db.CentralDB.QueryRow(`
			SELECT COUNT(DISTINCT (school_id::text || ':' || user_id::text))
			FROM usage_user_daily
			WHERE `+wauWhere, wauArgs...,
		).Scan(&wau7d)

		tRows, tErr := db.CentralDB.Query(`
			SELECT to_char(activity_date, 'YYYY-MM-DD'),
			       COUNT(DISTINCT (school_id::text || ':' || user_id::text)),
			       COALESCE(SUM(session_count), 0),
			       COALESCE(SUM(request_count), 0)
			FROM usage_user_daily
			WHERE `+where+`
			GROUP BY activity_date
			ORDER BY activity_date ASC
		`, args...)
		if tErr == nil {
			for tRows.Next() {
				var tp trendPoint
				if tRows.Scan(&tp.Date, &tp.ActiveUsers, &tp.Visits, &tp.Requests) == nil {
					trendByDate[tp.Date] = tp
				}
			}
			tRows.Close()
		}

		rRows, rErr := db.CentralDB.Query(`
			SELECT user_role,
			       COUNT(DISTINCT (school_id::text || ':' || user_id::text)),
			       COALESCE(SUM(session_count), 0),
			       COALESCE(SUM(request_count), 0)
			FROM usage_user_daily
			WHERE `+where+`
			GROUP BY user_role
		`, args...)
		if rErr == nil {
			for rRows.Next() {
				var rp rolePoint
				if rRows.Scan(&rp.Role, &rp.ActiveUsers, &rp.Visits, &rp.Requests) == nil {
					roleMap[rp.Role] = rp
				}
			}
			rRows.Close()
		}

		sRows, sErr := db.CentralDB.Query(`
			SELECT school_id::text,
			       COUNT(DISTINCT user_id),
			       COALESCE(SUM(session_count), 0),
			       COALESCE(SUM(request_count), 0),
			       MAX(last_seen_at)
			FROM usage_user_daily
			WHERE `+where+`
			GROUP BY school_id
		`, args...)
		if sErr == nil {
			for sRows.Next() {
				var sid string
				var sa schoolAgg
				var lastT sql.NullTime
				if sRows.Scan(&sid, &sa.ActiveUsers, &sa.Visits, &sa.Requests, &lastT) == nil {
					if lastT.Valid {
						tCopy := lastT.Time
						sa.LastSeen = &tCopy
					}
					schoolAggMap[sid] = sa
				}
			}
			sRows.Close()
		}
	} else {
		where, args := buildDailyStatsWhere(f, f.StartDate, f.EndDate, true)
		_ = db.CentralDB.QueryRow(`
			SELECT COUNT(DISTINCT (school_id::text || ':' || user_id::text)),
			       COALESCE(SUM(day_visits), 0),
			       COALESCE(SUM(day_reqs), 0)
			FROM (
				SELECT school_id, activity_date, user_id,
				       MAX(visit_count) AS day_visits,
				       MAX(request_count) AS day_reqs
				FROM usage_daily_stats
				WHERE `+where+`
				GROUP BY school_id, activity_date, user_id
			) sub
		`, args...).Scan(&activeUsers, &totalVisits, &totalRequests)

		dauWhere, dauArgs := buildDailyStatsWhere(f, todayStr, todayStr, true)
		_ = db.CentralDB.QueryRow(`
			SELECT COUNT(DISTINCT (school_id::text || ':' || user_id::text))
			FROM usage_daily_stats
			WHERE `+dauWhere, dauArgs...,
		).Scan(&dauToday)

		wauWhere, wauArgs := buildDailyStatsWhere(f, wauStartStr, todayStr, true)
		_ = db.CentralDB.QueryRow(`
			SELECT COUNT(DISTINCT (school_id::text || ':' || user_id::text))
			FROM usage_daily_stats
			WHERE `+wauWhere, wauArgs...,
		).Scan(&wau7d)

		tRows, tErr := db.CentralDB.Query(`
			SELECT to_char(activity_date, 'YYYY-MM-DD'),
			       COUNT(DISTINCT (school_id::text || ':' || user_id::text)),
			       COALESCE(SUM(day_visits), 0),
			       COALESCE(SUM(day_reqs), 0)
			FROM (
				SELECT school_id, activity_date, user_id,
				       MAX(visit_count) AS day_visits,
				       MAX(request_count) AS day_reqs
				FROM usage_daily_stats
				WHERE `+where+`
				GROUP BY school_id, activity_date, user_id
			) sub
			GROUP BY activity_date
			ORDER BY activity_date ASC
		`, args...)
		if tErr == nil {
			for tRows.Next() {
				var tp trendPoint
				if tRows.Scan(&tp.Date, &tp.ActiveUsers, &tp.Visits, &tp.Requests) == nil {
					trendByDate[tp.Date] = tp
				}
			}
			tRows.Close()
		}

		rRows, rErr := db.CentralDB.Query(`
			SELECT user_role,
			       COUNT(DISTINCT (school_id::text || ':' || user_id::text)),
			       COALESCE(SUM(day_visits), 0),
			       COALESCE(SUM(day_reqs), 0)
			FROM (
				SELECT school_id, activity_date, user_id, user_role,
				       MAX(visit_count) AS day_visits,
				       MAX(request_count) AS day_reqs
				FROM usage_daily_stats
				WHERE `+where+`
				GROUP BY school_id, activity_date, user_id, user_role
			) sub
			GROUP BY user_role
		`, args...)
		if rErr == nil {
			for rRows.Next() {
				var rp rolePoint
				if rRows.Scan(&rp.Role, &rp.ActiveUsers, &rp.Visits, &rp.Requests) == nil {
					roleMap[rp.Role] = rp
				}
			}
			rRows.Close()
		}

		sRows, sErr := db.CentralDB.Query(`
			SELECT school_id::text,
			       COUNT(DISTINCT user_id),
			       COALESCE(SUM(day_visits), 0),
			       COALESCE(SUM(day_reqs), 0),
			       MAX(last_seen)
			FROM (
				SELECT school_id, activity_date, user_id,
				       MAX(visit_count) AS day_visits,
				       MAX(request_count) AS day_reqs,
				       MAX(last_seen_at) AS last_seen
				FROM usage_daily_stats
				WHERE `+where+`
				GROUP BY school_id, activity_date, user_id
			) sub
			GROUP BY school_id
		`, args...)
		if sErr == nil {
			for sRows.Next() {
				var sid string
				var sa schoolAgg
				var lastT sql.NullTime
				if sRows.Scan(&sid, &sa.ActiveUsers, &sa.Visits, &sa.Requests, &lastT) == nil {
					if lastT.Valid {
						tCopy := lastT.Time
						sa.LastSeen = &tCopy
					}
					schoolAggMap[sid] = sa
				}
			}
			sRows.Close()
		}
	}

	// Fill continuous daily trend across the selected calendar range
	dailyTrend := []trendPoint{}
	for d := f.StartTime; !d.After(f.EndTime); d = d.AddDate(0, 0, 1) {
		ds := d.Format("2006-01-02")
		if existing, ok := trendByDate[ds]; ok {
			dailyTrend = append(dailyTrend, existing)
		} else {
			dailyTrend = append(dailyTrend, trendPoint{Date: ds})
		}
	}

	// Purpose breakdown (always deduplicated per user/day/feature across linked children)
	type featurePoint struct {
		FeatureCode string  `json:"feature_code"`
		Label       string  `json:"label"`
		UniqueUsers int     `json:"unique_users"`
		Visits      int     `json:"visits"`
		Requests    int     `json:"requests"`
		SharePct    float64 `json:"share_pct"`
	}
	fWhere, fArgs := buildDailyStatsWhere(f, f.StartDate, f.EndDate, true)
	fRows, fErr := db.CentralDB.Query(`
		SELECT feature_code,
		       COUNT(DISTINCT (school_id::text || ':' || user_id::text)),
		       COALESCE(SUM(max_visits), 0),
		       COALESCE(SUM(max_reqs), 0)
		FROM (
			SELECT school_id, activity_date, user_id, feature_code,
			       MAX(visit_count) AS max_visits,
			       MAX(request_count) AS max_reqs
			FROM usage_daily_stats
			WHERE `+fWhere+`
			GROUP BY school_id, activity_date, user_id, feature_code
		) sub
		GROUP BY feature_code
		ORDER BY 3 DESC, 4 DESC
	`, fArgs...)
	byFeature := []featurePoint{}
	totalFeatureVisits := 0
	if fErr == nil {
		for fRows.Next() {
			var fp featurePoint
			if fRows.Scan(&fp.FeatureCode, &fp.UniqueUsers, &fp.Visits, &fp.Requests) == nil {
				fp.Label = analytics.FeatureLabelUZ(fp.FeatureCode)
				totalFeatureVisits += fp.Visits
				byFeature = append(byFeature, fp)
			}
		}
		fRows.Close()
	}
	for i := range byFeature {
		if totalFeatureVisits > 0 {
			byFeature[i].SharePct = float64(int(float64(byFeature[i].Visits)*1000.0/float64(totalFeatureVisits)+0.5)) / 10.0
		}
	}

	byRole := make([]rolePoint, 0, len(validAnalyticsRoles))
	for _, vr := range validAnalyticsRoles {
		rp := roleMap[vr.Code]
		rp.Role = vr.Code
		rp.Label = vr.Label
		byRole = append(byRole, rp)
	}

	type schoolPoint struct {
		SchoolID        string     `json:"school_id"`
		SchoolName      string     `json:"school_name"`
		TotalUsers      int        `json:"total_users"`
		ActiveUsers     int        `json:"active_users"`
		AdoptionRatePct float64    `json:"adoption_rate_pct"`
		Visits          int        `json:"visits"`
		Requests        int        `json:"requests"`
		LastSeenAt      *time.Time `json:"last_seen_at"`
	}
	bySchool := make([]schoolPoint, 0, len(targetSchoolIDs))
	for _, sid := range targetSchoolIDs {
		sa := schoolAggMap[sid]
		reg := registeredCountForRole(userCountsMap[sid], f.Role)
		adopt := 0.0
		if reg > 0 {
			adopt = float64(int(float64(sa.ActiveUsers)*1000.0/float64(reg)+0.5)) / 10.0
			if adopt > 100 {
				adopt = 100
			}
		}
		bySchool = append(bySchool, schoolPoint{
			SchoolID:        sid,
			SchoolName:      schoolMap[sid],
			TotalUsers:      reg,
			ActiveUsers:     sa.ActiveUsers,
			AdoptionRatePct: adopt,
			Visits:          sa.Visits,
			Requests:        sa.Requests,
			LastSeenAt:      sa.LastSeen,
		})
	}
	sort.Slice(bySchool, func(i, j int) bool {
		if bySchool[i].Visits != bySchool[j].Visits {
			return bySchool[i].Visits > bySchool[j].Visits
		}
		return bySchool[i].SchoolName < bySchool[j].SchoolName
	})

	adoptionPct := 0.0
	if totalRegistered > 0 {
		adoptionPct = float64(int(float64(activeUsers)*1000.0/float64(totalRegistered)+0.5)) / 10.0
		if adoptionPct > 100 {
			adoptionPct = 100
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"summary": gin.H{
			"total_registered_users": totalRegistered,
			"active_users":           activeUsers,
			"adoption_rate_pct":      adoptionPct,
			"total_visits":           totalVisits,
			"total_requests":         totalRequests,
			"dau_today":              dauToday,
			"wau_7d":                 wau7d,
		},
		"daily_trend": dailyTrend,
		"by_feature":  byFeature,
		"by_role":     byRole,
		"by_school":   bySchool,
	})
}

// GetDrilldown returns paginated student, class, or user usage metrics for a single school.
func (h *AnalyticsHandler) GetDrilldown(c *gin.Context) {
	f, ok := parseAnalyticsFilters(c, true)
	if !ok {
		return
	}

	view := strings.ToLower(strings.TrimSpace(c.Query("view")))
	if view == "" {
		view = "students"
	}
	if view != "students" && view != "classes" && view != "users" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri view (students, classes, users)"})
		return
	}

	status := strings.ToLower(strings.TrimSpace(c.Query("status")))
	if status == "" {
		status = "all"
	}
	if status != "all" && status != "active" && status != "inactive" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri status (all, active, inactive)"})
		return
	}

	search := strings.ToLower(strings.TrimSpace(c.Query("search")))

	limit := 100
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			limit = v
		}
	}
	if limit > 500 {
		limit = 500
	}
	offset := 0
	if raw := strings.TrimSpace(c.Query("offset")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 0 {
			offset = v
		}
	}

	if db.TenantConnManager == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Tenant connection manager tayyor emas"})
		return
	}
	tDB, err := db.TenantConnManager.GetTenantDB(f.SchoolID)
	if err != nil || tDB == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Maktab topilmadi"})
		return
	}

	switch view {
	case "students":
		h.drilldownStudents(c, f, tDB, status, search, limit, offset)
	case "classes":
		h.drilldownClasses(c, f, tDB, status, search, limit, offset)
	case "users":
		h.drilldownUsers(c, f, tDB, status, search, limit, offset)
	}
}

func paginateSlice[T any](items []T, limit, offset int) (int, []T) {
	total := len(items)
	if offset >= total {
		return total, []T{}
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return total, items[offset:end]
}

func (h *AnalyticsHandler) drilldownStudents(c *gin.Context, f *analyticsFilters, tDB *sql.DB, status, search string, limit, offset int) {
	where, args := buildDailyStatsWhere(f, f.StartDate, f.EndDate, true)
	baseWhere := where + " AND student_id > 0"

	type studentStats struct {
		ActiveDays    int
		Visits        int
		Requests      int
		ParentVisits  int
		StudentVisits int
		LastSeen      *time.Time
		Features      []string
		TopFeature    string
	}
	statsMap := make(map[int]*studentStats)
	ensure := func(sid int) *studentStats {
		st, ok := statsMap[sid]
		if !ok {
			st = &studentStats{}
			statsMap[sid] = st
		}
		return st
	}

	// Deduplicated daily visits/requests per student and role
	rRows, err := db.CentralDB.Query(`
		SELECT student_id, user_role,
		       COALESCE(SUM(day_visits), 0),
		       COALESCE(SUM(day_reqs), 0),
		       MAX(last_seen)
		FROM (
			SELECT student_id, activity_date, user_id, user_role,
			       MAX(visit_count) AS day_visits,
			       MAX(request_count) AS day_reqs,
			       MAX(last_seen_at) AS last_seen
			FROM usage_daily_stats
			WHERE `+baseWhere+`
			GROUP BY student_id, activity_date, user_id, user_role
		) sub
		GROUP BY student_id, user_role
	`, args...)
	if err == nil {
		for rRows.Next() {
			var sid, visits, reqs int
			var roleName string
			var lastT sql.NullTime
			if rRows.Scan(&sid, &roleName, &visits, &reqs, &lastT) == nil {
				st := ensure(sid)
				st.Visits += visits
				st.Requests += reqs
				if roleName == "PARENT" {
					st.ParentVisits += visits
				} else if roleName == "STUDENT" {
					st.StudentVisits += visits
				}
				if lastT.Valid {
					if st.LastSeen == nil || lastT.Time.After(*st.LastSeen) {
						tc := lastT.Time
						st.LastSeen = &tc
					}
				}
			}
		}
		rRows.Close()
	}

	// Exact distinct active days per student
	dRows, err := db.CentralDB.Query(`
		SELECT student_id, COUNT(DISTINCT activity_date)
		FROM usage_daily_stats
		WHERE `+baseWhere+`
		GROUP BY student_id
	`, args...)
	if err == nil {
		for dRows.Next() {
			var sid, days int
			if dRows.Scan(&sid, &days) == nil {
				ensure(sid).ActiveDays = days
			}
		}
		dRows.Close()
	}

	// Features used per student (ordered by visits DESC)
	fRows, err := db.CentralDB.Query(`
		SELECT student_id, feature_code, COALESCE(SUM(visit_count), 0) AS v, COALESCE(SUM(request_count), 0) AS r
		FROM usage_daily_stats
		WHERE `+baseWhere+`
		GROUP BY student_id, feature_code
		ORDER BY student_id ASC, v DESC, r DESC
	`, args...)
	if err == nil {
		for fRows.Next() {
			var sid, v, r int
			var feat string
			if fRows.Scan(&sid, &feat, &v, &r) == nil {
				st := ensure(sid)
				if st.TopFeature == "" {
					st.TopFeature = feat
				}
				st.Features = append(st.Features, analytics.FeatureLabelUZ(feat))
			}
		}
		fRows.Close()
	}

	sQuery := `
		SELECT s.id, COALESCE(s.user_id, 0),
		       TRIM(CONCAT_WS(' ', u.last_name, u.first_name, NULLIF(u.middle_name, ''))),
		       COALESCE(s.class_id, 0), COALESCE(c.name, ''), COALESCE(c.level, 0)
		FROM students s
		JOIN users u ON u.id = s.user_id
		LEFT JOIN classes c ON c.id = s.class_id AND c.is_deleted = false
		WHERE s.is_deleted = false AND u.is_deleted = false
	`
	var sArgs []interface{}
	if f.ClassID > 0 {
		sArgs = append(sArgs, f.ClassID)
		sQuery += fmt.Sprintf(" AND s.class_id = $%d", len(sArgs))
	}
	if f.StudentID > 0 {
		sArgs = append(sArgs, f.StudentID)
		sQuery += fmt.Sprintf(" AND s.id = $%d", len(sArgs))
	}
	sRows, err := tDB.Query(sQuery, sArgs...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "O'quvchilar ro'yxatini yuklab bo'lmadi"})
		return
	}
	defer sRows.Close()

	type studentRow struct {
		StudentID       int        `json:"student_id"`
		UserID          int        `json:"user_id"`
		StudentName     string     `json:"student_name"`
		ClassID         int        `json:"class_id"`
		ClassName       string     `json:"class_name"`
		ClassLevel      int        `json:"-"`
		ActiveDays      int        `json:"active_days"`
		Visits          int        `json:"visits"`
		Requests        int        `json:"requests"`
		ParentVisits    int        `json:"parent_visits"`
		StudentVisits   int        `json:"student_visits"`
		TopFeature      string     `json:"top_feature"`
		TopFeatureLabel string     `json:"top_feature_label"`
		FeaturesUsed    []string   `json:"features_used"`
		LastSeenAt      *time.Time `json:"last_seen_at"`
		IsActive        bool       `json:"is_active"`
	}

	var rowsOut []studentRow
	for sRows.Next() {
		var item studentRow
		if sRows.Scan(&item.StudentID, &item.UserID, &item.StudentName, &item.ClassID, &item.ClassName, &item.ClassLevel) != nil {
			continue
		}
		if search != "" {
			if !strings.Contains(strings.ToLower(item.StudentName), search) &&
				!strings.Contains(strings.ToLower(item.ClassName), search) {
				continue
			}
		}
		if st, ok := statsMap[item.StudentID]; ok {
			item.ActiveDays = st.ActiveDays
			item.Visits = st.Visits
			item.Requests = st.Requests
			item.ParentVisits = st.ParentVisits
			item.StudentVisits = st.StudentVisits
			item.TopFeature = st.TopFeature
			item.TopFeatureLabel = analytics.FeatureLabelUZ(st.TopFeature)
			item.FeaturesUsed = st.Features
			item.LastSeenAt = st.LastSeen
			item.IsActive = st.Visits > 0 || st.Requests > 0
		} else {
			item.FeaturesUsed = []string{}
		}
		if status == "active" && !item.IsActive {
			continue
		}
		if status == "inactive" && item.IsActive {
			continue
		}
		rowsOut = append(rowsOut, item)
	}

	sort.Slice(rowsOut, func(i, j int) bool {
		if rowsOut[i].Visits != rowsOut[j].Visits {
			return rowsOut[i].Visits > rowsOut[j].Visits
		}
		if rowsOut[i].Requests != rowsOut[j].Requests {
			return rowsOut[i].Requests > rowsOut[j].Requests
		}
		if rowsOut[i].ClassLevel != rowsOut[j].ClassLevel {
			return rowsOut[i].ClassLevel < rowsOut[j].ClassLevel
		}
		return rowsOut[i].StudentName < rowsOut[j].StudentName
	})

	total, paged := paginateSlice(rowsOut, limit, offset)
	c.JSON(http.StatusOK, gin.H{
		"view":  "students",
		"total": total,
		"items": paged,
	})
}

func (h *AnalyticsHandler) drilldownClasses(c *gin.Context, f *analyticsFilters, tDB *sql.DB, status, search string, limit, offset int) {
	where, args := buildDailyStatsWhere(f, f.StartDate, f.EndDate, true)
	baseWhere := where + " AND class_id > 0"

	type classStats struct {
		ActiveStudents int
		ActiveUsers    int
		Visits         int
		Requests       int
		TopFeature     string
		LastSeen       *time.Time
	}
	statsMap := make(map[int]*classStats)
	ensure := func(cid int) *classStats {
		cs, ok := statsMap[cid]
		if !ok {
			cs = &classStats{}
			statsMap[cid] = cs
		}
		return cs
	}

	rows, err := db.CentralDB.Query(`
		SELECT class_id,
		       COUNT(DISTINCT CASE WHEN student_id > 0 THEN student_id END),
		       COUNT(DISTINCT user_id),
		       COALESCE(SUM(day_visits), 0),
		       COALESCE(SUM(day_reqs), 0),
		       MAX(last_seen)
		FROM (
			SELECT class_id, activity_date, user_id,
			       MAX(student_id) AS student_id,
			       MAX(visit_count) AS day_visits,
			       MAX(request_count) AS day_reqs,
			       MAX(last_seen_at) AS last_seen
			FROM usage_daily_stats
			WHERE `+baseWhere+`
			GROUP BY class_id, activity_date, user_id
		) sub
		GROUP BY class_id
	`, args...)
	if err == nil {
		for rows.Next() {
			var cid, aStuds, aUsers, visits, reqs int
			var lastT sql.NullTime
			if rows.Scan(&cid, &aStuds, &aUsers, &visits, &reqs, &lastT) == nil {
				cs := ensure(cid)
				cs.ActiveStudents = aStuds
				cs.ActiveUsers = aUsers
				cs.Visits = visits
				cs.Requests = reqs
				if lastT.Valid {
					tc := lastT.Time
					cs.LastSeen = &tc
				}
			}
		}
		rows.Close()
	}

	// Count distinct active students accurately (above subquery took MAX(student_id) per user/day, whereas a teacher can touch multiple students)
	asRows, err := db.CentralDB.Query(`
		SELECT class_id, COUNT(DISTINCT student_id)
		FROM usage_daily_stats
		WHERE `+baseWhere+` AND student_id > 0
		GROUP BY class_id
	`, args...)
	if err == nil {
		for asRows.Next() {
			var cid, cnt int
			if asRows.Scan(&cid, &cnt) == nil {
				ensure(cid).ActiveStudents = cnt
			}
		}
		asRows.Close()
	}

	fRows, err := db.CentralDB.Query(`
		SELECT class_id, feature_code, COALESCE(SUM(visit_count), 0) AS v, COALESCE(SUM(request_count), 0) AS r
		FROM usage_daily_stats
		WHERE `+baseWhere+`
		GROUP BY class_id, feature_code
		ORDER BY class_id ASC, v DESC, r DESC
	`, args...)
	if err == nil {
		for fRows.Next() {
			var cid, v, r int
			var feat string
			if fRows.Scan(&cid, &feat, &v, &r) == nil {
				cs := ensure(cid)
				if cs.TopFeature == "" {
					cs.TopFeature = feat
				}
			}
		}
		fRows.Close()
	}

	cQuery := `
		SELECT c.id, c.name, c.level, COUNT(s.id) AS total_students
		FROM classes c
		LEFT JOIN students s ON s.class_id = c.id AND s.is_deleted = false
		WHERE c.is_deleted = false
	`
	var cArgs []interface{}
	if f.ClassID > 0 {
		cArgs = append(cArgs, f.ClassID)
		cQuery += fmt.Sprintf(" AND c.id = $%d", len(cArgs))
	}
	cQuery += " GROUP BY c.id, c.name, c.level ORDER BY c.level ASC, c.name ASC"

	cRows, err := tDB.Query(cQuery, cArgs...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Sinflarni yuklab bo'lmadi"})
		return
	}
	defer cRows.Close()

	type classRow struct {
		ClassID         int        `json:"class_id"`
		ClassName       string     `json:"class_name"`
		Level           int        `json:"level"`
		TotalStudents   int        `json:"total_students"`
		ActiveStudents  int        `json:"active_students"`
		ActiveUsers     int        `json:"active_users"`
		EngagementPct   float64    `json:"engagement_pct"`
		Visits          int        `json:"visits"`
		Requests        int        `json:"requests"`
		TopFeature      string     `json:"top_feature"`
		TopFeatureLabel string     `json:"top_feature_label"`
		LastSeenAt      *time.Time `json:"last_seen_at"`
		IsActive        bool       `json:"is_active"`
	}

	var out []classRow
	for cRows.Next() {
		var item classRow
		if cRows.Scan(&item.ClassID, &item.ClassName, &item.Level, &item.TotalStudents) != nil {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(item.ClassName), search) {
			continue
		}
		if cs, ok := statsMap[item.ClassID]; ok {
			item.ActiveStudents = cs.ActiveStudents
			item.ActiveUsers = cs.ActiveUsers
			item.Visits = cs.Visits
			item.Requests = cs.Requests
			item.TopFeature = cs.TopFeature
			item.TopFeatureLabel = analytics.FeatureLabelUZ(cs.TopFeature)
			item.LastSeenAt = cs.LastSeen
			item.IsActive = cs.Visits > 0 || cs.Requests > 0
			if item.TotalStudents > 0 {
				pct := float64(int(float64(item.ActiveStudents)*1000.0/float64(item.TotalStudents)+0.5)) / 10.0
				if pct > 100 {
					pct = 100
				}
				item.EngagementPct = pct
			}
		}
		if status == "active" && !item.IsActive {
			continue
		}
		if status == "inactive" && item.IsActive {
			continue
		}
		out = append(out, item)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Visits != out[j].Visits {
			return out[i].Visits > out[j].Visits
		}
		if out[i].Level != out[j].Level {
			return out[i].Level < out[j].Level
		}
		return out[i].ClassName < out[j].ClassName
	})

	total, paged := paginateSlice(out, limit, offset)
	c.JSON(http.StatusOK, gin.H{
		"view":  "classes",
		"total": total,
		"items": paged,
	})
}

func (h *AnalyticsHandler) drilldownUsers(c *gin.Context, f *analyticsFilters, tDB *sql.DB, status, search string, limit, offset int) {
	type userStats struct {
		ActiveDays int
		Visits     int
		Requests   int
		TopFeature string
		LastSeen   *time.Time
	}
	statsMap := make(map[int]*userStats)
	ensure := func(uid int) *userStats {
		us, ok := statsMap[uid]
		if !ok {
			us = &userStats{}
			statsMap[uid] = us
		}
		return us
	}

	simpleMode := f.ClassID == 0 && f.StudentID == 0 && f.Feature == ""
	if simpleMode {
		where, args := buildUserDailyWhere(f, f.StartDate, f.EndDate)
		rows, err := db.CentralDB.Query(`
			SELECT user_id,
			       COUNT(DISTINCT activity_date),
			       COALESCE(SUM(session_count), 0),
			       COALESCE(SUM(request_count), 0),
			       MAX(last_seen_at)
			FROM usage_user_daily
			WHERE `+where+`
			GROUP BY user_id
		`, args...)
		if err == nil {
			for rows.Next() {
				var uid, days, visits, reqs int
				var lastT sql.NullTime
				if rows.Scan(&uid, &days, &visits, &reqs, &lastT) == nil {
					us := ensure(uid)
					us.ActiveDays = days
					us.Visits = visits
					us.Requests = reqs
					if lastT.Valid {
						tc := lastT.Time
						us.LastSeen = &tc
					}
				}
			}
			rows.Close()
		}
	} else {
		where, args := buildDailyStatsWhere(f, f.StartDate, f.EndDate, true)
		rows, err := db.CentralDB.Query(`
			SELECT user_id,
			       COUNT(DISTINCT activity_date),
			       COALESCE(SUM(day_visits), 0),
			       COALESCE(SUM(day_reqs), 0),
			       MAX(last_seen)
			FROM (
				SELECT activity_date, user_id,
				       MAX(visit_count) AS day_visits,
				       MAX(request_count) AS day_reqs,
				       MAX(last_seen_at) AS last_seen
				FROM usage_daily_stats
				WHERE `+where+`
				GROUP BY activity_date, user_id
			) sub
			GROUP BY user_id
		`, args...)
		if err == nil {
			for rows.Next() {
				var uid, days, visits, reqs int
				var lastT sql.NullTime
				if rows.Scan(&uid, &days, &visits, &reqs, &lastT) == nil {
					us := ensure(uid)
					us.ActiveDays = days
					us.Visits = visits
					us.Requests = reqs
					if lastT.Valid {
						tc := lastT.Time
						us.LastSeen = &tc
					}
				}
			}
			rows.Close()
		}
	}

	fWhere, fArgs := buildDailyStatsWhere(f, f.StartDate, f.EndDate, true)
	fRows, err := db.CentralDB.Query(`
		SELECT user_id, feature_code, COALESCE(SUM(max_v), 0) AS v, COALESCE(SUM(max_r), 0) AS r
		FROM (
			SELECT activity_date, user_id, feature_code,
			       MAX(visit_count) AS max_v,
			       MAX(request_count) AS max_r
			FROM usage_daily_stats
			WHERE `+fWhere+`
			GROUP BY activity_date, user_id, feature_code
		) sub
		GROUP BY user_id, feature_code
		ORDER BY user_id ASC, v DESC, r DESC
	`, fArgs...)
	if err == nil {
		for fRows.Next() {
			var uid, v, r int
			var feat string
			if fRows.Scan(&uid, &feat, &v, &r) == nil {
				us := ensure(uid)
				if us.TopFeature == "" {
					us.TopFeature = feat
				}
			}
		}
		fRows.Close()
	}

	// Build scoped tenant user query (honoring role, class_id, student_id membership)
	uQuery := `
		SELECT DISTINCT u.id,
		       TRIM(CONCAT_WS(' ', u.last_name, u.first_name, NULLIF(u.middle_name, ''))) AS full_name,
		       COALESCE(u.phone, ''),
		       r.name AS role_name
		FROM users u
		JOIN roles r ON r.id = u.role_id
		WHERE u.is_deleted = false
	`
	var uArgs []interface{}
	if f.Role != "" {
		uArgs = append(uArgs, f.Role)
		uQuery += fmt.Sprintf(" AND r.name = $%d", len(uArgs))
	}
	if f.StudentID > 0 {
		uArgs = append(uArgs, f.StudentID)
		p := len(uArgs)
		uQuery += fmt.Sprintf(` AND (
			u.id IN (SELECT user_id FROM students WHERE id = $%d AND is_deleted = false)
			OR u.id IN (SELECT parent_id FROM student_parents WHERE student_id = $%d)
			OR r.name IN ('ADMIN', 'MAIN_TEACHER', 'SUBJECT_TEACHER')
		)`, p, p)
	} else if f.ClassID > 0 {
		uArgs = append(uArgs, f.ClassID)
		p := len(uArgs)
		uQuery += fmt.Sprintf(` AND (
			u.id IN (SELECT user_id FROM students WHERE class_id = $%d AND is_deleted = false)
			OR u.id IN (SELECT sp.parent_id FROM student_parents sp JOIN students s ON s.id = sp.student_id WHERE s.class_id = $%d AND s.is_deleted = false)
			OR u.id IN (SELECT teacher_id FROM class_teachers WHERE class_id = $%d AND is_deleted = false)
		)`, p, p, p)
	}

	uRows, err := tDB.Query(uQuery, uArgs...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Foydalanuvchilar ro'yxatini yuklab bo'lmadi"})
		return
	}
	defer uRows.Close()

	type userRow struct {
		UserID          int        `json:"user_id"`
		FullName        string     `json:"full_name"`
		Phone           string     `json:"phone"`
		Role            string     `json:"role"`
		ActiveDays      int        `json:"active_days"`
		Visits          int        `json:"visits"`
		Requests        int        `json:"requests"`
		TopFeature      string     `json:"top_feature"`
		TopFeatureLabel string     `json:"top_feature_label"`
		LastSeenAt      *time.Time `json:"last_seen_at"`
		IsActive        bool       `json:"is_active"`
	}

	var out []userRow
	for uRows.Next() {
		var item userRow
		if uRows.Scan(&item.UserID, &item.FullName, &item.Phone, &item.Role) != nil {
			continue
		}
		_, hasStats := statsMap[item.UserID]
		// When filtering by a single student, include staff only if they actually accessed that student
		if f.StudentID > 0 && item.Role != "STUDENT" && item.Role != "PARENT" && !hasStats {
			continue
		}
		if search != "" {
			if !strings.Contains(strings.ToLower(item.FullName), search) &&
				!strings.Contains(strings.ToLower(item.Phone), search) {
				continue
			}
		}
		if us, ok := statsMap[item.UserID]; ok {
			item.ActiveDays = us.ActiveDays
			item.Visits = us.Visits
			item.Requests = us.Requests
			item.TopFeature = us.TopFeature
			item.TopFeatureLabel = analytics.FeatureLabelUZ(us.TopFeature)
			item.LastSeenAt = us.LastSeen
			item.IsActive = us.Visits > 0 || us.Requests > 0
		}
		if status == "active" && !item.IsActive {
			continue
		}
		if status == "inactive" && item.IsActive {
			continue
		}
		out = append(out, item)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Visits != out[j].Visits {
			return out[i].Visits > out[j].Visits
		}
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].FullName < out[j].FullName
	})

	total, paged := paginateSlice(out, limit, offset)
	c.JSON(http.StatusOK, gin.H{
		"view":  "users",
		"total": total,
		"items": paged,
	})
}

func analyticsRoleLabelUZ(role string) string {
	switch strings.ToUpper(strings.TrimSpace(role)) {
	case "PARENT":
		return "Ota-ona"
	case "STUDENT":
		return "O'quvchi"
	case "MAIN_TEACHER":
		return "Sinf rahbari"
	case "SUBJECT_TEACHER":
		return "Fan o'qituvchisi"
	case "ADMIN":
		return "Admin"
	default:
		return role
	}
}

type tenantUserIdentity struct {
	FullName string
	Phone    string
	Role     string
}

func fetchTenantUserIdentities(schoolID string, userIDs []int) map[int]tenantUserIdentity {
	res := make(map[int]tenantUserIdentity, len(userIDs))
	if len(userIDs) == 0 || db.TenantConnManager == nil {
		return res
	}
	tDB, err := db.TenantConnManager.GetTenantDB(schoolID)
	if err != nil || tDB == nil {
		return res
	}

	placeholders := make([]string, len(userIDs))
	args := make([]interface{}, len(userIDs))
	for i, uid := range userIDs {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = uid
	}
	q := `
		SELECT u.id,
		       TRIM(CONCAT_WS(' ', u.last_name, u.first_name, NULLIF(u.middle_name, ''))) AS full_name,
		       COALESCE(u.phone, ''),
		       COALESCE(r.name, '')
		FROM users u
		LEFT JOIN roles r ON r.id = u.role_id
		WHERE u.id IN (` + strings.Join(placeholders, ",") + `)
	`
	rows, err := tDB.Query(q, args...)
	if err != nil {
		return res
	}
	defer rows.Close()
	for rows.Next() {
		var uid int
		var id tenantUserIdentity
		if rows.Scan(&uid, &id.FullName, &id.Phone, &id.Role) == nil {
			res[uid] = id
		}
	}
	return res
}

// GetDayUsers returns all active users and their request/visit counts for a single date (YYYY-MM-DD).
// Supports both single-school and all-schools views while honoring active role/class/student/feature filters.
func (h *AnalyticsHandler) GetDayUsers(c *gin.Context) {
	dateStr := strings.TrimSpace(c.Query("date"))
	if _, err := time.Parse("2006-01-02", dateStr); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri date formati (YYYY-MM-DD kutilmoqda)"})
		return
	}

	schoolID := strings.TrimSpace(c.Query("school_id"))
	if schoolID != "" {
		if _, err := uuid.Parse(schoolID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri school_id UUID formati"})
			return
		}
	}
	role := strings.ToUpper(strings.TrimSpace(c.Query("role")))
	if role != "" && !isAllowedRole(role) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri role filtri"})
		return
	}
	var classID, studentID int
	if raw := strings.TrimSpace(c.Query("class_id")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			classID = v
		}
	}
	if raw := strings.TrimSpace(c.Query("student_id")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			studentID = v
		}
	}
	feature := strings.ToUpper(strings.TrimSpace(c.Query("feature")))
	if feature != "" && !analytics.IsValidFeature(feature) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri feature filtri"})
		return
	}

	f := &analyticsFilters{
		StartDate: dateStr,
		EndDate:   dateStr,
		SchoolID:  schoolID,
		Role:      role,
		ClassID:   classID,
		StudentID: studentID,
		Feature:   feature,
	}

	type dayUserKey struct {
		SchoolID string
		UserID   int
	}
	type dayUserRow struct {
		SchoolID        string     `json:"school_id"`
		SchoolName      string     `json:"school_name"`
		UserID          int        `json:"user_id"`
		FullName        string     `json:"full_name"`
		Phone           string     `json:"phone"`
		Role            string     `json:"role"`
		RoleLabel       string     `json:"role_label"`
		Requests        int        `json:"requests"`
		Visits          int        `json:"visits"`
		TopFeature      string     `json:"top_feature"`
		TopFeatureLabel string     `json:"top_feature_label"`
		FirstSeenAt     *time.Time `json:"first_seen_at"`
		LastSeenAt      *time.Time `json:"last_seen_at"`
	}

	rowMap := make(map[dayUserKey]*dayUserRow)
	simpleMode := f.ClassID == 0 && f.StudentID == 0 && f.Feature == ""

	if simpleMode {
		where, args := buildUserDailyWhere(f, dateStr, dateStr)
		rows, err := db.CentralDB.Query(`
			SELECT school_id::text, user_id, user_role,
			       COALESCE(SUM(request_count), 0),
			       COALESCE(SUM(session_count), 0),
			       MIN(first_seen_at),
			       MAX(last_seen_at)
			FROM usage_user_daily
			WHERE `+where+`
			GROUP BY school_id, user_id, user_role
		`, args...)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Kunlik foydalanuvchilarni yuklab bo'lmadi"})
			return
		}
		for rows.Next() {
			var sid, urole string
			var uid, reqs, visits int
			var firstT, lastT sql.NullTime
			if rows.Scan(&sid, &uid, &urole, &reqs, &visits, &firstT, &lastT) == nil {
				k := dayUserKey{SchoolID: sid, UserID: uid}
				item := &dayUserRow{
					SchoolID:  sid,
					UserID:    uid,
					Role:      urole,
					RoleLabel: analyticsRoleLabelUZ(urole),
					Requests:  reqs,
					Visits:    visits,
				}
				if firstT.Valid {
					tc := firstT.Time
					item.FirstSeenAt = &tc
				}
				if lastT.Valid {
					tc := lastT.Time
					item.LastSeenAt = &tc
				}
				rowMap[k] = item
			}
		}
		rows.Close()
	} else {
		where, args := buildDailyStatsWhere(f, dateStr, dateStr, true)
		rows, err := db.CentralDB.Query(`
			SELECT school_id::text, user_id, MAX(user_role),
			       COALESCE(MAX(request_count), 0),
			       COALESCE(MAX(visit_count), 0),
			       MIN(first_seen_at),
			       MAX(last_seen_at)
			FROM usage_daily_stats
			WHERE `+where+`
			GROUP BY school_id, user_id
		`, args...)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Kunlik foydalanuvchilarni yuklab bo'lmadi"})
			return
		}
		for rows.Next() {
			var sid, urole string
			var uid, reqs, visits int
			var firstT, lastT sql.NullTime
			if rows.Scan(&sid, &uid, &urole, &reqs, &visits, &firstT, &lastT) == nil {
				k := dayUserKey{SchoolID: sid, UserID: uid}
				item := &dayUserRow{
					SchoolID:  sid,
					UserID:    uid,
					Role:      urole,
					RoleLabel: analyticsRoleLabelUZ(urole),
					Requests:  reqs,
					Visits:    visits,
				}
				if firstT.Valid {
					tc := firstT.Time
					item.FirstSeenAt = &tc
				}
				if lastT.Valid {
					tc := lastT.Time
					item.LastSeenAt = &tc
				}
				rowMap[k] = item
			}
		}
		rows.Close()
	}

	// Top feature per (school_id, user_id) on that date
	fWhere, fArgs := buildDailyStatsWhere(f, dateStr, dateStr, true)
	fRows, err := db.CentralDB.Query(`
		SELECT school_id::text, user_id, feature_code,
		       COALESCE(MAX(request_count), 0) AS reqs,
		       COALESCE(MAX(visit_count), 0) AS visits
		FROM usage_daily_stats
		WHERE `+fWhere+`
		GROUP BY school_id, user_id, feature_code
		ORDER BY school_id ASC, user_id ASC, reqs DESC, visits DESC
	`, fArgs...)
	if err == nil {
		for fRows.Next() {
			var sid, feat string
			var uid, reqs, visits int
			if fRows.Scan(&sid, &uid, &feat, &reqs, &visits) == nil {
				if item, ok := rowMap[dayUserKey{SchoolID: sid, UserID: uid}]; ok && item.TopFeature == "" {
					item.TopFeature = feat
					item.TopFeatureLabel = analytics.FeatureLabelUZ(feat)
				}
			}
		}
		fRows.Close()
	}

	// Resolve school names and tenant user profiles
	schools, _ := fetchActiveSchools()
	schoolNames := make(map[string]string, len(schools))
	for _, s := range schools {
		schoolNames[s.ID] = s.Name
	}

	usersBySchool := make(map[string][]int)
	for k := range rowMap {
		usersBySchool[k.SchoolID] = append(usersBySchool[k.SchoolID], k.UserID)
	}
	identitiesBySchool := make(map[string]map[int]tenantUserIdentity, len(usersBySchool))
	for sid, uids := range usersBySchool {
		identitiesBySchool[sid] = fetchTenantUserIdentities(sid, uids)
	}

	items := make([]dayUserRow, 0, len(rowMap))
	totalReqs := 0
	totalVisits := 0
	for k, item := range rowMap {
		item.SchoolName = schoolNames[k.SchoolID]
		if ident, ok := identitiesBySchool[k.SchoolID][k.UserID]; ok {
			if ident.FullName != "" {
				item.FullName = ident.FullName
			}
			item.Phone = ident.Phone
			if item.Role == "" && ident.Role != "" {
				item.Role = ident.Role
				item.RoleLabel = analyticsRoleLabelUZ(ident.Role)
			}
		}
		if item.FullName == "" {
			item.FullName = fmt.Sprintf("Foydalanuvchi #%d", item.UserID)
		}
		totalReqs += item.Requests
		totalVisits += item.Visits
		items = append(items, *item)
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].Requests != items[j].Requests {
			return items[i].Requests > items[j].Requests
		}
		if items[i].Visits != items[j].Visits {
			return items[i].Visits > items[j].Visits
		}
		return items[i].FullName < items[j].FullName
	})

	c.JSON(http.StatusOK, gin.H{
		"date":           dateStr,
		"total_users":    len(items),
		"total_requests": totalReqs,
		"total_visits":   totalVisits,
		"items":          items,
	})
}

// GetDayUserRequests returns what requests a specific user sent on a given date:
// both per-feature breakdown (usage_daily_stats) and exact HTTP endpoint counts (usage_user_endpoint_daily).
func (h *AnalyticsHandler) GetDayUserRequests(c *gin.Context) {
	dateStr := strings.TrimSpace(c.Query("date"))
	if _, err := time.Parse("2006-01-02", dateStr); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Noto'g'ri date formati (YYYY-MM-DD kutilmoqda)"})
		return
	}
	schoolID := strings.TrimSpace(c.Query("school_id"))
	if _, err := uuid.Parse(schoolID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "school_id majburiy (UUID)"})
		return
	}
	userID, err := strconv.Atoi(strings.TrimSpace(c.Query("user_id")))
	if err != nil || userID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_id majburiy"})
		return
	}

	// User summary from usage_user_daily
	var uRole string
	var totalReqs, totalVisits int
	var firstSeen, lastSeen sql.NullTime
	_ = db.CentralDB.QueryRow(`
		SELECT user_role, COALESCE(request_count, 0), COALESCE(session_count, 0), first_seen_at, last_seen_at
		FROM usage_user_daily
		WHERE school_id = $1 AND activity_date = $2 AND user_id = $3
	`, schoolID, dateStr, userID).Scan(&uRole, &totalReqs, &totalVisits, &firstSeen, &lastSeen)

	// Per-feature breakdown from usage_daily_stats (deduped across multi-child parent rows via MAX)
	type featureBreakdown struct {
		FeatureCode string     `json:"feature_code"`
		Label       string     `json:"label"`
		Requests    int        `json:"requests"`
		Visits      int        `json:"visits"`
		SharePct    float64    `json:"share_pct"`
		FirstSeenAt *time.Time `json:"first_seen_at"`
		LastSeenAt  *time.Time `json:"last_seen_at"`
	}
	byFeature := make([]featureBreakdown, 0)
	fRows, err := db.CentralDB.Query(`
		SELECT feature_code,
		       COALESCE(MAX(request_count), 0) AS reqs,
		       COALESCE(MAX(visit_count), 0) AS visits,
		       MIN(first_seen_at),
		       MAX(last_seen_at)
		FROM usage_daily_stats
		WHERE school_id = $1 AND activity_date = $2 AND user_id = $3
		GROUP BY feature_code
		ORDER BY reqs DESC, visits DESC
	`, schoolID, dateStr, userID)
	featureReqSum := 0
	if err == nil {
		for fRows.Next() {
			var fb featureBreakdown
			var ft, lt sql.NullTime
			if fRows.Scan(&fb.FeatureCode, &fb.Requests, &fb.Visits, &ft, &lt) == nil {
				fb.Label = analytics.FeatureLabelUZ(fb.FeatureCode)
				if ft.Valid {
					tc := ft.Time
					fb.FirstSeenAt = &tc
				}
				if lt.Valid {
					tc := lt.Time
					fb.LastSeenAt = &tc
				}
				featureReqSum += fb.Requests
				byFeature = append(byFeature, fb)
			}
		}
		fRows.Close()
	}
	if totalReqs == 0 && featureReqSum > 0 {
		totalReqs = featureReqSum
	}
	denom := totalReqs
	if featureReqSum > denom {
		denom = featureReqSum
	}
	for i := range byFeature {
		if denom > 0 {
			byFeature[i].SharePct = float64(int((float64(byFeature[i].Requests)/float64(denom))*1000+0.5)) / 10.0
		}
	}

	// Exact HTTP endpoints from usage_user_endpoint_daily (if table exists and has rows)
	type endpointBreakdown struct {
		Method       string     `json:"method"`
		RoutePath    string     `json:"route_path"`
		FeatureCode  string     `json:"feature_code"`
		FeatureLabel string     `json:"feature_label"`
		Requests     int        `json:"requests"`
		FirstSeenAt  *time.Time `json:"first_seen_at"`
		LastSeenAt   *time.Time `json:"last_seen_at"`
	}
	endpoints := make([]endpointBreakdown, 0)
	eRows, err := db.CentralDB.Query(`
		SELECT http_method, route_path, feature_code, request_count, first_seen_at, last_seen_at
		FROM usage_user_endpoint_daily
		WHERE school_id = $1 AND activity_date = $2 AND user_id = $3
		ORDER BY request_count DESC, last_seen_at DESC
	`, schoolID, dateStr, userID)
	if err == nil {
		for eRows.Next() {
			var ep endpointBreakdown
			var ft, lt sql.NullTime
			if eRows.Scan(&ep.Method, &ep.RoutePath, &ep.FeatureCode, &ep.Requests, &ft, &lt) == nil {
				ep.FeatureLabel = analytics.FeatureLabelUZ(ep.FeatureCode)
				if ft.Valid {
					tc := ft.Time
					ep.FirstSeenAt = &tc
				}
				if lt.Valid {
					tc := lt.Time
					ep.LastSeenAt = &tc
				}
				endpoints = append(endpoints, ep)
			}
		}
		eRows.Close()
	}

	// Resolve school name & user identity
	var schoolName string
	_ = db.CentralDB.QueryRow(`SELECT name FROM schools WHERE id = $1`, schoolID).Scan(&schoolName)
	identMap := fetchTenantUserIdentities(schoolID, []int{userID})
	ident := identMap[userID]
	fullName := ident.FullName
	if fullName == "" {
		fullName = fmt.Sprintf("Foydalanuvchi #%d", userID)
	}
	if uRole == "" {
		uRole = ident.Role
	}

	var firstPtr, lastPtr *time.Time
	if firstSeen.Valid {
		tc := firstSeen.Time
		firstPtr = &tc
	}
	if lastSeen.Valid {
		tc := lastSeen.Time
		lastPtr = &tc
	}

	c.JSON(http.StatusOK, gin.H{
		"date": dateStr,
		"user": gin.H{
			"user_id":        userID,
			"full_name":      fullName,
			"phone":          ident.Phone,
			"role":           uRole,
			"role_label":     analyticsRoleLabelUZ(uRole),
			"school_id":      schoolID,
			"school_name":    schoolName,
			"total_requests": totalReqs,
			"total_visits":   totalVisits,
			"first_seen_at":  firstPtr,
			"last_seen_at":   lastPtr,
		},
		"by_feature": byFeature,
		"endpoints":  endpoints,
	})
}
