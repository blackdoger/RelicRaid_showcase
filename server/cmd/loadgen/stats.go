package main

import (
	"slices"
	"time"
)

// sample 是一次动作的测量记录，由机器人的状态机在动作有结果时追加（成功或超时）。
type sample struct {
	sentAt  time.Time     // 实际发出时刻
	action  string        // 目前只有 "attack"
	latency time.Duration // 发出 → 收到自己的 action 事件；ok 为 false 时无意义
	ok      bool          // false：发出后约 2 秒没等到自己的 action，不计入延迟
	hit     bool          // 等结果期间收到过自己的 player_hit；用来区分"规则丢刀"与服务器没处理
}

// summary 是一级压测的汇总。分位数只统计成功的样本。
type summary struct {
	total  int // 样本总数（含失败）
	failed int
	hit    int // failed 中等待期间被打中的个数
	p50    time.Duration
	p99    time.Duration
	max    time.Duration
}

// summarize 汇总所有机器人的样本。分位数用最近秩法：排序后取第 ceil(q·n) 个（从 1 数）。
// 没有成功样本时分位数都是 0。
func summarize(samples []sample) summary {
	s := summary{total: len(samples)}
	var latencies []time.Duration
	for _, smp := range samples {
		if !smp.ok {
			s.failed++
			if smp.hit {
				s.hit++
			}
			continue
		}
		latencies = append(latencies, smp.latency)
	}
	if len(latencies) == 0 {
		return s
	}
	slices.Sort(latencies)
	s.p50 = percentile(latencies, 50)
	s.p99 = percentile(latencies, 99)
	s.max = latencies[len(latencies)-1]
	return s
}

// percentile 要求 sorted 已升序且非空，q 取 1..100。
func percentile(sorted []time.Duration, q int) time.Duration {
	rank := (q*len(sorted) + 99) / 100 // ceil(q·n/100)，整数运算免得浮点误差把 50.0 算成 50.000001
	return sorted[rank-1]
}
