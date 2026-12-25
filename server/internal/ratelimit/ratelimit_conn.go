package ratelimit

import (
	"time"

	"relicraid/internal/protocol"
)

// ConnLimiter 是一条连接的限流器，只给连接 G 用（不加锁）。
// move 与事件各一个桶，互不抢令牌；move 不够时只存最新一条，事件不够时丢弃；
// 每被拒一条扣一次违规桶，扣空就该踢。
type ConnLimiter struct {
	bucketForAction tokenBucket
	bucketForMove   tokenBucket
	bucketForStrike tokenBucket // 违规桶：还剩几次被拒的机会

	pending    protocol.RequestJson // 存着的 move，最多一条
	hasPending bool                 // pending 里是否真有东西：零值 {} 也是合法的结构体，分不出来
}

const (
	moveRate, moveBurst     = 40, 80
	actionRate, actionBurst = 10, 20
	strikeRate, strikeBurst = 10, 200
)

func NewConnLimiter(now time.Time) ConnLimiter {
	return ConnLimiter{
		bucketForAction: newTokenBucket(actionRate, actionBurst, now),
		bucketForMove:   newTokenBucket(moveRate, moveBurst, now),
		bucketForStrike: newTokenBucket(strikeRate, strikeBurst, now),
	}
}

// OnMessage 处理一条要进 inbox 的消息。返回现在要按顺序交给房间的消息（0–2 条：存货永远排在新消息前面），
// 以及是否该踢（违规桶扣空）。
func (l *ConnLimiter) OnMessage(req protocol.RequestJson, now time.Time) ([]protocol.RequestJson, bool) {
	var resp []protocol.RequestJson

	// ① 有存货且 move 桶够：先发存货。
	if l.hasPending && l.bucketForMove.take(now) {
		resp = append(resp, l.pending)
		l.hasPending = false
	}

	if req.Type == "move" {
		// ② 还有存货（上面 move 桶不够）：新的覆盖旧的，算违规。
		if l.hasPending {
			l.pending = req
			return resp, l.strike(now)
		}
		// 没有存货：够就转发，不够就存下（第一次存下只是推迟，不算违规）。
		if l.bucketForMove.take(now) {
			return append(resp, req), false
		}
		l.pending, l.hasPending = req, true
		return resp, false
	}

	// ③ 事件：不够就丢，算违规；存货继续存着。
	if !l.bucketForAction.take(now) {
		return resp, l.strike(now)
	}
	// 够：有存货就捎带在前面（不扣任何桶，速率被事件桶限住），保证 move 先进房间。
	if l.hasPending {
		resp = append(resp, l.pending)
		l.hasPending = false
	}
	return append(resp, req), false
}

// OnTimer 在存货计时器响时调用：move 桶够就返回存货。
func (l *ConnLimiter) OnTimer(now time.Time) (protocol.RequestJson, bool) {
	if !l.hasPending || !l.bucketForMove.take(now) {
		return protocol.RequestJson{}, false
	}
	l.hasPending = false
	return l.pending, true
}

// TimerWait 返回存货计时器该设多久；没有存货时返回 false（不开计时器）。
func (l *ConnLimiter) TimerWait(now time.Time) (time.Duration, bool) {
	if !l.hasPending {
		return 0, false
	}
	return l.bucketForMove.untilNext(now), true
}

// strike 记一次违规（④），返回是否该踢。
func (l *ConnLimiter) strike(now time.Time) bool {
	return !l.bucketForStrike.take(now)
}
