package handlers

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/farzandim/backend/internal/db"
	"github.com/farzandim/backend/internal/middleware"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

func TestInitialParentPasswordRule(t *testing.T) {
	for _, tc := range []struct {
		role, password string
		reset, want    bool
	}{
		{"PARENT", "123456", true, true},
		{"PARENT", "123456", false, false}, // the parent already chose a password
		{"PARENT", "123", true, false},
		{"MAIN_TEACHER", "123456", true, false},
		{"ADMIN", "123456", true, false},
	} {
		if got := canUseInitialParentPassword(tc.role, tc.password, tc.reset); got != tc.want {
			t.Errorf("%+v: got %v", tc, got)
		}
	}
}

// Replays the December 2026 attacks over HTTP. Needs a throwaway PostgreSQL server:
// TEST_PG_ROOT_URL=postgres://test@127.0.0.1:55433/postgres?sslmode=disable
func TestAccessSecurity(t *testing.T) {
	root := os.Getenv("TEST_PG_ROOT_URL")
	if root == "" {
		t.Skip("TEST_PG_ROOT_URL is not set")
	}
	gin.SetMode(gin.TestMode)
	t.Chdir("../..") // migrations are loaded relative to the project root

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	central, err := sql.Open("postgres", root)
	must(err)
	db.CentralDB = central
	db.InitTenantManager()
	db.MigrateCentralDB()
	name := "sectest " + strconv.FormatInt(time.Now().UnixNano(), 36)
	conn, err := db.TenantConnManager.CreateAndMigrateTenantDB(root, "", name)
	must(err)
	var school string
	must(central.QueryRow("INSERT INTO schools (id, name, db_connection_string) VALUES (gen_random_uuid(), $1, $2) RETURNING id", name, conn).Scan(&school))
	tdb, err := db.TenantConnManager.GetTenantDB(school)
	must(err)

	addUser := func(role, passport, password string, reset bool) int {
		t.Helper()
		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
		must(err)
		var id int
		must(tdb.QueryRow(`INSERT INTO users (first_name, last_name, passport, document_no, password_hash, role_id, password_reset_required)
			VALUES ('Test', $1, $2, $2, $3, (SELECT id FROM roles WHERE name = $4), $5) RETURNING id`,
			passport, passport, string(hash), role, reset).Scan(&id))
		return id
	}
	addClass := func(n string) (id int) {
		t.Helper()
		must(tdb.QueryRow("INSERT INTO classes (name) VALUES ($1) RETURNING id", n).Scan(&id))
		return
	}
	addStudent := func(class int, doc string) (userID, studentID int) {
		t.Helper()
		userID = addUser("STUDENT", doc, "student-pass", false)
		must(tdb.QueryRow("INSERT INTO students (user_id, class_id) VALUES ($1, $2) RETURNING id", userID, class).Scan(&studentID))
		return
	}

	own, other := addClass("5-A"), addClass("6-B")
	ownUser, ownStudent := addStudent(own, "ST0000001")
	otherUser, _ := addStudent(other, "ST0000002")
	admin := addUser("ADMIN", "AA0000001", "admin-pass", false)
	teacher := addUser("MAIN_TEACHER", "AA0000002", "teacher-pass", false)
	_, err = tdb.Exec("INSERT INTO class_teachers (class_id, teacher_id, is_main_teacher) VALUES ($1, $2, true)", own, teacher)
	must(err)
	active := addUser("PARENT", "PP0000001", "own-secret", false)
	addUser("PARENT", "PP0000002", "random-generated", true)

	const secret = "test-secret"
	auth, imp, par := NewAuthHandler(secret), &ImportHandler{}, &ParentHandler{}
	r := gin.New()
	pub := r.Group("/api/schools", middleware.TenantMiddleware())
	pub.POST("/login", auth.LoginTenantUser)
	r.POST("/refresh", auth.RefreshToken)
	sec := r.Group("/api/schools", middleware.AuthMiddleware(secret), middleware.TenantMiddleware())
	sec.GET("/users", imp.ListUsers)
	sec.GET("/admin-only", middleware.RequireRole("ADMIN"), func(c *gin.Context) { c.Status(200) })
	sec.POST("/students/:id/parents", par.CreateAndLinkParent)

	call := func(method, path, token string, body any) (int, []byte) {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-School-ID", school)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.Bytes()
	}
	login := func(doc, pass string) (int, []byte) {
		return call("POST", "/api/schools/login", "", gin.H{"document_no": doc, "password": pass})
	}
	token := func(id int, role, kind string) string {
		tok, err := auth.generateJWT(strconv.Itoa(id), role, school, kind, time.Hour)
		must(err)
		return tok
	}

	t.Run("password bypass is closed for active parents", func(t *testing.T) {
		for _, p := range []string{"123", "123456"} {
			if code, b := login("PP0000001", p); code == 200 {
				t.Errorf("%s: %d %s", p, code, b)
			}
		}
		if code, b := login("PP0000001", "own-secret"); code != 200 {
			t.Errorf("own password must still work: %d %s", code, b)
		}
	})
	t.Run("initial password works for a new parent and asks for a change", func(t *testing.T) {
		code, b := login("PP0000002", "123456")
		if code != 200 || !bytes.Contains(b, []byte(`"password_reset_required":true`)) {
			t.Errorf("%d %s", code, b)
		}
	})
	t.Run("added parent gets 123456 and no code", func(t *testing.T) {
		code, b := call("POST", "/api/schools/students/"+strconv.Itoa(ownStudent)+"/parents", token(teacher, "MAIN_TEACHER", "access"),
			gin.H{"first_name": "Yangi", "last_name": "Vasiy", "passport": "PP0000003", "phone": "+998900000003"})
		if code != http.StatusCreated || bytes.Contains(b, []byte("access_code")) {
			t.Fatalf("%d %s", code, b)
		}
		if code, b := login("PP0000003", "123456"); code != 200 {
			t.Errorf("login: %d %s", code, b)
		}
	})
	t.Run("teacher sees only own classes", func(t *testing.T) {
		tok := token(teacher, "MAIN_TEACHER", "access")
		for _, q := range []string{"", "?role=STUDENT", "?role=ADMIN", "?role=MAIN_TEACHER", "?role=PARENT", "?role=X", "?class_id=" + strconv.Itoa(other), "?role=STUDENT&class_id=" + strconv.Itoa(other), "?class_id=abc", "?status=all"} {
			code, b := call("GET", "/api/schools/users"+q, tok, nil)
			if code != 200 {
				t.Errorf("%q: %d %s", q, code, b)
				continue
			}
			var users []struct {
				ID int `json:"id"`
			}
			must(json.Unmarshal(b, &users))
			for _, u := range users {
				if u.ID == otherUser || u.ID == admin || u.ID == active {
					t.Errorf("%q leaked user %d", q, u.ID)
				}
			}
		}
		_, b := call("GET", "/api/schools/users?role=STUDENT&class_id="+strconv.Itoa(own), tok, nil)
		if !bytes.Contains(b, []byte(`"id":`+strconv.Itoa(ownUser))) {
			t.Errorf("own class must stay visible: %s", b)
		}
		_, b = call("GET", "/api/schools/users", token(admin, "ADMIN", "access"), nil)
		if !bytes.Contains(b, []byte("ST0000002")) {
			t.Errorf("admin must see everyone: %s", b)
		}
	})
	t.Run("role comes from the database, not the token", func(t *testing.T) {
		if code, _ := call("GET", "/api/schools/admin-only", token(admin, "ADMIN", "access"), nil); code != 200 {
			t.Errorf("real admin: %d", code)
		}
		if code, _ := call("GET", "/api/schools/admin-only", token(teacher, "ADMIN", "access"), nil); code != 403 {
			t.Errorf("demoted admin with an old token: %d", code)
		}
		code, b := call("POST", "/refresh", "", gin.H{"refresh_token": token(teacher, "ADMIN", "refresh")})
		var res struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(b, &res)
		claims := &middleware.Claims{}
		if code != 200 || !parseTestClaims(res.Token, secret, claims) || claims.Role != "MAIN_TEACHER" {
			t.Errorf("refresh kept the old role: %d %q", code, claims.Role)
		}
		_, err := tdb.Exec("UPDATE users SET is_deleted = true WHERE id = $1", teacher)
		must(err)
		if code, _ := call("GET", "/api/schools/users", token(teacher, "MAIN_TEACHER", "access"), nil); code != 401 {
			t.Errorf("deleted user: %d", code)
		}
	})
}

func parseTestClaims(token, secret string, claims *middleware.Claims) bool {
	_, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (interface{}, error) { return []byte(secret), nil })
	return err == nil
}
