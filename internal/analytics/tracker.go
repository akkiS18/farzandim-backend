package analytics

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/farzandim/backend/internal/db"
)

const (
	channelBufferSize = 4096
	flushInterval     = 20 * time.Second
	maxBatchBuffer    = 250
	upsertChunkSize   = 80
	sessionGap        = 20 * time.Minute
	pruneHorizon      = 3 * time.Hour
	identityCacheTTL  = 10 * time.Minute
	identityCacheMax  = 10000
)

var tashkentLoc = time.FixedZone("Asia/Tashkent", 5*3600)

// FeatureInfo describes a tracked feature / user purpose.
type FeatureInfo struct {
	Code    string `json:"code"`
	LabelUZ string `json:"label_uz"`
	LabelEN string `json:"label_en"`
}

var featureList = []FeatureInfo{
	{Code: "LOGIN", LabelUZ: "Tizimga kirish", LabelEN: "Login"},
	{Code: "GRADES_JOURNAL", LabelUZ: "Baholar va Jurnal", LabelEN: "Grades & Journal"},
	{Code: "SCHEDULE", LabelUZ: "Dars jadvali", LabelEN: "Schedule"},
	{Code: "GATE_ATTENDANCE", LabelUZ: "Turniket / Davomat", LabelEN: "Gate Attendance"},
	{Code: "MENU", LabelUZ: "Taomnoma", LabelEN: "School Menu"},
	{Code: "ANNOUNCEMENTS", LabelUZ: "E'lonlar va So'rovnomalar", LabelEN: "Announcements & Polls"},
	{Code: "FINANCE_BALANCE", LabelUZ: "Moliya va Balans", LabelEN: "Finance & Balance"},
	{Code: "LIBRARY_READING", LabelUZ: "Kitobxonlik", LabelEN: "Library & Reading"},
	{Code: "CLUBS", LabelUZ: "To'garaklar", LabelEN: "Clubs"},
	{Code: "AI_REPORTS", LabelUZ: "AI Hisobotlar", LabelEN: "AI Reports"},
	{Code: "LESSON_PLANS", LabelUZ: "Dars ish rejalari", LabelEN: "Lesson Plans"},
	{Code: "COMMENTS_FEEDBACK", LabelUZ: "Izohlar va Muloqot", LabelEN: "Comments & Feedback"},
	{Code: "DASHBOARD_ADMIN", LabelUZ: "Boshqaruv va Umumiy", LabelEN: "Dashboard & Admin"},
}

var featureByCode = func() map[string]FeatureInfo {
	m := make(map[string]FeatureInfo, len(featureList))
	for _, f := range featureList {
		m[f.Code] = f
	}
	return m
}()

// FeatureCatalog returns the ordered list of tracked feature categories.
func FeatureCatalog() []FeatureInfo {
	out := make([]FeatureInfo, len(featureList))
	copy(out, featureList)
	return out
}

// FeatureLabelUZ returns the Uzbek display label for a feature code.
func FeatureLabelUZ(code string) string {
	if info, ok := featureByCode[code]; ok {
		return info.LabelUZ
	}
	return code
}

// IsValidFeature reports whether code is a known feature code.
func IsValidFeature(code string) bool {
	_, ok := featureByCode[code]
	return ok
}

// ClassifyRoute maps a Gin fullPath (e.g. "/api/schools/grades") to a feature code.
// Returns "" for noisy/polling endpoints that should not be tracked.
func ClassifyRoute(method, fullPath string) string {
	p := strings.TrimSpace(fullPath)
	if p == "" {
		return ""
	}

	switch p {
	case "/api/schools/ping",
		"/api/schools/refresh",
		"/api/schools/comments/unread-count",
		"/api/schools/admin/ai-reports/active-job",
		"/api/schools/admin/ai-reports/jobs/:id":
		return ""
	case "/api/schools/login",
		"/api/schools/parent-access/redeem":
		return "LOGIN"
	}

	// Comments before grades/menu so /grades/:id/comments* and /menu/comments* map to COMMENTS_FEEDBACK
	if strings.Contains(p, "/comments") {
		return "COMMENTS_FEEDBACK"
	}
	if strings.Contains(p, "/ai-reports") || strings.Contains(p, "/ai-instructions") {
		return "AI_REPORTS"
	}
	if strings.Contains(p, "/qorovul") || strings.Contains(p, "/gate-attendance") {
		return "GATE_ATTENDANCE"
	}
	if strings.Contains(p, "/grades") ||
		strings.Contains(p, "/grading-systems") ||
		strings.Contains(p, "/journal") ||
		strings.Contains(p, "/reports/journal") ||
		strings.Contains(p, "/import/grades") ||
		strings.Contains(p, "/import/template/grades") {
		return "GRADES_JOURNAL"
	}
	if strings.Contains(p, "/schedule") ||
		strings.Contains(p, "/bell-times") ||
		strings.Contains(p, "/teachers/today-lessons") ||
		strings.Contains(p, "/teachers/month-summary") ||
		strings.Contains(p, "/holidays") ||
		strings.Contains(p, "/import/holidays") ||
		strings.Contains(p, "/import/template/holidays") ||
		strings.Contains(p, "/import/schedules") ||
		strings.Contains(p, "/import/template/schedule") {
		return "SCHEDULE"
	}
	if strings.Contains(p, "/menu") {
		return "MENU"
	}
	if strings.Contains(p, "/announcements") {
		return "ANNOUNCEMENTS"
	}
	if strings.Contains(p, "/balance") || strings.Contains(p, "/next-charge") {
		return "FINANCE_BALANCE"
	}
	if strings.Contains(p, "/books") ||
		strings.Contains(p, "/book-categories") ||
		strings.Contains(p, "/upload/book") ||
		strings.Contains(p, "/reading-assignments") ||
		strings.Contains(p, "/import/books") ||
		strings.Contains(p, "/import/template/books") {
		return "LIBRARY_READING"
	}
	if strings.Contains(p, "/clubs") || strings.Contains(p, "/club-grades") {
		return "CLUBS"
	}
	if strings.Contains(p, "/lesson-plans") {
		return "LESSON_PLANS"
	}
	if strings.HasPrefix(p, "/api/schools/") {
		return "DASHBOARD_ADMIN"
	}
	return ""
}

// UsageEvent represents a single API interaction captured by middleware or login handler.
type UsageEvent struct {
	SchoolID        string
	UserID          int
	Role            string
	FeatureCode     string
	Method          string
	RoutePath       string
	TargetClassID   int
	TargetStudentID int
	OccurredAt      time.Time
}

type studentClassRef struct {
	StudentID int
	UserID    int
	ClassID   int
}

type attrTarget struct {
	studentID int
	classID   int
}

type identityResolver interface {
	resolveUserChildren(schoolID string, userID int, role string) []studentClassRef
	resolveTargetStudent(schoolID string, studentOrUserID int) (studentClassRef, bool)
}

type cachedChildrenEntry struct {
	items     []studentClassRef
	expiresAt time.Time
}

type cachedStudentEntry struct {
	item      studentClassRef
	found     bool
	expiresAt time.Time
}

type tenantIdentityResolver struct {
	userChildrenCache map[string]cachedChildrenEntry
	targetStudCache   map[string]cachedStudentEntry
}

func newTenantIdentityResolver() *tenantIdentityResolver {
	return &tenantIdentityResolver{
		userChildrenCache: make(map[string]cachedChildrenEntry),
		targetStudCache:   make(map[string]cachedStudentEntry),
	}
}

func (r *tenantIdentityResolver) resolveUserChildren(schoolID string, userID int, role string) []studentClassRef {
	now := time.Now()
	key := fmt.Sprintf("%s:%s:%d", schoolID, role, userID)
	if entry, ok := r.userChildrenCache[key]; ok && now.Before(entry.expiresAt) {
		return entry.items
	}
	if len(r.userChildrenCache) >= identityCacheMax {
		r.userChildrenCache = make(map[string]cachedChildrenEntry)
	}

	if db.TenantConnManager == nil {
		return nil
	}
	tenantDB, err := db.TenantConnManager.GetTenantDB(schoolID)
	if err != nil || tenantDB == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var items []studentClassRef
	switch role {
	case "STUDENT":
		var ref studentClassRef
		err := tenantDB.QueryRowContext(ctx, `
			SELECT id, COALESCE(user_id, 0), COALESCE(class_id, 0)
			FROM students
			WHERE user_id = $1 AND is_deleted = false
			LIMIT 1
		`, userID).Scan(&ref.StudentID, &ref.UserID, &ref.ClassID)
		if err == nil {
			items = append(items, ref)
		}
	case "PARENT":
		rows, err := tenantDB.QueryContext(ctx, `
			SELECT s.id, COALESCE(s.user_id, 0), COALESCE(s.class_id, 0)
			FROM student_parents sp
			JOIN students s ON s.id = sp.student_id
			WHERE sp.parent_id = $1 AND s.is_deleted = false
		`, userID)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var ref studentClassRef
				if scanErr := rows.Scan(&ref.StudentID, &ref.UserID, &ref.ClassID); scanErr == nil {
					items = append(items, ref)
				}
			}
		}
	}

	r.userChildrenCache[key] = cachedChildrenEntry{
		items:     items,
		expiresAt: now.Add(identityCacheTTL),
	}
	return items
}

func (r *tenantIdentityResolver) resolveTargetStudent(schoolID string, studentOrUserID int) (studentClassRef, bool) {
	now := time.Now()
	key := fmt.Sprintf("%s:%d", schoolID, studentOrUserID)
	if entry, ok := r.targetStudCache[key]; ok && now.Before(entry.expiresAt) {
		return entry.item, entry.found
	}
	if len(r.targetStudCache) >= identityCacheMax {
		r.targetStudCache = make(map[string]cachedStudentEntry)
	}

	if db.TenantConnManager == nil {
		return studentClassRef{}, false
	}
	tenantDB, err := db.TenantConnManager.GetTenantDB(schoolID)
	if err != nil || tenantDB == nil {
		return studentClassRef{}, false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var ref studentClassRef
	err = tenantDB.QueryRowContext(ctx, `
		SELECT id, COALESCE(user_id, 0), COALESCE(class_id, 0)
		FROM students
		WHERE (id = $1 OR user_id = $1) AND is_deleted = false
		ORDER BY CASE WHEN id = $1 THEN 0 ELSE 1 END
		LIMIT 1
	`, studentOrUserID).Scan(&ref.StudentID, &ref.UserID, &ref.ClassID)
	found := err == nil

	r.targetStudCache[key] = cachedStudentEntry{
		item:      ref,
		found:     found,
		expiresAt: now.Add(identityCacheTTL),
	}
	return ref, found
}

type dailyKey struct {
	SchoolID     string
	ActivityDate string
	UserID       int
	ClassID      int
	StudentID    int
	FeatureCode  string
}

type dailyAgg struct {
	UserRole     string
	RequestCount int
	VisitCount   int
	FirstSeenAt  time.Time
	LastSeenAt   time.Time
}

type userDailyKey struct {
	SchoolID     string
	ActivityDate string
	UserID       int
}

type userDailyAgg struct {
	UserRole     string
	SessionCount int
	RequestCount int
	FirstSeenAt  time.Time
	LastSeenAt   time.Time
}

type endpointDailyKey struct {
	SchoolID     string
	ActivityDate string
	UserID       int
	Method       string
	RoutePath    string
}

type endpointDailyAgg struct {
	UserRole     string
	FeatureCode  string
	RequestCount int
	FirstSeenAt  time.Time
	LastSeenAt   time.Time
}

// Tracker collects usage events without blocking request threads and flushes
// deduplicated daily summaries to CentralDB in batches.
type Tracker struct {
	ch           chan UsageEvent
	dailyBuf     map[dailyKey]*dailyAgg
	userBuf      map[userDailyKey]*userDailyAgg
	endpointBuf  map[endpointDailyKey]*endpointDailyAgg
	lastUserSeen map[userDailyKey]time.Time
	lastFeatSeen map[dailyKey]time.Time
	resolver     identityResolver
	stopCh       chan struct{}
	doneCh       chan struct{}
	stopOnce     sync.Once
	dropped      int64
}

var (
	globalTracker *Tracker
	trackerMu     sync.RWMutex
)

func newTracker(resolver identityResolver) *Tracker {
	if resolver == nil {
		resolver = newTenantIdentityResolver()
	}
	return &Tracker{
		ch:           make(chan UsageEvent, channelBufferSize),
		dailyBuf:     make(map[dailyKey]*dailyAgg),
		userBuf:      make(map[userDailyKey]*userDailyAgg),
		endpointBuf:  make(map[endpointDailyKey]*endpointDailyAgg),
		lastUserSeen: make(map[userDailyKey]time.Time),
		lastFeatSeen: make(map[dailyKey]time.Time),
		resolver:     resolver,
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
}

// InitTracker starts the global usage analytics background worker.
func InitTracker() {
	trackerMu.Lock()
	defer trackerMu.Unlock()
	if globalTracker != nil {
		return
	}
	t := newTracker(nil)
	globalTracker = t
	go t.run()
	log.Println("[Analytics] Zero-lag usage tracker initialized")
}

// StopTracker flushes pending aggregates and stops the global tracker.
func StopTracker() {
	trackerMu.Lock()
	t := globalTracker
	globalTracker = nil
	trackerMu.Unlock()
	if t == nil {
		return
	}
	t.stopOnce.Do(func() {
		close(t.stopCh)
	})
	select {
	case <-t.doneCh:
	case <-time.After(5 * time.Second):
		log.Println("[Analytics] Timed out waiting for tracker flush on shutdown")
	}
}

// Track enqueues an event into the bounded buffer without blocking.
func Track(ev UsageEvent) {
	if ev.SchoolID == "" || ev.UserID <= 0 || ev.FeatureCode == "" {
		return
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now()
	}

	trackerMu.RLock()
	t := globalTracker
	trackerMu.RUnlock()
	if t == nil {
		return
	}

	select {
	case t.ch <- ev:
	default:
		atomic.AddInt64(&t.dropped, 1)
	}
}

// TrackLogin enqueues a LOGIN usage event.
func TrackLogin(schoolID string, userID int, role string) {
	Track(UsageEvent{
		SchoolID:    schoolID,
		UserID:      userID,
		Role:        role,
		FeatureCode: "LOGIN",
		OccurredAt:  time.Now(),
	})
}

func (t *Tracker) run() {
	defer close(t.doneCh)
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()

	for {
		select {
		case ev := <-t.ch:
			t.processEvent(ev)
			if len(t.dailyBuf) >= maxBatchBuffer {
				t.flush()
			}
		case <-ticker.C:
			t.flush()
		case <-t.stopCh:
			// Drain remaining queued events before final flush
			for {
				select {
				case ev := <-t.ch:
					t.processEvent(ev)
				default:
					t.flush()
					return
				}
			}
		}
	}
}

func (t *Tracker) resolveTargets(ev UsageEvent, role string) []attrTarget {
	switch role {
	case "STUDENT":
		children := t.resolver.resolveUserChildren(ev.SchoolID, ev.UserID, "STUDENT")
		if len(children) > 0 {
			return []attrTarget{{studentID: children[0].StudentID, classID: children[0].ClassID}}
		}
		if ev.TargetClassID > 0 {
			return []attrTarget{{studentID: 0, classID: ev.TargetClassID}}
		}
		return []attrTarget{{studentID: 0, classID: 0}}

	case "PARENT":
		children := t.resolver.resolveUserChildren(ev.SchoolID, ev.UserID, "PARENT")
		if len(children) == 0 {
			if ev.TargetClassID > 0 || ev.TargetStudentID > 0 {
				return []attrTarget{{studentID: 0, classID: ev.TargetClassID}}
			}
			return []attrTarget{{studentID: 0, classID: 0}}
		}
		var selected []studentClassRef
		if ev.TargetStudentID > 0 {
			for _, c := range children {
				if c.StudentID == ev.TargetStudentID || (c.UserID > 0 && c.UserID == ev.TargetStudentID) {
					selected = append(selected, c)
				}
			}
		}
		// General endpoints or non-specific child views attribute to ALL linked children.
		if len(selected) == 0 {
			selected = children
		}
		targets := make([]attrTarget, 0, len(selected))
		seen := make(map[attrTarget]struct{}, len(selected))
		for _, c := range selected {
			tgt := attrTarget{studentID: c.StudentID, classID: c.ClassID}
			if _, ok := seen[tgt]; !ok {
				seen[tgt] = struct{}{}
				targets = append(targets, tgt)
			}
		}
		return targets

	default:
		if ev.TargetStudentID > 0 {
			if ref, ok := t.resolver.resolveTargetStudent(ev.SchoolID, ev.TargetStudentID); ok {
				cid := ref.ClassID
				if cid == 0 && ev.TargetClassID > 0 {
					cid = ev.TargetClassID
				}
				return []attrTarget{{studentID: ref.StudentID, classID: cid}}
			}
		}
		if ev.TargetClassID > 0 {
			return []attrTarget{{studentID: 0, classID: ev.TargetClassID}}
		}
		return []attrTarget{{studentID: 0, classID: 0}}
	}
}

func (t *Tracker) processEvent(ev UsageEvent) {
	role := strings.ToUpper(strings.TrimSpace(ev.Role))
	if role == "" {
		role = "UNKNOWN"
	}
	if ev.SchoolID == "" || ev.UserID <= 0 || ev.FeatureCode == "" {
		return
	}

	tsLocal := ev.OccurredAt.In(tashkentLoc)
	tsUTC := ev.OccurredAt.UTC()
	actDate := tsLocal.Format("2006-01-02")

	// 1. User daily summary (strictly 1 row per user per day regardless of parent child count)
	uk := userDailyKey{
		SchoolID:     ev.SchoolID,
		ActivityDate: actDate,
		UserID:       ev.UserID,
	}
	prevUserTS, hasPrevUser := t.lastUserSeen[uk]
	isNewSession := !hasPrevUser || tsLocal.Sub(prevUserTS) >= sessionGap
	t.lastUserSeen[uk] = tsLocal

	ua, ok := t.userBuf[uk]
	if !ok {
		ua = &userDailyAgg{
			UserRole:    role,
			FirstSeenAt: tsUTC,
			LastSeenAt:  tsUTC,
		}
		t.userBuf[uk] = ua
	}
	ua.UserRole = role
	ua.RequestCount++
	if isNewSession {
		ua.SessionCount++
	}
	if tsUTC.Before(ua.FirstSeenAt) {
		ua.FirstSeenAt = tsUTC
	}
	if tsUTC.After(ua.LastSeenAt) {
		ua.LastSeenAt = tsUTC
	}

	// 2. Detailed stats broken down by class, student, and feature
	targets := t.resolveTargets(ev, role)
	for _, tgt := range targets {
		dk := dailyKey{
			SchoolID:     ev.SchoolID,
			ActivityDate: actDate,
			UserID:       ev.UserID,
			ClassID:      tgt.classID,
			StudentID:    tgt.studentID,
			FeatureCode:  ev.FeatureCode,
		}
		prevFeatTS, hasPrevFeat := t.lastFeatSeen[dk]
		isNewFeatVisit := !hasPrevFeat || tsLocal.Sub(prevFeatTS) >= sessionGap
		t.lastFeatSeen[dk] = tsLocal

		da, ok := t.dailyBuf[dk]
		if !ok {
			da = &dailyAgg{
				UserRole:    role,
				FirstSeenAt: tsUTC,
				LastSeenAt:  tsUTC,
			}
			t.dailyBuf[dk] = da
		}
		da.UserRole = role
		da.RequestCount++
		if isNewFeatVisit {
			da.VisitCount++
		}
		if tsUTC.Before(da.FirstSeenAt) {
			da.FirstSeenAt = tsUTC
		}
		if tsUTC.After(da.LastSeenAt) {
			da.LastSeenAt = tsUTC
		}
	}

	// 3. Per-user daily endpoint breakdown (when HTTP method & route path are provided)
	method := strings.ToUpper(strings.TrimSpace(ev.Method))
	routePath := strings.TrimSpace(ev.RoutePath)
	if method != "" && routePath != "" {
		if len(method) > 10 {
			method = method[:10]
		}
		if len(routePath) > 180 {
			routePath = routePath[:180]
		}
		ek := endpointDailyKey{
			SchoolID:     ev.SchoolID,
			ActivityDate: actDate,
			UserID:       ev.UserID,
			Method:       method,
			RoutePath:    routePath,
		}
		ea, ok := t.endpointBuf[ek]
		if !ok {
			ea = &endpointDailyAgg{
				UserRole:    role,
				FeatureCode: ev.FeatureCode,
				FirstSeenAt: tsUTC,
				LastSeenAt:  tsUTC,
			}
			t.endpointBuf[ek] = ea
		}
		ea.UserRole = role
		ea.FeatureCode = ev.FeatureCode
		ea.RequestCount++
		if tsUTC.Before(ea.FirstSeenAt) {
			ea.FirstSeenAt = tsUTC
		}
		if tsUTC.After(ea.LastSeenAt) {
			ea.LastSeenAt = tsUTC
		}
	}
}

func (t *Tracker) flush() {
	nowLocal := time.Now().In(tashkentLoc)
	for k, ts := range t.lastUserSeen {
		if nowLocal.Sub(ts) > pruneHorizon {
			delete(t.lastUserSeen, k)
		}
	}
	for k, ts := range t.lastFeatSeen {
		if nowLocal.Sub(ts) > pruneHorizon {
			delete(t.lastFeatSeen, k)
		}
	}

	if len(t.dailyBuf) == 0 && len(t.userBuf) == 0 && len(t.endpointBuf) == 0 {
		return
	}

	dailySnap := t.dailyBuf
	userSnap := t.userBuf
	endpointSnap := t.endpointBuf
	t.dailyBuf = make(map[dailyKey]*dailyAgg)
	t.userBuf = make(map[userDailyKey]*userDailyAgg)
	t.endpointBuf = make(map[endpointDailyKey]*endpointDailyAgg)

	if db.CentralDB == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := flushUserDaily(ctx, userSnap); err != nil {
		log.Printf("[Analytics] Failed to flush usage_user_daily (%d rows): %v", len(userSnap), err)
	}
	if err := flushDailyStats(ctx, dailySnap); err != nil {
		log.Printf("[Analytics] Failed to flush usage_daily_stats (%d rows): %v", len(dailySnap), err)
	}
	if err := flushEndpointDaily(ctx, endpointSnap); err != nil {
		log.Printf("[Analytics] Failed to flush usage_user_endpoint_daily (%d rows): %v", len(endpointSnap), err)
	}
}

func flushUserDaily(ctx context.Context, snap map[userDailyKey]*userDailyAgg) error {
	if len(snap) == 0 {
		return nil
	}
	type item struct {
		k userDailyKey
		v *userDailyAgg
	}
	items := make([]item, 0, len(snap))
	for k, v := range snap {
		items = append(items, item{k: k, v: v})
	}

	for start := 0; start < len(items); start += upsertChunkSize {
		end := start + upsertChunkSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]

		var sb strings.Builder
		sb.WriteString(`INSERT INTO usage_user_daily (school_id, activity_date, user_id, user_role, session_count, request_count, first_seen_at, last_seen_at) VALUES `)
		args := make([]interface{}, 0, len(chunk)*8)
		for i, it := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			base := i * 8
			sb.WriteString(fmt.Sprintf("($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8))
			args = append(args, it.k.SchoolID, it.k.ActivityDate, it.k.UserID, it.v.UserRole,
				it.v.SessionCount, it.v.RequestCount, it.v.FirstSeenAt, it.v.LastSeenAt)
		}
		sb.WriteString(` ON CONFLICT (school_id, activity_date, user_id) DO UPDATE SET
			user_role = EXCLUDED.user_role,
			session_count = usage_user_daily.session_count + EXCLUDED.session_count,
			request_count = usage_user_daily.request_count + EXCLUDED.request_count,
			first_seen_at = LEAST(usage_user_daily.first_seen_at, EXCLUDED.first_seen_at),
			last_seen_at = GREATEST(usage_user_daily.last_seen_at, EXCLUDED.last_seen_at)`)

		if _, err := db.CentralDB.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

func flushDailyStats(ctx context.Context, snap map[dailyKey]*dailyAgg) error {
	if len(snap) == 0 {
		return nil
	}
	type item struct {
		k dailyKey
		v *dailyAgg
	}
	items := make([]item, 0, len(snap))
	for k, v := range snap {
		items = append(items, item{k: k, v: v})
	}

	for start := 0; start < len(items); start += upsertChunkSize {
		end := start + upsertChunkSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]

		var sb strings.Builder
		sb.WriteString(`INSERT INTO usage_daily_stats (school_id, activity_date, user_id, user_role, class_id, student_id, feature_code, request_count, visit_count, first_seen_at, last_seen_at) VALUES `)
		args := make([]interface{}, 0, len(chunk)*11)
		for i, it := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			base := i * 11
			sb.WriteString(fmt.Sprintf("($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8, base+9, base+10, base+11))
			args = append(args, it.k.SchoolID, it.k.ActivityDate, it.k.UserID, it.v.UserRole,
				it.k.ClassID, it.k.StudentID, it.k.FeatureCode, it.v.RequestCount, it.v.VisitCount,
				it.v.FirstSeenAt, it.v.LastSeenAt)
		}
		sb.WriteString(` ON CONFLICT (school_id, activity_date, user_id, class_id, student_id, feature_code) DO UPDATE SET
			user_role = EXCLUDED.user_role,
			request_count = usage_daily_stats.request_count + EXCLUDED.request_count,
			visit_count = usage_daily_stats.visit_count + EXCLUDED.visit_count,
			first_seen_at = LEAST(usage_daily_stats.first_seen_at, EXCLUDED.first_seen_at),
			last_seen_at = GREATEST(usage_daily_stats.last_seen_at, EXCLUDED.last_seen_at)`)

		if _, err := db.CentralDB.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

var ensureEndpointTableOnce sync.Once

func ensureEndpointTable(ctx context.Context) {
	ensureEndpointTableOnce.Do(func() {
		if db.CentralDB == nil {
			return
		}
		_, _ = db.CentralDB.ExecContext(ctx, `
			CREATE TABLE IF NOT EXISTS usage_user_endpoint_daily (
				school_id UUID NOT NULL REFERENCES schools(id) ON DELETE CASCADE,
				activity_date DATE NOT NULL,
				user_id INTEGER NOT NULL,
				user_role VARCHAR(32) NOT NULL,
				feature_code VARCHAR(40) NOT NULL,
				http_method VARCHAR(10) NOT NULL,
				route_path VARCHAR(180) NOT NULL,
				request_count INTEGER NOT NULL DEFAULT 0,
				first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
				last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
				PRIMARY KEY (school_id, activity_date, user_id, http_method, route_path)
			);
			CREATE INDEX IF NOT EXISTS idx_usage_endpoint_daily_lookup
				ON usage_user_endpoint_daily (school_id, activity_date, user_id);
		`)
	})
}

func flushEndpointDaily(ctx context.Context, snap map[endpointDailyKey]*endpointDailyAgg) error {
	if len(snap) == 0 {
		return nil
	}
	ensureEndpointTable(ctx)

	type item struct {
		k endpointDailyKey
		v *endpointDailyAgg
	}
	items := make([]item, 0, len(snap))
	for k, v := range snap {
		items = append(items, item{k: k, v: v})
	}

	for start := 0; start < len(items); start += upsertChunkSize {
		end := start + upsertChunkSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]

		var sb strings.Builder
		sb.WriteString(`INSERT INTO usage_user_endpoint_daily (school_id, activity_date, user_id, user_role, feature_code, http_method, route_path, request_count, first_seen_at, last_seen_at) VALUES `)
		args := make([]interface{}, 0, len(chunk)*10)
		for i, it := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			base := i * 10
			sb.WriteString(fmt.Sprintf("($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8, base+9, base+10))
			args = append(args, it.k.SchoolID, it.k.ActivityDate, it.k.UserID, it.v.UserRole,
				it.v.FeatureCode, it.k.Method, it.k.RoutePath, it.v.RequestCount,
				it.v.FirstSeenAt, it.v.LastSeenAt)
		}
		sb.WriteString(` ON CONFLICT (school_id, activity_date, user_id, http_method, route_path) DO UPDATE SET
			user_role = EXCLUDED.user_role,
			feature_code = EXCLUDED.feature_code,
			request_count = usage_user_endpoint_daily.request_count + EXCLUDED.request_count,
			first_seen_at = LEAST(usage_user_endpoint_daily.first_seen_at, EXCLUDED.first_seen_at),
			last_seen_at = GREATEST(usage_user_endpoint_daily.last_seen_at, EXCLUDED.last_seen_at)`)

		if _, err := db.CentralDB.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
	}
	return nil
}
