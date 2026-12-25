package ratelimit

import (
	"testing"
	"time"
)

var bucketT0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

// drain 在同一时刻把桶拿空，返回拿到的个数。超过 1000 个就判失败，免得实现有错时测试死循环。
func drain(t *testing.T, b *tokenBucket, now time.Time) int {
	t.Helper()
	n := 0
	for b.take(now) {
		n++
		if n > 1000 {
			t.Fatal("同一时刻 take 了 1000 次以上仍成功：令牌没有扣掉，或者每次 take 都重复补了同一段时间")
		}
	}
	return n
}

// 新建的桶是满的：同一时刻能连拿 N 个，第 N+1 个拿不到。
func TestTokenBucketStartsFull(t *testing.T) {
	b := newTokenBucket(40, 80, bucketT0)
	for i := 1; i <= 80; i++ {
		if !b.take(bucketT0) {
			t.Fatalf("满桶第 %d 次 take 失败，期望前 80 次都成功", i)
		}
	}
	if b.take(bucketT0) {
		t.Fatal("同一时刻第 81 次 take 成功，期望失败（桶已空）")
	}
}

// 按经过的时间补，小数部分要留到下次：r=40 时 30ms 补 1.2 个，拿走 1 个剩 0.2；
// 再过 10ms 是 0.6（不够），再过 15ms 是 1.2（够）。只按整数补、或每次补完把小数丢掉都会在这里失败。
func TestTokenBucketRefillKeepsFraction(t *testing.T) {
	b := newTokenBucket(40, 80, bucketT0)
	drain(t, &b, bucketT0)

	now := bucketT0.Add(ms(30))
	if !b.take(now) {
		t.Fatal("空桶过 30ms（应补 1.2 个）后 take 失败")
	}
	now = now.Add(ms(10))
	if b.take(now) {
		t.Fatal("再过 10ms（应有 0.2+0.4=0.6 个）take 成功，期望失败")
	}
	now = now.Add(ms(15))
	if !b.take(now) {
		t.Fatal("再过 15ms（应有 0.6+0.6=1.2 个）take 失败——上一次失败的 take 是不是把补到的 0.4 丢了？")
	}
}

// 补到 N 为止：空桶放 10 秒（按速度能补 400 个），也只能连拿 80 个。
func TestTokenBucketCapsAtBurst(t *testing.T) {
	b := newTokenBucket(40, 80, bucketT0)
	drain(t, &b, bucketT0)

	if got := drain(t, &b, bucketT0.Add(10*time.Second)); got != 80 {
		t.Fatalf("空桶放 10 秒后连拿 %d 个，期望 80（上限 N）", got)
	}
}

// untilNext：已经够 1 个返回 0；不够时返回攒够 1 个还要多久，且到了那个时刻 take 一定成功、早 1ms 一定失败。
func TestTokenBucketUntilNext(t *testing.T) {
	b := newTokenBucket(40, 80, bucketT0)
	if d := b.untilNext(bucketT0); d != 0 {
		t.Fatalf("满桶 untilNext = %v，期望 0", d)
	}
	drain(t, &b, bucketT0)

	// untilNext 要先按经过的时间补：空桶过了 10ms 已有 0.4 个，还要 15ms，不是 25ms。
	probe := b
	if d := probe.untilNext(bucketT0.Add(ms(10))); d < ms(15) || d > ms(15)+time.Microsecond {
		t.Fatalf("空桶过 10ms 后 untilNext = %v，期望 15ms（先补充再算）", d)
	}

	// 空桶，r=40：还要 25ms。
	d := b.untilNext(bucketT0)
	if d < ms(25) || d > ms(25)+time.Microsecond {
		t.Fatalf("空桶 untilNext = %v，期望 25ms", d)
	}
	// 在副本上试"早 1ms"：不改 b 本身，免得下面的检查受这次补充的浮点误差影响。
	early := b
	if early.take(bucketT0.Add(d - ms(1))) {
		t.Fatal("早 1ms take 成功，期望失败")
	}
	now := bucketT0.Add(d)
	if !b.take(now) {
		t.Fatalf("过了 untilNext 返回的 %v 后 take 失败", d)
	}

	// 剩 0.2 个的情况：过 30ms 补到 1.2，拿走 1 个剩 0.2，还要 (1-0.2)/40 = 20ms。
	now = now.Add(ms(30))
	if !b.take(now) {
		t.Fatal("过 30ms 后 take 失败")
	}
	d = b.untilNext(now)
	if d < ms(20) || d > ms(20)+time.Microsecond {
		t.Fatalf("剩 0.2 个时 untilNext = %v，期望 20ms", d)
	}
	if !b.take(now.Add(d)) {
		t.Fatalf("过了 untilNext 返回的 %v 后 take 失败", d)
	}
}

// 计时器按 untilNext 设，响了以后 take 必须成功，否则存货要再等一轮。
// r=3 时空桶要 1/3 秒 = 333333333.33…ns：截断成 333333333ns 只补到 0.999999999 个，take 失败。
// 要向上取整（333333334ns）。
func TestTokenBucketUntilNextNeverEarly(t *testing.T) {
	for _, rate := range []float64{3, 7, 40} {
		b := newTokenBucket(rate, 5, bucketT0)
		now := bucketT0
		drain(t, &b, now)
		for i := 0; i < 50; i++ {
			d := b.untilNext(now)
			if d <= 0 {
				t.Fatalf("r=%v 第 %d 次：刚拿空 untilNext = %v，期望 > 0", rate, i, d)
			}
			now = now.Add(d)
			if !b.take(now) {
				t.Fatalf("r=%v 第 %d 次：等了 untilNext 返回的 %v 后 take 失败（时长要向上取整）", rate, i, d)
			}
			// 每轮多等一个不整的时长，让剩下的小数各不相同。
			now = now.Add(time.Duration(i*7919) * time.Microsecond % ms(20))
			drain(t, &b, now)
		}
	}
}
