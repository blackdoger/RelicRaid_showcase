package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPasswordGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newPasswordGate(1, 1, 2*time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		release := make(chan struct{})
		first := make(chan error, 1)
		go func() { first <- g.run(ctx, func() error { <-release; return nil }) }()
		synctest.Wait()
		cancel() // bcrypt 已开始，取消不能让其他请求提前执行
		synctest.Wait()
		never := func() error { t.Error("unexpected execution"); return nil }
		queued := make(chan error, 1)
		wait, stop := context.WithCancel(t.Context())
		go func() { queued <- g.run(wait, never) }()
		synctest.Wait()
		now := time.Now()
		if err := g.run(t.Context(), never); err != ErrBusy || time.Since(now) != 0 {
			t.Fatalf("full: %v", err)
		}
		stop()
		if err := <-queued; err != context.Canceled {
			t.Fatalf("cancel waiting: %v", err)
		}
		if err := g.run(t.Context(), never); err != ErrBusy || time.Since(now) != 2*time.Second {
			t.Fatalf("timeout: %v", err)
		}
		close(release)
		if err := <-first; err != context.Canceled {
			t.Fatalf("cancel running: %v", err)
		}
		sentinel := errors.New("failed work")
		if g.run(t.Context(), func() error { return sentinel }) != sentinel || len(g.total) != 0 || len(g.slots) != 0 {
			t.Fatal("failed work leaked permits")
		}
	})
}

func TestRegisterBusy(t *testing.T) {
	fillPasswords(t)
	checkRegisterResponse(t, nil, `{"username":"testbot","password":"valid123"}`, http.StatusServiceUnavailable, `{"error":"server_busy"}`)
}
func TestLoginBusy(t *testing.T) {
	db, name := accountFixture(t)
	if _, err := Register(t.Context(), name, "valid123", db); err != nil {
		t.Fatal(err)
	}
	fillPasswords(t)
	checkLoginError(t, LoginHandler(db, nil), strings.Replace(`{"username":"NAME","password":"valid123"}`, "NAME", name, 1), 503, "server_busy")
}
func fillPasswords(t *testing.T) {
	t.Helper()
	for range cap(passwords.total) {
		passwords.total <- struct{}{}
	}
	t.Cleanup(func() {
		for range cap(passwords.total) {
			<-passwords.total
		}
	})
}
