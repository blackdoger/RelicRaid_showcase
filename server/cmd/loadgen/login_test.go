package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestLogin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		ok     bool
	}{
		{"success", 200, `{"player_id":100000,"token":"ticket"}`, true},
		{"busy", 503, `{"error":"server_busy"}`, false},
		{"missing_token", 200, `{"player_id":100000}`, false},
		{"missing_id", 200, `{"token":"ticket"}`, false},
		{"trailing", 200, `{"player_id":100000,"token":"ticket"}{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var data map[string]string
				if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&data) != nil || data["username"] != "bot_0001" || data["password"] != "example1" {
					t.Error("invalid request")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer s.Close()
			id, token, err := login(t.Context(), s.Client(), s.URL, "bot_0001", "example1")
			if (err == nil) != tc.ok || tc.ok && (id != 100000 || token != "ticket") {
				t.Fatalf("unexpected login result: %v", err)
			}
		})
	}
}

func TestRunBot(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		ok          bool
	}{
		{"complete", `{"type":"claimed","player_id":100000,"relics":[{},{},{}]}`, true},
		{"missing_relics", `{"type":"claimed","player_id":100000}`, false},
		{"wrong_player", `{"type":"claimed","player_id":100001,"relics":[{},{},{}]}`, false},
		{"unconfirmed", `{"type":"error","code":"claim_unconfirmed"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan struct{})
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				if r.Header.Get("Authorization") != "Bearer ticket" || r.Header.Get("X-Player-ID") != "100000" {
					t.Error("bad credentials")
					return
				}
				u := websocket.Upgrader{}
				c, err := u.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				c.SetReadDeadline(time.Now().Add(3 * time.Second))
				expect := func(kind string) {
					var m map[string]any
					err := c.ReadJSON(&m)
					_, token := m["token"]
					if err != nil || m["type"] != kind || token {
						t.Errorf("expected %s without token: %v", kind, err)
					}
				}
				expect("match")
				for _, msg := range []string{`{"type":"joined","player_id":100000,"state":{"phase":"fighting"}}`, `{"type":"phase","phase":"rewarding"}`} {
					if err := c.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
						t.Error(err)
						return
					}
				}
				expect("claim")
				if err := c.WriteMessage(websocket.TextMessage, []byte(tc.reply)); err != nil {
					t.Error(err)
					return
				}
				if tc.ok {
					expect("leave")
					if err := c.WriteJSON(map[string]string{"type": "player_leave"}); err != nil {
						t.Error(err)
					}
					if err := c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, "left"), time.Now().Add(time.Second)); err != nil {
						t.Error(err)
					}
					_, _, err = c.ReadMessage()
					if !websocket.IsCloseError(err, 1000) {
						t.Errorf("missing close reply: %v", err)
					}
				}
			}))
			defer s.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			var r result
			var a activity
			err := runBot(ctx, "ws"+s.URL[4:], newBot(100000), "ticket", &r, &a)
			if !r.handshake.ok || !r.match.ok || r.claim.ok != tc.ok || (err == nil) != tc.ok || a.current != 0 || a.peak != 1 {
				t.Fatalf("unexpected result: %+v %v", r, err)
			}
			<-done
		})
	}
}
