package ratelimit

import (
	"testing"
	"time"

	"relicraid/internal/protocol"
)

func mv(x, y float64) protocol.RequestJson { return protocol.RequestJson{Type: "move", X: x, Y: y} }
func ev(typ string) protocol.RequestJson   { return protocol.RequestJson{Type: typ} }

// send 让限流器处理一条消息；被踢就让测试失败。
func send(t *testing.T, l *ConnLimiter, req protocol.RequestJson, now time.Time) []protocol.RequestJson {
	t.Helper()
	out, kick := l.OnMessage(req, now)
	if kick {
		t.Fatalf("处理 %+v 时被踢，期望不踢", req)
	}
	return out
}

func sameReqs(a, b []protocol.RequestJson) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// 不超速时原样转发，一条进一条出，没有存货。
func TestConnLimiterForwardsUnderLimit(t *testing.T) {
	l := NewConnLimiter(bucketT0)
	now := bucketT0
	for i := 0; i < 200; i++ {
		now = now.Add(ms(50)) // 每秒 20 条，交替 move 与 attack
		req := mv(float64(i), 0)
		if i%2 == 1 {
			req = ev("attack")
		}
		if out := send(t, &l, req, now); !sameReqs(out, []protocol.RequestJson{req}) {
			t.Fatalf("第 %d 条 %+v：转发 %+v，期望原样转发这一条", i, req, out)
		}
	}
	if _, ok := l.TimerWait(now); ok {
		t.Fatal("一直没超速，却有存货")
	}
}

// move 桶 N=80：同一时刻 100 条 move，前 80 条转发，后 20 条只留最新一条；
// 25ms 后计时器响，发出的是最后那条 (0,0)，之后没有存货。
func TestConnLimiterMergesMoveBurstKeepsLatest(t *testing.T) {
	l := NewConnLimiter(bucketT0)
	forwarded := 0
	for i := 0; i < 99; i++ {
		forwarded += len(send(t, &l, mv(1, 0), bucketT0))
	}
	forwarded += len(send(t, &l, mv(0, 0), bucketT0))
	if forwarded != 80 {
		t.Fatalf("同一时刻 100 条 move 转发了 %d 条，期望 80（move 桶 N）", forwarded)
	}

	d, ok := l.TimerWait(bucketT0)
	if !ok {
		t.Fatal("有 move 被合并，TimerWait 却说没有存货")
	}
	if d < ms(25) || d > ms(25)+time.Microsecond {
		t.Fatalf("TimerWait = %v，期望 25ms（move 桶 r=40）", d)
	}
	if _, ok := l.OnTimer(bucketT0.Add(d - ms(1))); ok {
		t.Fatal("计时器早 1ms 响时就发出了存货，期望令牌不够、不发")
	}
	got, ok := l.OnTimer(bucketT0.Add(d))
	if !ok || got != mv(0, 0) {
		t.Fatalf("计时器到点：发出 %+v, %v，期望最后那条 (0,0)", got, ok)
	}
	if _, ok := l.TimerWait(bucketT0.Add(d)); ok {
		t.Fatal("存货已发出，TimerWait 仍说有存货")
	}
}

// 示例：卡顿后 84 条一起到，最后一条是攻击。move 与事件分桶，积压的 move 花不到事件的令牌。
// 攻击到达时手里有存货：先发存货再发攻击（捎带，不扣 move 桶）。
func TestConnLimiterEventNotStarvedByMoves(t *testing.T) {
	l := NewConnLimiter(bucketT0)
	now := bucketT0.Add(3 * time.Second)
	for i := 0; i < 83; i++ {
		send(t, &l, mv(float64(i), 0), now)
	}
	out := send(t, &l, ev("attack"), now)
	want := []protocol.RequestJson{mv(82, 0), ev("attack")}
	if !sameReqs(out, want) {
		t.Fatalf("攻击到达时转发 %+v，期望先存货 move(82,0) 再 attack", out)
	}
	if _, ok := l.TimerWait(now); ok {
		t.Fatal("存货已被攻击捎带发出，TimerWait 仍说有存货")
	}
}

// 事件桶 N=20：同一时刻 25 个 roll，前 20 个转发，后 5 个丢弃（不存）；move 不受影响。
func TestConnLimiterDropsEventsOverBurst(t *testing.T) {
	l := NewConnLimiter(bucketT0)
	forwarded := 0
	for i := 0; i < 25; i++ {
		forwarded += len(send(t, &l, ev("roll"), bucketT0))
	}
	if forwarded != 20 {
		t.Fatalf("同一时刻 25 个 roll 转发了 %d 个，期望 20（事件桶 N）", forwarded)
	}
	if _, ok := l.TimerWait(bucketT0); ok {
		t.Fatal("被丢的事件不应成为存货")
	}
	if out := send(t, &l, mv(1, 0), bucketT0); !sameReqs(out, []protocol.RequestJson{mv(1, 0)}) {
		t.Fatalf("事件桶空了以后 move 转发 %+v，期望照常转发（两个桶分开）", out)
	}
	// 事件桶 r=10：100ms 后能再发 1 个。
	if out := send(t, &l, ev("roll"), bucketT0.Add(ms(100))); len(out) != 1 {
		t.Fatalf("100ms 后 roll 转发 %+v，期望转发（事件桶补了 1 个）", out)
	}
}

// 有存货时，任何一条消息到达都先看 move 桶：够就先发存货，再处理这条。
// 这里事件桶已空，事件被丢，但存货照样发出。
func TestConnLimiterFlushesPendingBeforeNewMessage(t *testing.T) {
	l := NewConnLimiter(bucketT0)
	for i := 0; i < 20; i++ {
		send(t, &l, ev("attack"), bucketT0) // 用光事件桶
	}
	for i := 0; i < 80; i++ {
		send(t, &l, mv(1, 0), bucketT0) // 用光 move 桶
	}
	send(t, &l, mv(0, 1), bucketT0) // 存下

	now := bucketT0.Add(ms(30)) // move 桶补到 1.2，事件桶 0.3
	out := send(t, &l, ev("attack"), now)
	if !sameReqs(out, []protocol.RequestJson{mv(0, 1)}) {
		t.Fatalf("存货在、move 桶够、事件桶不够：转发 %+v，期望只发存货 move(0,1)", out)
	}

	// 新到的 move 也一样：先发旧存货，再看自己。
	for i := 0; i < 80; i++ {
		send(t, &l, mv(1, 0), now.Add(10*time.Second))
	}
	now = now.Add(10 * time.Second)
	send(t, &l, mv(2, 0), now) // 存下 (2,0)
	now = now.Add(ms(60))      // move 桶 2.4
	out = send(t, &l, mv(3, 0), now)
	if !sameReqs(out, []protocol.RequestJson{mv(2, 0), mv(3, 0)}) {
		t.Fatalf("存货在、move 桶够 2 个时来了新 move：转发 %+v，期望先 (2,0) 再 (3,0)", out)
	}
}

// 第一次存下不算违规，覆盖已有存货才算；被丢的事件也算。违规桶 N_s=200，扣空就踢。
// 这里每次都在同一时刻，违规桶不恢复：存下 1 条 + 覆盖 200 条不踢，第 201 次覆盖踢。
func TestConnLimiterKicksWhenStrikesRunOut(t *testing.T) {
	l := NewConnLimiter(bucketT0)
	for i := 0; i < 80; i++ {
		send(t, &l, mv(1, 0), bucketT0)
	}
	send(t, &l, mv(0, 0), bucketT0) // 第一次存下，不算违规
	for i := 0; i < 150; i++ {
		send(t, &l, mv(float64(i), 1), bucketT0) // 覆盖：违规 150
	}
	for i := 0; i < 20; i++ {
		send(t, &l, ev("roll"), bucketT0) // 用光事件桶，不算违规
	}
	for i := 0; i < 50; i++ {
		send(t, &l, ev("roll"), bucketT0) // 被丢：违规 200
	}
	if _, kick := l.OnMessage(ev("roll"), bucketT0); !kick {
		t.Fatal("第 201 次违规没有踢")
	}
}

// 正常玩家卡 8 秒，期间一直按着方向键（24 条/秒）偶尔攻击（1 次/秒），卡完全部一起到：不踢。
// 之后正常游戏 30 秒，再卡一次 8 秒：违规桶已恢复，仍不踢。
func TestConnLimiterStallBurstDoesNotKick(t *testing.T) {
	l := NewConnLimiter(bucketT0)
	now := bucketT0
	burst := func() {
		for s := 0; s < 8; s++ {
			for i := 0; i < 24; i++ {
				send(t, &l, mv(float64(s), float64(i)), now)
			}
			send(t, &l, ev("attack"), now)
		}
	}
	normal := func(d time.Duration) {
		end := now.Add(d)
		for now.Before(end) {
			now = now.Add(ms(42))
			send(t, &l, mv(1, 0), now)
		}
	}
	now = now.Add(8 * time.Second)
	burst()
	normal(30 * time.Second)
	now = now.Add(8 * time.Second)
	burst()
}

// 洪水：每毫秒 1 条 move（1000 条/秒），1 秒内必须踢掉（默认数值下约 0.2 秒）。
func TestConnLimiterKicksFlood(t *testing.T) {
	l := NewConnLimiter(bucketT0)
	now := bucketT0
	for i := 0; i < 1000; i++ {
		now = now.Add(ms(1))
		if _, kick := l.OnMessage(mv(float64(i), 0), now); kick {
			if i < 100 {
				t.Fatalf("洪水第 %d 条就被踢，太早（违规桶 N_s=200 至少要扣 200 次）", i)
			}
			return
		}
	}
	t.Fatal("1000 条/秒的洪水持续 1 秒没有被踢")
}
