package auth

import (
	"context"
	"errors"
	"testing"
)

func TestVerifyToken(t *testing.T) {
	rdb := newTestRedis(t)
	ctx := t.Context()
	const id int64 = 4294967297
	token, err := IssueToken(ctx, id, rdb)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		id    int64
		token string
		want  error
	}{
		{"valid", id, token, nil},
		{"mismatch", id, token + "x", ErrInvalidToken},
		{"missing", id + 1, token, ErrInvalidToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := VerifyToken(ctx, tc.token, rdb, tc.id); !errors.Is(err, tc.want) {
				t.Fatalf("VerifyToken returned %v, want %v", err, tc.want)
			}
		})
	}
	t.Run("canceled", func(t *testing.T) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := VerifyToken(canceled, token, rdb, id); !errors.Is(err, context.Canceled) {
			t.Fatalf("VerifyToken returned %v, want context.Canceled", err)
		}
	})
}
