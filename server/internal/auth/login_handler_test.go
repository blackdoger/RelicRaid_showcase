package auth

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func postLogin(t *testing.T, h http.Handler, body string, status int) string {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/login", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("got %d %q, want %d application/json", w.Code, w.Header().Get("Content-Type"), status)
	}
	return strings.TrimSpace(w.Body.String())
}

func checkLoginError(t *testing.T, h http.Handler, body string, status int, code string) {
	t.Helper()
	if postLogin(t, h, body, status) != fmt.Sprintf(`{"error":%q}`, code) {
		t.Fatalf("expected only error field with value %q", code)
	}
}

func TestLoginHandlerBody(t *testing.T) {
	// 空用户名会在访问数据库之前返回 401，用它区分解析成功与失败。
	const body = `{"username":"","password":"valid123"}`
	limit := body + strings.Repeat(" ", 4096-len(body))
	h := LoginHandler(nil, nil)
	for name, input := range map[string]string{
		"malformed":             `{"username":`,
		"second_object":         body + `{}`,
		"trailing_garbage":      body + "x",
		"extra_space_4097":      limit + " ",
		"oversized_first_value": `{"username":"` + strings.Repeat("a", 4096) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			checkLoginError(t, h, input, 400, "invalid_request")
		})
	}
	t.Run("exactly_4096", func(t *testing.T) {
		checkLoginError(t, h, limit, 401, "invalid_credentials")
	})
}

func TestLoginHandlerDBFailure(t *testing.T) {
	db, err := sql.Open("mysql", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	checkLoginError(t, LoginHandler(db, nil), `{"username":"player01","password":"valid123"}`, 500, "internal_error")
}

func TestLoginHandlerWithDB(t *testing.T) {
	db, name := accountFixture(t)
	rdb := newTestRedis(t)
	h := LoginHandler(db, rdb)
	body := fmt.Sprintf(`{"username":%q,"password":"valid123"}`, name)
	checkLoginError(t, h, body, 401, "invalid_credentials")
	id, err := Register(t.Context(), name, "valid123", db)
	if err != nil {
		t.Fatal(err)
	}
	checkLoginError(t, h, strings.Replace(body, "valid123", "wrong123", 1), 401, "invalid_credentials")
	result := postLogin(t, h, body, 200)
	var resp struct {
		Token    string `json:"token"`
		PlayerID int64  `json:"player_id"`
	}
	dec := json.NewDecoder(strings.NewReader(result))
	dec.DisallowUnknownFields()
	if dec.Decode(&resp) != nil || resp.PlayerID != id || resp.Token == "" {
		t.Fatal("expected only a token and the registered player_id")
	}
	if err := VerifyToken(t.Context(), resp.Token, rdb, id); err != nil {
		t.Fatalf("token returned by login: %v", err)
	}
	if err := rdb.Close(); err != nil {
		t.Fatal(err)
	}
	checkLoginError(t, h, body, 500, "internal_error")
}
