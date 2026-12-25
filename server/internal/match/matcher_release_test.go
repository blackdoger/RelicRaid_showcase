package match

import (
	"testing"
)

// 房间释放个人席位后，该玩家可以再次排队；释放之前不行。
func TestMatcherReleaseFreesOccupied(t *testing.T) {
	m, builds := startMatcher(t)
	a, replyA := entryFor(1001, 41)
	b, replyB := entryFor(1002, 58)
	enqueue(t, m, a)
	enqueue(t, m, b)
	req := receiveBuild(t, builds)
	req.reply <- Result[*testRoom]{Room: &testRoom{id: "room_1"}}
	waitReply(t, "1001", replyA)
	waitReply(t, "1002", replyB)

	again, replyAgain := entryFor(1001, 42)
	enqueue(t, m, again)
	if r := waitReply(t, "1001 while in the room", replyAgain); r.Err != ErrAlreadyQueued {
		t.Fatalf("enqueue while still in the room: %+v, want ErrAlreadyQueued", r)
	}

	req.members[0].Lease.Release()
	if !isOccupied(m, 1002) {
		t.Fatal("releasing one player freed teammate")
	}
	afterRelease, replyAfter := entryFor(1001, 43)
	enqueue(t, m, afterRelease)
	// 释放后只有 1001 一人排队，凑不成对，不会有回复。用取消拿到这次排队唯一的结果：是"取消成功"而不是"已在排队"。
	cancel(t, m, 1001, 43)
	if r := waitReply(t, "1001 after release", replyAfter); r.Err != ErrMatchCancelled {
		t.Errorf("enqueue after release then cancel: %+v, want ErrMatchCancelled (it was queued)", r)
	}
	m.Close()
	waitDone(t, m.Done(), "requests closed and no errand outstanding")
}
