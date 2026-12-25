package auth

import (
	"context"
	"errors"
	"time"
)

var ErrBusy = errors.New("password service busy")

// 注册和登录共用一个进程级预算，不占用数据库查询、签发 token 的时间。
var passwords = newPasswordGate(8, 64, 2*time.Second)

type passwordGate struct {
	total, slots chan struct{}
	wait         time.Duration
}

func newPasswordGate(workers, queue int, wait time.Duration) *passwordGate {
	return &passwordGate{make(chan struct{}, workers+queue), make(chan struct{}, workers), wait}
}

func (g *passwordGate) run(ctx context.Context, work func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case g.total <- struct{}{}:
		defer func() { <-g.total }()
	default:
		return ErrBusy
	}
	deadline := time.Now().Add(g.wait)
	timer := time.NewTimer(g.wait)
	defer timer.Stop()
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ErrBusy
	}
	// select 可能在取消或超时的同时选中空闲名额。
	if err := ctx.Err(); err != nil {
		return err
	}
	if !time.Now().Before(deadline) {
		return ErrBusy
	}
	// bcrypt 不支持中途取消，调用返回前不能释放并发名额。
	if err := work(); err != nil {
		return err
	}
	return ctx.Err()
}
