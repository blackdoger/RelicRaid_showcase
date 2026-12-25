package raid

import (
	"testing"
	"time"

	"relicraid/internal/protocol"
)

// manualTicks 给房间装一个由测试手动驱动的 tick 源，必须在 go room.Run() 之前调用。
// 房间看到 tickC 非 nil，就不会自己建真实的 ticker。
func manualTicks(room *Room) chan time.Time {
	tickC := make(chan time.Time)
	room.tickC = tickC
	tickOf[room] = tickC
	return tickC
}

// tickOf 记下每个测试房间的手动 tick 源。只在测试 G 里读写，测试串行运行，不需要加锁。
var tickOf = map[*Room]chan time.Time{}

// stepTicks 让房间推进 n 个 tick，并等到最后一个 tick 处理完才返回。
//
// 先同步一次 inbox，再发 tick：inbox 有缓冲，测试刚发进去的消息可能还排在里面没被处理；
// 这时 inbox 和 tickC 同时就绪，select 随机选一个，tick 可能抢在那条消息前面，
// 测试就变成"有时消息进了这个 tick，有时进了下一个"。同步一次，保证之前发的消息都已经处理完。
// 无缓冲 tickC 上发送成功，说明房间 G 已经接收；最后再同步一次，回复到达时最后一个 tick 一定处理完了。
func stepTicks(t *testing.T, room *Room, n int) {
	t.Helper()
	tickC, ok := tickOf[room]
	if !ok {
		t.Fatal("stepTicks on a room without manualTicks")
	}
	syncInbox(t, room)
	for i := 0; i < n; i++ {
		select {
		case tickC <- time.Time{}:
		case <-time.After(2 * time.Second):
			t.Fatal("room G did not take the next tick (blocked or not running)")
		}
	}
	syncInbox(t, room)
}

// syncInbox 发一条 RecycleCheck 并等回复。房间按顺序处理 inbox，回复到达时，之前发进 inbox 的消息都已处理完。
func syncInbox(t *testing.T, room *Room) {
	t.Helper()
	answer := make(chan bool, 1)
	room.inbox <- roomMsg{kind: roomMsgRecycleCheck, recycleReply: answer}
	select {
	case <-answer:
	case <-time.After(2 * time.Second):
		t.Fatal("room G did not answer a sync request")
	}
}

// wantQuiet 断言这条下行队列此刻是空的。只在 stepTicks 之后调用才有意义：那时房间已经处理完了。
func wantQuiet(t *testing.T, send <-chan protocol.ResponseJson, why string) {
	t.Helper()
	select {
	case got := <-send:
		t.Errorf("%s: got %+v, want nothing yet", why, got)
	default:
	}
}

// vec 将 protocol.PosJson 转换为房间内部的 vector2。
func vec(p *protocol.PosJson) vector2 { return vector2{X: p.X, Y: p.Y} }
