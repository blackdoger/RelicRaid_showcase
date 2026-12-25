package auth

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func checkRegisterResponse(t *testing.T, db *sql.DB, body string, status int, want string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	RegisterHandler(db).ServeHTTP(w, r)
	res := w.Result()
	defer res.Body.Close()
	if got := res.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	if got := strings.TrimSpace(w.Body.String()); res.StatusCode != status || got != want {
		t.Errorf("got %d %s, want %d %s", res.StatusCode, got, status, want)
	}
}

func TestRegisterHandlerBody(t *testing.T) {
	// 用空用户名区分请求通过解析后的业务校验和解码失败，无需访问数据库。
	const body = `{"username":"","password":"valid123"}`
	atLimit := body + strings.Repeat(" ", 4096-len(body))
	for _, tc := range []struct{ name, input, want string }{
		{"empty", "", "invalid_request"},
		{"second_object", body + `{}`, "invalid_request"},
		{"trailing_garbage", body + `xyz`, "invalid_request"},
		{"trailing_whitespace", body + "\r\n\t ", "invalid_username"},
		{"exactly_4096", atLimit, "invalid_username"},
		{"extra_space_4097", atLimit + " ", "invalid_request"},
		{"oversized_first_value", `{"username":"` + strings.Repeat("a", 4096) + `"}`, "invalid_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkRegisterResponse(t, nil, tc.input, 400, fmt.Sprintf(`{"error":%q}`, tc.want))
		})
	}
}

func TestRegisterHandlerErrors(t *testing.T) {
	// 关闭连接池，让合法输入走到数据库错误分支，不需要启动 MySQL。
	db, err := sql.Open("mysql", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"invalid_request", `{"username":`, 400},
		{"invalid_username", `{"username":"","password":"valid123"}`, 400},
		{"invalid_password", `{"username":"alice","password":"short"}`, 400},
		{"internal_error", `{"username":"alice","password":"valid123"}`, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkRegisterResponse(t, db, tc.body, tc.status, fmt.Sprintf(`{"error":%q}`, tc.name))
		})
	}
}

func TestRegisterHandlerWithDB(t *testing.T) {
	db, name := accountFixture(t)
	body := fmt.Sprintf(`{"username":%q,"password":"valid123"}`, name)
	t.Run("created", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		RegisterHandler(db).ServeHTTP(w, r)
		var id int64
		if err := db.QueryRowContext(t.Context(), "SELECT player_id FROM accounts WHERE username = ?", name).Scan(&id); err != nil {
			t.Fatalf("注册后查库: %v (HTTP %d %s)", err, w.Code, w.Body.String())
		}
		want := fmt.Sprintf(`{"player_id":%d}`, id)
		if w.Code != 201 || strings.TrimSpace(w.Body.String()) != want || w.Header().Get("Content-Type") != "application/json" {
			t.Errorf("got %d %s, want 201 %s (application/json)", w.Code, w.Body.String(), want)
		}
	})
	t.Run("username_taken", func(t *testing.T) {
		db, name := accountFixture(t)
		if _, err := Register(t.Context(), name, "valid123", db); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"username":%q,"password":"valid123"}`, name)
		checkRegisterResponse(t, db, body, 409, `{"error":"username_taken"}`)
	})
}
