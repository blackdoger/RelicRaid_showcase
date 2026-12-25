package auth

import (
	"net/http/httptest"
	"testing"
)

func TestParseCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, id, authorization string
		wantID                  int64
		wantToken               string
		wantErr                 error
	}{
		{"valid", "10001", "Bearer abc123", 10001, "abc123", nil},
		{"missing ID", "", "Bearer abc123", 0, "", ErrInvalidToken},
		{"invalid ID", "abc", "Bearer abc123", 0, "", ErrInvalidToken},
		{"overflow", "9223372036854775808", "Bearer abc123", 0, "", ErrInvalidToken},
		{"zero", "0", "Bearer abc123", 0, "", ErrInvalidToken},
		{"negative", "-1", "Bearer abc123", 0, "", ErrInvalidToken},
		{"missing authorization", "42", "", 0, "", ErrInvalidToken},
		{"wrong scheme", "42", "Basic abc123", 0, "", ErrInvalidToken},
		{"missing space", "42", "Bearerabc123", 0, "", ErrInvalidToken},
		{"empty token", "42", "Bearer ", 0, "", ErrInvalidToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/ws", nil)
			if tc.id != "" {
				r.Header.Set("X-Player-ID", tc.id)
			}
			if tc.authorization != "" {
				r.Header.Set("Authorization", tc.authorization)
			}
			id, token, err := ParseCredentials(r)
			if id != tc.wantID || token != tc.wantToken || err != tc.wantErr {
				t.Errorf("got (%d, %q, %v), want (%d, %q, %v)", id, token, err, tc.wantID, tc.wantToken, tc.wantErr)
			}
		})
	}
}
