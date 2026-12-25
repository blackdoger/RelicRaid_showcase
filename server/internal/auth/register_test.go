package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRegisterInvalidInput(t *testing.T) {
	for _, tc := range []struct {
		name, password string
		want           error
	}{
		{"", "valid123", ErrInvalidUsername},
		{"alice", "short", ErrInvalidPassword},
		{"", "", ErrInvalidUsername},
	} {
		id, err := Register(t.Context(), tc.name, tc.password, nil)
		if id != 0 || !errors.Is(err, tc.want) {
			t.Errorf("got (%d, %v), want (0, %v)", id, err, tc.want)
		}
	}
}

func TestRegister(t *testing.T) {
	db, name := accountFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const password = "valid123"
	id, err := Register(ctx, name, password, db)
	if err != nil || id < 100000 {
		t.Fatalf("注册: id=%d err=%v", id, err)
	}
	if got, err := Register(ctx, name, "other123", db); got != 0 || !errors.Is(err, ErrUserNameTaken) {
		t.Fatalf("重复注册: id=%d err=%v", got, err)
	}
	var hash string
	if err := db.QueryRowContext(ctx, "SELECT password_hash FROM accounts WHERE player_id = ? AND username = ?", id, name).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if err := VerifyPassword(hash, password); err != nil {
		t.Fatalf("原密码无法验证: %v", err)
	}
	cancel()
	if got, err := Register(ctx, name, password, db); got != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消请求: id=%d err=%v", got, err)
	}
}
