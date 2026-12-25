package auth

import (
	"context"
	"errors"
	"testing"
)

func TestFindAccount(t *testing.T) {
	db, name := accountFixture(t)
	ctx := t.Context()
	t.Run("missing", func(t *testing.T) {
		id, hash, err := FindAccount(ctx, name, db)
		if id != 0 || hash != "" || !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("账号不存在: id=%d hashEmpty=%t err=%v, want ErrInvalidCredentials", id, hash == "", err)
		}
	})
	const stored = "test-hash"
	wantID, err := CreateAccount(ctx, db, name, stored)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("found", func(t *testing.T) {
		id, hash, err := FindAccount(ctx, name, db)
		if err != nil || id != wantID || hash != stored {
			t.Errorf("查询账号: id=%d want=%d hashMatch=%t err=%v", id, wantID, hash == stored, err)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		id, hash, err := FindAccount(canceled, name, db)
		if id != 0 || hash != "" || !errors.Is(err, context.Canceled) {
			t.Errorf("取消查询: id=%d hashEmpty=%t err=%v, want context.Canceled", id, hash == "", err)
		}
	})
}
