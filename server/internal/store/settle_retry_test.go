package store

import (
	"context"
	"errors"
	"relicraid/internal/drop"
	"slices"
	"sync"
	"testing"
	"time"
)

// fakeAttempts 记录每次尝试的开始时刻与拿到的 ctx，按 results 依次给出结果。
// results 用完之后一律失败。block=true 的那一次会一直等到自己的 ctx 结束。
type fakeAttempts struct {
	mu      sync.Mutex
	starts  []time.Time
	ctxs    []context.Context
	results []fakeResult
}

type fakeResult struct {
	relics []drop.Relic
	err    error
	block  bool
}

var errFakeDB = errors.New("fake db error")

var fakeRelics = []drop.Relic{{Quality: drop.QualityGold, Part: drop.PartFlower}, {Quality: drop.QualityBlue, Part: drop.PartPlume}, {Quality: drop.QualityPurple, Part: drop.PartSands}}

func (f *fakeAttempts) attempt(ctx context.Context) ([]drop.Relic, error) {
	f.mu.Lock()
	n := len(f.starts)
	f.starts = append(f.starts, time.Now())
	f.ctxs = append(f.ctxs, ctx)
	r := fakeResult{err: errFakeDB}
	if n < len(f.results) {
		r = f.results[n]
	}
	f.mu.Unlock()
	if r.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return r.relics, r.err
}

func (f *fakeAttempts) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.starts)
}

func fastPolicy() retryPolicy {
	return retryPolicy{attempts: 3, timeout: time.Second, waits: []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}}
}

func TestDefaultRetryPolicy(t *testing.T) {
	p := defaultRetry
	if p.attempts != 3 || p.timeout != 2*time.Second || !slices.Equal(p.waits, []time.Duration{200 * time.Millisecond, time.Second}) {
		t.Fatalf("defaultRetry = %+v, want 3 次、每次 2s、间隔 [200ms 1s]", p)
	}
	if len(p.waits) != p.attempts-1 {
		t.Fatalf("len(waits) = %d, want attempts-1 = %d", len(p.waits), p.attempts-1)
	}
}

func TestRetrySucceedsFirstTry(t *testing.T) {
	f := &fakeAttempts{results: []fakeResult{{relics: fakeRelics}}}
	p := retryPolicy{attempts: 3, timeout: time.Second, waits: []time.Duration{time.Second, time.Second}}
	start := time.Now()
	got, err := settleWithRetry(context.Background(), p, f.attempt)
	if err != nil || !slices.Equal(got, fakeRelics) {
		t.Fatalf("settleWithRetry = %v, %v; want %v, nil", got, err, fakeRelics)
	}
	if f.calls() != 1 {
		t.Fatalf("尝试了 %d 次, want 1", f.calls())
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("第一次就成功却用了 %v：成功后不应再等间隔", d)
	}
}

func TestRetrySucceedsOnThirdTry(t *testing.T) {
	f := &fakeAttempts{results: []fakeResult{{err: errFakeDB}, {err: errFakeDB}, {relics: fakeRelics}}}
	got, err := settleWithRetry(context.Background(), fastPolicy(), f.attempt)
	if err != nil || !slices.Equal(got, fakeRelics) {
		t.Fatalf("settleWithRetry = %v, %v; want %v, nil", got, err, fakeRelics)
	}
	if f.calls() != 3 {
		t.Fatalf("尝试了 %d 次, want 3", f.calls())
	}
}

func TestRetryGivesUpAsUnconfirmed(t *testing.T) {
	f := &fakeAttempts{} // 每次都失败
	got, err := settleWithRetry(context.Background(), fastPolicy(), f.attempt)
	if got != nil {
		t.Fatalf("全部失败却返回了 %v", got)
	}
	if !errors.Is(err, errClaimUnconfirmed) {
		t.Fatalf("err = %v, want errors.Is(err, errClaimUnconfirmed)", err)
	}
	if !errors.Is(err, errFakeDB) {
		t.Fatalf("err = %v：要把最后一次的错误也包进去（%%w），日志才看得出原因", err)
	}
	if f.calls() != 3 {
		t.Fatalf("尝试了 %d 次, want 正好 3 次", f.calls())
	}
}

// 间隔按顺序使用：第 1 次失败后等 waits[0]，第 2 次失败后等 waits[1]。
func TestRetryWaitsInOrder(t *testing.T) {
	f := &fakeAttempts{}
	p := retryPolicy{attempts: 3, timeout: time.Second, waits: []time.Duration{20 * time.Millisecond, 200 * time.Millisecond}}
	settleWithRetry(context.Background(), p, f.attempt)
	if f.calls() != 3 {
		t.Fatalf("尝试了 %d 次, want 3", f.calls())
	}
	gap1 := f.starts[1].Sub(f.starts[0])
	gap2 := f.starts[2].Sub(f.starts[1])
	if gap1 < 20*time.Millisecond || gap1 >= 150*time.Millisecond {
		t.Fatalf("第 1、2 次尝试间隔 %v, want 约 20ms（waits[0]）", gap1)
	}
	if gap2 < 200*time.Millisecond {
		t.Fatalf("第 2、3 次尝试间隔 %v, want 至少 200ms（waits[1]）", gap2)
	}
}

// 每次尝试有自己的限时：卡住的一次到点就放弃，下一次拿到的是新的、还没过期的 ctx。
func TestRetryEachAttemptHasOwnTimeout(t *testing.T) {
	f := &fakeAttempts{results: []fakeResult{{block: true}, {block: true}, {relics: fakeRelics}}}
	p := retryPolicy{attempts: 3, timeout: 50 * time.Millisecond, waits: []time.Duration{time.Millisecond, time.Millisecond}}
	start := time.Now()
	got, err := settleWithRetry(context.Background(), p, f.attempt)
	if err != nil || !slices.Equal(got, fakeRelics) {
		t.Fatalf("settleWithRetry = %v, %v; want 前两次超时、第三次成功", got, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("用了 %v：每次尝试应在 50ms 左右超时", d)
	}
	for i, c := range f.ctxs {
		dl, ok := c.Deadline()
		if !ok {
			t.Fatalf("第 %d 次尝试的 ctx 没有截止时间", i+1)
		}
		if left := dl.Sub(f.starts[i]); left > 50*time.Millisecond+20*time.Millisecond || left < 30*time.Millisecond {
			t.Fatalf("第 %d 次尝试开始时离截止还有 %v, want 约 50ms：每次尝试要新建自己的限时，不能几次共用一个", i+1, left)
		}
	}
}

// 上一次尝试的 ctx 要在下一次开始之前撤销（不能等函数返回时才撤销）。
func TestRetryCancelsEachAttemptContext(t *testing.T) {
	f := &fakeAttempts{results: []fakeResult{{err: errFakeDB}, {err: errFakeDB}, {relics: fakeRelics}}}
	var mu sync.Mutex
	var earlierAlive []int
	attempt := func(ctx context.Context) ([]drop.Relic, error) {
		f.mu.Lock()
		for i, c := range f.ctxs {
			if c.Err() == nil {
				mu.Lock()
				earlierAlive = append(earlierAlive, i+1)
				mu.Unlock()
			}
		}
		f.mu.Unlock()
		return f.attempt(ctx)
	}
	settleWithRetry(context.Background(), fastPolicy(), attempt)
	if len(earlierAlive) > 0 {
		t.Fatalf("第 %v 次尝试的 ctx 在下一次开始时还没撤销：cancel 要在每次尝试结束后立刻调用", earlierAlive)
	}
	for i, c := range f.ctxs {
		if c.Err() == nil {
			t.Fatalf("返回后第 %d 次尝试的 ctx 仍未撤销", i+1)
		}
	}
}

// 外层 ctx 在等待间隔时被取消：立刻返回"未确认"，不再尝试。
func TestRetryStopsDuringWaitWhenParentCancelled(t *testing.T) {
	f := &fakeAttempts{}
	p := retryPolicy{attempts: 3, timeout: time.Second, waits: []time.Duration{10 * time.Second, 10 * time.Second}}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	_, err := settleWithRetry(ctx, p, f.attempt)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("外层取消后过了 %v 才返回：等待间隔时也要盯着 ctx.Done()（不能用 time.Sleep）", d)
	}
	if !errors.Is(err, errClaimUnconfirmed) {
		t.Fatalf("err = %v, want errClaimUnconfirmed", err)
	}
	if f.calls() != 1 {
		t.Fatalf("尝试了 %d 次, want 1：取消后不能再发起尝试", f.calls())
	}
}

// 外层 ctx 在尝试进行中被取消：这次尝试跟着结束，不再重试。
func TestRetryStopsDuringAttemptWhenParentCancelled(t *testing.T) {
	f := &fakeAttempts{results: []fakeResult{{block: true}, {relics: fakeRelics}}}
	p := retryPolicy{attempts: 3, timeout: 10 * time.Second, waits: []time.Duration{time.Millisecond, time.Millisecond}}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	got, err := settleWithRetry(ctx, p, f.attempt)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("外层取消后过了 %v 才返回：每次尝试的 ctx 要从外层 ctx 派生", d)
	}
	if got != nil || !errors.Is(err, errClaimUnconfirmed) {
		t.Fatalf("settleWithRetry = %v, %v; want nil, errClaimUnconfirmed", got, err)
	}
	if f.calls() != 1 {
		t.Fatalf("尝试了 %d 次, want 1：外层取消后失败不再重试", f.calls())
	}
}

// 外层 ctx 一开始就已取消：一次都不尝试。
func TestRetryDoesNotStartWhenParentAlreadyCancelled(t *testing.T) {
	f := &fakeAttempts{results: []fakeResult{{relics: fakeRelics}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := settleWithRetry(ctx, fastPolicy(), f.attempt)
	if !errors.Is(err, errClaimUnconfirmed) {
		t.Fatalf("err = %v, want errClaimUnconfirmed", err)
	}
	if f.calls() != 0 {
		t.Fatalf("尝试了 %d 次, want 0", f.calls())
	}
}
