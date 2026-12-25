package main

import (
	"fmt"
	"slices"
	"sync"
	"time"
)

type activity struct {
	mu            sync.Mutex
	current, peak int
}

func (a *activity) change(delta int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.current += delta
	a.peak = max(a.peak, a.current)
}

type stage struct {
	start, end time.Time
	ok         bool
}

func (s *stage) record(start time.Time, ok bool) { s.start = start; s.end = time.Now(); s.ok = ok }

type result struct {
	login, handshake, match, claim stage
	total                          time.Duration
	samples                        []sample
	err                            error
}

func report(all []result) error {
	var samples []sample
	var totals []time.Duration
	failures := map[string]int{}
	for _, r := range all {
		samples = append(samples, r.samples...)
		if r.claim.ok {
			totals = append(totals, r.total)
		}
		if r.err != nil {
			failures[r.err.Error()]++
		}
	}
	for i, label := range []string{"登录", "握手", "匹配", "领奖"} {
		var times []time.Duration
		started := 0
		for _, r := range all {
			s := [...]stage{r.login, r.handshake, r.match, r.claim}[i]
			if !s.start.IsZero() {
				started++
			}
			if s.ok {
				times = append(times, s.end.Sub(s.start))
			}
		}
		fmt.Printf("%s 成功=%d 尝试=%d 未开始=%d ", label, len(times), started, len(all)-started)
		printTimes(times)
	}
	s := summarize(samples)
	fmt.Printf("攻击 样本=%d 超时=%d 其中被打中=%d p50=%v p99=%v max=%v\n", s.total, s.failed, s.hit, s.p50, s.p99, s.max)
	fmt.Printf("全链路（含登录排队）成功=%d/%d ", len(totals), len(all))
	printTimes(totals)
	for msg, n := range failures {
		fmt.Printf("错误 %d 次：%s\n", n, msg)
	}
	if len(totals) == len(all) && len(failures) > 0 {
		return fmt.Errorf("领奖已完成，但离房未全部确认")
	}
	if len(totals) != len(all) {
		return fmt.Errorf("%d 个机器人未在时限内完成领奖", len(all)-len(totals))
	}
	return nil
}

func printTimes(times []time.Duration) {
	if len(times) == 0 {
		fmt.Println("无成功样本")
		return
	}
	slices.Sort(times)
	fmt.Printf("p50=%v p95=%v p99=%v\n", percentile(times, 50), percentile(times, 95), percentile(times, 99))
}
