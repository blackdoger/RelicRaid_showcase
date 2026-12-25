package raid

import (
	"testing"
	"time"

	"relicraid/internal/protocol"
)

// tick 补跑：真实 ticker 卡顿后会丢 tick，房间按 tickC 送来的时刻算"应该到第几 tick"，
// 落后就连续跑 onTick 追上；每次收到最多跑 maxCatchUpTicks 个，超出的放弃并重设锚点。
// 这里的测试像真实 ticker 那样发带时刻的 tick；其他测试用 stepTicks 发零值时刻，每次只跑一个 tick。

const tickEvery = time.Second / ticksPerSecond

var tickBase = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

// tickAt 发一个时刻为 at 的 tick，并等房间处理完。两次同步的理由同 stepTicks。
func tickAt(t *testing.T, room *Room, at time.Time) {
	t.Helper()
	tickC, ok := tickOf[room]
	if !ok {
		t.Fatal("tickAt on a room without manualTicks")
	}
	syncInbox(t, room)
	select {
	case tickC <- at:
	case <-time.After(2 * time.Second):
		t.Fatal("room G did not take the tick")
	}
	syncInbox(t, room)
}

// drainPos 取出队列里此刻已有的全部 pos 事件。只在 tickAt 之后调用：那时房间已经处理完，不会再有新事件进来。
func drainPos(send <-chan protocol.ResponseJson) []protocol.ResponseJson {
	var got []protocol.ResponseJson
	for {
		select {
		case resp := <-send:
			if resp.Type == "pos" {
				got = append(got, resp)
			}
		default:
			return got
		}
	}
}

// wantTicks 断言这次收到的 pos 恰好来自 from..to 这几个 tick，每个 tick 一条、位置各走一步。
// 位置逐 tick 检查：补跑必须真的把每一帧跑一遍 onTick，不能只把 room.tick 加上去。
func wantTicks(t *testing.T, poses []protocol.ResponseJson, from, to int64, why string) {
	t.Helper()
	if int64(len(poses)) != to-from+1 {
		t.Fatalf("%s: got %d pos events %+v, want one per tick for ticks %d..%d", why, len(poses), poses, from, to)
	}
	for i, p := range poses {
		tick := from + int64(i)
		if p.Tick != tick || !nearly(p.Pos.X, 20+float64(tick)*stepDist) {
			t.Fatalf("%s: event %d is tick %d at x=%.4f, want tick %d at x=%.4f", why, i, p.Tick, p.Pos.X, tick, 20+float64(tick)*stepDist)
		}
	}
}

// 准时到达的 tick 每次只跑一个，和以前一样。
func TestTickOnSchedule(t *testing.T) {
	room, sends := startMoveRoom(t, phaseWaiting, []int{1001}, vector2{20, 20})
	sendMove(room, 1001, 1, 0)
	for k := int64(0); k < 3; k++ {
		tickAt(t, room, tickBase.Add(time.Duration(k)*tickEvery))
		wantTicks(t, drainPos(sends[1001]), k+1, k+1, "on schedule")
	}
}

// 卡顿后收到的时刻比上一次晚 6 个间隔：一次补跑 6 个 tick（2..7），每个都完整执行。
func TestTickCatchesUpAfterStall(t *testing.T) {
	room, sends := startMoveRoom(t, phaseWaiting, []int{1001}, vector2{20, 20})
	sendMove(room, 1001, 1, 0)
	tickAt(t, room, tickBase)
	wantTicks(t, drainPos(sends[1001]), 1, 1, "first tick")
	tickAt(t, room, tickBase.Add(6*tickEvery))
	wantTicks(t, drainPos(sends[1001]), 2, 7, "after a stall of 6 intervals")
}

// 真实 ticker 送来的时刻有微秒级的误差。差值除以间隔要四舍五入：直接截断会把"差 1 微秒满 3 个间隔"算成 2 个。
func TestTickCatchUpRoundsToNearestTick(t *testing.T) {
	room, sends := startMoveRoom(t, phaseWaiting, []int{1001}, vector2{20, 20})
	sendMove(room, 1001, 1, 0)
	tickAt(t, room, tickBase)
	drainPos(sends[1001])
	tickAt(t, room, tickBase.Add(3*tickEvery-time.Microsecond))
	wantTicks(t, drainPos(sends[1001]), 2, 4, "3 intervals minus 1µs")
	tickAt(t, room, tickBase.Add(4*tickEvery+time.Microsecond))
	wantTicks(t, drainPos(sends[1001]), 5, 5, "4 intervals plus 1µs")
}

// 落后 100 个间隔：这次只补 maxCatchUpTicks 个（2..1+max）；超出的放弃，下一个准时的 tick 只跑 1 个，不接着补。
// 补满会让 boss 在玩家来不及按键时连出几秒的刀。
func TestTickCatchUpCappedThenRebased(t *testing.T) {
	room, sends := startMoveRoom(t, phaseWaiting, []int{1001}, vector2{20, 20})
	sendMove(room, 1001, 1, 0)
	tickAt(t, room, tickBase)
	wantTicks(t, drainPos(sends[1001]), 1, 1, "first tick")
	tickAt(t, room, tickBase.Add(100*tickEvery))
	wantTicks(t, drainPos(sends[1001]), 2, 1+maxCatchUpTicks, "100 intervals late: capped")
	tickAt(t, room, tickBase.Add(101*tickEvery))
	wantTicks(t, drainPos(sends[1001]), 2+maxCatchUpTicks, 2+maxCatchUpTicks, "next tick on time: the rest is dropped")
}
