package analytics

import (
	"sync/atomic"
	"testing"
	"time"
)

type mockIdentityResolver struct {
	children map[int][]studentClassRef
	students map[int]studentClassRef
}

func (m *mockIdentityResolver) resolveUserChildren(_ string, userID int, _ string) []studentClassRef {
	return m.children[userID]
}

func (m *mockIdentityResolver) resolveTargetStudent(_ string, studentOrUserID int) (studentClassRef, bool) {
	ref, ok := m.students[studentOrUserID]
	return ref, ok
}

func TestClassifyRoute(t *testing.T) {
	cases := []struct {
		method string
		path   string
		want   string
	}{
		{"GET", "/api/schools/ping", ""},
		{"POST", "/api/schools/refresh", ""},
		{"GET", "/api/schools/comments/unread-count", ""},
		{"GET", "/api/schools/admin/ai-reports/active-job", ""},
		{"GET", "/api/schools/admin/ai-reports/jobs/:id", ""},
		{"POST", "/api/schools/login", "LOGIN"},
		{"POST", "/api/schools/parent-access/redeem", "LOGIN"},
		{"POST", "/api/schools/grades/:id/comments", "COMMENTS_FEEDBACK"},
		{"GET", "/api/schools/menu/comments", "COMMENTS_FEEDBACK"},
		{"GET", "/api/schools/comments/feed", "COMMENTS_FEEDBACK"},
		{"GET", "/api/schools/grades", "GRADES_JOURNAL"},
		{"POST", "/api/schools/grades/batch", "GRADES_JOURNAL"},
		{"GET", "/api/schools/classes/:id/journal-adjacent", "GRADES_JOURNAL"},
		{"GET", "/api/schools/classes/:id/schedule", "SCHEDULE"},
		{"GET", "/api/schools/teachers/today-lessons", "SCHEDULE"},
		{"GET", "/api/schools/parent/gate-attendance", "GATE_ATTENDANCE"},
		{"GET", "/api/schools/qorovul/live-gate", "GATE_ATTENDANCE"},
		{"GET", "/api/schools/menu", "MENU"},
		{"GET", "/api/schools/announcements", "ANNOUNCEMENTS"},
		{"POST", "/api/schools/announcements/:id/vote", "ANNOUNCEMENTS"},
		{"GET", "/api/schools/students/:id/balance/history", "FINANCE_BALANCE"},
		{"GET", "/api/schools/books", "LIBRARY_READING"},
		{"GET", "/api/schools/student/reading-assignments", "LIBRARY_READING"},
		{"GET", "/api/schools/clubs", "CLUBS"},
		{"GET", "/api/schools/student/club-grades", "CLUBS"},
		{"GET", "/api/schools/parent/ai-reports", "AI_REPORTS"},
		{"GET", "/api/schools/lesson-plans", "LESSON_PLANS"},
		{"GET", "/api/schools/dashboard/stats", "DASHBOARD_ADMIN"},
		{"GET", "/api/schools/classes", "DASHBOARD_ADMIN"},
	}

	for _, tc := range cases {
		got := ClassifyRoute(tc.method, tc.path)
		if got != tc.want {
			t.Errorf("ClassifyRoute(%q, %q) = %q, want %q", tc.method, tc.path, got, tc.want)
		}
	}
}

func TestTrackerSessionGapAndBursts(t *testing.T) {
	tr := newTracker(&mockIdentityResolver{
		students: map[int]studentClassRef{},
	})

	schoolID := "11111111-1111-1111-1111-111111111111"
	t0 := time.Date(2026, 12, 15, 9, 0, 0, 0, tashkentLoc)

	// 3 requests in rapid burst within 5 minutes -> 1 session / 1 visit, 3 requests
	tr.processEvent(UsageEvent{SchoolID: schoolID, UserID: 42, Role: "ADMIN", FeatureCode: "GRADES_JOURNAL", TargetClassID: 3, OccurredAt: t0})
	tr.processEvent(UsageEvent{SchoolID: schoolID, UserID: 42, Role: "ADMIN", FeatureCode: "GRADES_JOURNAL", TargetClassID: 3, OccurredAt: t0.Add(2 * time.Minute)})
	tr.processEvent(UsageEvent{SchoolID: schoolID, UserID: 42, Role: "ADMIN", FeatureCode: "GRADES_JOURNAL", TargetClassID: 3, OccurredAt: t0.Add(5 * time.Minute)})

	uk := userDailyKey{SchoolID: schoolID, ActivityDate: "2026-12-15", UserID: 42}
	ua := tr.userBuf[uk]
	if ua == nil || ua.SessionCount != 1 || ua.RequestCount != 3 {
		t.Fatalf("after burst: got userBuf=%+v, want SessionCount=1 RequestCount=3", ua)
	}

	dk := dailyKey{SchoolID: schoolID, ActivityDate: "2026-12-15", UserID: 42, ClassID: 3, StudentID: 0, FeatureCode: "GRADES_JOURNAL"}
	da := tr.dailyBuf[dk]
	if da == nil || da.VisitCount != 1 || da.RequestCount != 3 {
		t.Fatalf("after burst: got dailyBuf=%+v, want VisitCount=1 RequestCount=3", da)
	}

	// 4th request 25 minutes later (>= 20m gap after 09:05) -> increments session & visit to 2
	tr.processEvent(UsageEvent{SchoolID: schoolID, UserID: 42, Role: "ADMIN", FeatureCode: "GRADES_JOURNAL", TargetClassID: 3, OccurredAt: t0.Add(30 * time.Minute)})

	if ua.SessionCount != 2 || ua.RequestCount != 4 {
		t.Fatalf("after gap: got userBuf=%+v, want SessionCount=2 RequestCount=4", ua)
	}
	if da.VisitCount != 2 || da.RequestCount != 4 {
		t.Fatalf("after gap: got dailyBuf=%+v, want VisitCount=2 RequestCount=4", da)
	}
}

func TestTrackerParentAllChildrenAndDeduplication(t *testing.T) {
	resolver := &mockIdentityResolver{
		children: map[int][]studentClassRef{
			77: {
				{StudentID: 101, UserID: 501, ClassID: 5},
				{StudentID: 102, UserID: 502, ClassID: 7},
			},
		},
	}
	tr := newTracker(resolver)
	schoolID := "22222222-2222-2222-2222-222222222222"
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, tashkentLoc)

	// General endpoint (MENU) attributes to BOTH linked children, but counts 1 user session
	tr.processEvent(UsageEvent{
		SchoolID:    schoolID,
		UserID:      77,
		Role:        "PARENT",
		FeatureCode: "MENU",
		OccurredAt:  t0,
	})

	uk := userDailyKey{SchoolID: schoolID, ActivityDate: "2026-12-15", UserID: 77}
	ua := tr.userBuf[uk]
	if ua == nil || ua.SessionCount != 1 || ua.RequestCount != 1 {
		t.Fatalf("userBuf = %+v, want SessionCount=1 RequestCount=1", ua)
	}

	k1 := dailyKey{SchoolID: schoolID, ActivityDate: "2026-12-15", UserID: 77, ClassID: 5, StudentID: 101, FeatureCode: "MENU"}
	k2 := dailyKey{SchoolID: schoolID, ActivityDate: "2026-12-15", UserID: 77, ClassID: 7, StudentID: 102, FeatureCode: "MENU"}
	if tr.dailyBuf[k1] == nil || tr.dailyBuf[k1].VisitCount != 1 {
		t.Fatalf("expected child 101 MENU row, got %+v", tr.dailyBuf[k1])
	}
	if tr.dailyBuf[k2] == nil || tr.dailyBuf[k2].VisitCount != 1 {
		t.Fatalf("expected child 102 MENU row, got %+v", tr.dailyBuf[k2])
	}

	// Targeted endpoint (GRADES_JOURNAL for student 102) attributes ONLY to student 102
	tr.processEvent(UsageEvent{
		SchoolID:        schoolID,
		UserID:          77,
		Role:            "PARENT",
		FeatureCode:     "GRADES_JOURNAL",
		TargetStudentID: 102,
		OccurredAt:      t0.Add(3 * time.Minute),
	})

	if ua.SessionCount != 1 || ua.RequestCount != 2 {
		t.Fatalf("after targeted request: userBuf = %+v, want SessionCount=1 RequestCount=2", ua)
	}
	gk1 := dailyKey{SchoolID: schoolID, ActivityDate: "2026-12-15", UserID: 77, ClassID: 5, StudentID: 101, FeatureCode: "GRADES_JOURNAL"}
	gk2 := dailyKey{SchoolID: schoolID, ActivityDate: "2026-12-15", UserID: 77, ClassID: 7, StudentID: 102, FeatureCode: "GRADES_JOURNAL"}
	if tr.dailyBuf[gk1] != nil {
		t.Fatalf("did not expect child 101 GRADES_JOURNAL row, got %+v", tr.dailyBuf[gk1])
	}
	if tr.dailyBuf[gk2] == nil || tr.dailyBuf[gk2].VisitCount != 1 {
		t.Fatalf("expected child 102 GRADES_JOURNAL row, got %+v", tr.dailyBuf[gk2])
	}
}

func TestTrackerNonBlockingFullChannel(t *testing.T) {
	tr := newTracker(&mockIdentityResolver{})
	// Fill channel completely without starting consumer goroutine
	for i := 0; i < channelBufferSize; i++ {
		tr.ch <- UsageEvent{SchoolID: "s1", UserID: 1, Role: "ADMIN", FeatureCode: "MENU", OccurredAt: time.Now()}
	}

	trackerMu.Lock()
	prev := globalTracker
	globalTracker = tr
	trackerMu.Unlock()
	defer func() {
		trackerMu.Lock()
		globalTracker = prev
		trackerMu.Unlock()
	}()

	done := make(chan struct{})
	go func() {
		Track(UsageEvent{SchoolID: "s1", UserID: 2, Role: "PARENT", FeatureCode: "MENU", OccurredAt: time.Now()})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Track blocked when channel was full")
	}

	if got := atomic.LoadInt64(&tr.dropped); got != 1 {
		t.Fatalf("dropped = %d, want 1", got)
	}
}
