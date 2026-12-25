package main

import (
	"errors"
	"fmt"
	"relicraid/internal/match"
	"relicraid/internal/raid"
	"testing"
	"time"
)

func TestErrorCode(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{ErrBadRequest, "bad_request"},
		{ErrMissingRoomID, "missing_room_id"},
		{ErrRoomNotFound, "room_not_found"},
		{ErrRoomForbidden, "room_forbidden"},
		{raid.ErrRoomFull, "room_full"},
		{match.ErrAlreadyQueued, "already_queued"},
		// 被包装过的哨兵错误也要认出来：映射必须用 errors.Is，不能用 ==。
		{fmt.Errorf("join room_11: %w", raid.ErrRoomFull), "room_full"},
		// 未知错误、以及"文字相同但不是同一个值"的错误，都不能泄漏成别的码。
		{errors.New("something broke"), "internal_error"},
		{errors.New(raid.ErrRoomFull.Error()), "internal_error"},
		{InternalError, "internal_error"},
	} {
		if got := errorCode(tc.err); got != tc.want {
			t.Errorf("errorCode(%v)=%q, want %q", tc.err, got, tc.want)
		}
	}
}

// waitDone 等待 goroutine 退出，超时则测试失败。
func waitDone(t *testing.T, done <-chan struct{}, why string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("goroutine did not exit: %s", why)
	}
}
