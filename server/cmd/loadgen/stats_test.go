package main

import (
	"testing"
	"time"
)

func TestSummarizeEmpty(t *testing.T) {
	if got := summarize(nil); got != (summary{}) {
		t.Fatalf("summarize(nil) = %+v, want zero", got)
	}
}

func TestSummarizePercentilesNearestRank(t *testing.T) {
	// 1..100 ms 倒序放进去，确认会排序：p50 是第 50 个，p99 是第 99 个。
	var samples []sample
	for ms := 100; ms >= 1; ms-- {
		samples = append(samples, sample{action: "attack", latency: time.Duration(ms) * time.Millisecond, ok: true})
	}
	got := summarize(samples)
	want := summary{total: 100, p50: 50 * time.Millisecond, p99: 99 * time.Millisecond, max: 100 * time.Millisecond}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestSummarizeSmallCountRoundsUp(t *testing.T) {
	// 3 个样本：p50 取 ceil(1.5)=第 2 个，p99 取 ceil(2.97)=第 3 个（不能向下取成第 2 个）。
	samples := []sample{
		{latency: 10 * time.Millisecond, ok: true},
		{latency: 30 * time.Millisecond, ok: true},
		{latency: 20 * time.Millisecond, ok: true},
	}
	got := summarize(samples)
	if got.p50 != 20*time.Millisecond || got.p99 != 30*time.Millisecond {
		t.Fatalf("p50=%v p99=%v, want 20ms 30ms", got.p50, got.p99)
	}
}

func TestSummarizeFailuresCountedButExcludedFromLatency(t *testing.T) {
	// 失败样本的 latency 不可信（这里故意填很大），不能进分位数。
	samples := []sample{
		{latency: 10 * time.Millisecond, ok: true},
		{latency: time.Hour, ok: false},
		{latency: time.Hour, ok: false},
	}
	got := summarize(samples)
	want := summary{total: 3, failed: 2, p50: 10 * time.Millisecond, p99: 10 * time.Millisecond, max: 10 * time.Millisecond}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestSummarizeAllFailed(t *testing.T) {
	got := summarize([]sample{{ok: false}, {ok: false}})
	if got != (summary{total: 2, failed: 2}) {
		t.Fatalf("got %+v, want total=2 failed=2 and zero percentiles", got)
	}
}
