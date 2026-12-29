package middleware

import (
	"strconv"
	"strings"
	"time"

	"github.com/farzandim/backend/internal/analytics"
	"github.com/gin-gonic/gin"
)

// UsageTrackerMiddleware non-blockingly records successful tenant API usage
// into the asynchronous analytics aggregator without adding DB latency.
func UsageTrackerMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()

		if c.Writer.Status() >= 400 {
			return
		}

		fullPath := c.FullPath()
		feature := analytics.ClassifyRoute(c.Request.Method, fullPath)
		if feature == "" {
			return
		}

		schoolID := c.GetString("currentSchoolID")
		if schoolID == "" {
			schoolID = c.GetString("schoolID")
		}
		if schoolID == "" {
			return
		}

		userID, err := strconv.Atoi(strings.TrimSpace(c.GetString("userID")))
		if err != nil || userID <= 0 {
			return
		}

		role := c.GetString("role")

		var targetClassID int
		if raw := strings.TrimSpace(c.Query("class_id")); raw != "" {
			if id, err := strconv.Atoi(raw); err == nil && id > 0 {
				targetClassID = id
			}
		} else if strings.HasPrefix(fullPath, "/api/schools/classes/:id") {
			if id, err := strconv.Atoi(strings.TrimSpace(c.Param("id"))); err == nil && id > 0 {
				targetClassID = id
			}
		}

		var targetStudentID int
		if raw := strings.TrimSpace(c.Query("student_id")); raw != "" {
			if id, err := strconv.Atoi(raw); err == nil && id > 0 {
				targetStudentID = id
			}
		} else if raw := strings.TrimSpace(c.Param("student_id")); raw != "" {
			if id, err := strconv.Atoi(raw); err == nil && id > 0 {
				targetStudentID = id
			}
		} else if strings.HasPrefix(fullPath, "/api/schools/students/:id") {
			if id, err := strconv.Atoi(strings.TrimSpace(c.Param("id"))); err == nil && id > 0 {
				targetStudentID = id
			}
		}

		analytics.Track(analytics.UsageEvent{
			SchoolID:        schoolID,
			UserID:          userID,
			Role:            role,
			FeatureCode:     feature,
			Method:          c.Request.Method,
			RoutePath:       fullPath,
			TargetClassID:   targetClassID,
			TargetStudentID: targetStudentID,
			OccurredAt:      time.Now(),
		})
	}
}
