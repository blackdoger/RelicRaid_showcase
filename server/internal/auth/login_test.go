package auth

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestAuthenticate(t *testing.T) {
	const password = "valid123"
	check := func(t *testing.T, ctx context.Context, db *sql.DB, name, pass string, wantID int64, wantErr error) {
		t.Helper()
		id, err := Authenticate(ctx, name, pass, db)
		if id != wantID || !errors.Is(err, wantErr) {
			t.Errorf("got (%d, %v), want (%d, %v)", id, err, wantID, wantErr)
		}
	}
	t.Run("invalid_username", func(t *testing.T) {
		check(t, t.Context(), nil, "", password, 0, ErrInvalidCredentials)
	})
	t.Run("invalid_password", func(t *testing.T) {
		check(t, t.Context(), nil, "alice", "short", 0, ErrInvalidCredentials)
	})
	t.Run("missing", func(t *testing.T) {
		db, name := accountFixture(t)
		check(t, t.Context(), db, name, password, 0, ErrInvalidCredentials)
	})
	t.Run("query_canceled", func(t *testing.T) {
		db, name := accountFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		check(t, ctx, db, name, password, 0, context.Canceled)
	})
	t.Run("damaged_hash", func(t *testing.T) {
		db, name := accountFixture(t)
		if _, err := CreateAccount(t.Context(), db, name, strings.Repeat("x", 60)); err != nil {
			t.Fatal(err)
		}
		check(t, t.Context(), db, name, password, 0, bcrypt.InvalidHashPrefixError('x'))
	})
	for _, tc := range []struct {
		name, pass string
		wantErr    error
	}{
		{"wrong_password", "other123", ErrInvalidCredentials},
		{"success", password, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, name := accountFixture(t)
			id, err := Register(t.Context(), name, password, db)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantErr != nil {
				id = 0
			}
			check(t, t.Context(), db, name, tc.pass, id, tc.wantErr)
		})
	}
}
