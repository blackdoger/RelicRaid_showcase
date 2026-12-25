package raid

import (
	"relicraid/internal/occupancy"
	"testing"
	"time"

	"relicraid/internal/protocol"
)

// finishByDissolving 让一个 waiting 房间名单不全满 20 秒、经解散进入 finished。返回之前读到的 phase=finished。
func finishByDissolving(t *testing.T, room *Room, sends map[int]chan protocol.ResponseJson, clock *fakeClock, player int) {
	t.Helper()
	wantNoEvents(t, tick(t, room, sends, player), "start")
	clock.advance(rosterWaitLimit)
	wantFinished(t, tick(t, room, sends, player), "dissolved")
}

func wantKicked(t *testing.T, room *Room, player int, want KickReason) {
	t.Helper()
	select {
	case reason, ok := <-kickOf[room][player]:
		if !ok || reason != want {
			t.Errorf("player %d kicked reason=%d ok=%t, want %d", player, reason, ok, want)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("player %d was not kicked", player)
	}
}

// 一局结束：每条在场连接都被送回大厅（KickRunOver），席位与在线记录清空，不给任何人保留。
// 连接 G 随后照常发 Disconnect：房间不能因为玩家记录已经没了而出错，也不能把人放回 3 分钟保留。
// connSet 留到 Disconnect 到达才删，全部到达后房间为空，可以回收。
func TestFinishKicksEveryoneAndClearsSeats(t *testing.T) {
	room, sends, clock := startTimedRoom(t, phaseWaiting, []int{1001, 1002, 1003}, []int{1001, 1002})
	finishByDissolving(t, room, sends, clock, 1001)
	wantKicked(t, room, 1001, KickRunOver)
	wantKicked(t, room, 1002, KickRunOver)

	room.inbox <- roomMsg{kind: roomMsgDisconnect, connID: 1001, playerID: 1001}
	room.inbox <- roomMsg{kind: roomMsgDisconnect, connID: 1002, playerID: 1002}
	stops[room]()
	if len(room.players) != 0 {
		t.Errorf("players=%v after the run ended, want none (no retention once finished)", keysOf(room.players))
	}
	if len(room.playerConn) != 0 || len(room.connSend) != 0 || len(room.connKick) != 0 {
		t.Errorf("playerConn=%v connSend=%v connKick=%v, want all cleared", room.playerConn, keysOf(room.connSend), keysOf(room.connKick))
	}
	if len(room.connSet) != 0 {
		t.Errorf("connSet=%v after every Disconnect arrived, want empty", room.connSet)
	}
	if !isEmpty(room) {
		t.Error("finished room with every connection gone is not empty; it would never be recycled")
	}
}

// connSet 不能在收尾时删：被踢的连接 G 还要发 Disconnect，在它到达之前，房间必须保持"非空"，回收不能关 inbox。
func TestFinishKeepsConnSetUntilDisconnect(t *testing.T) {
	room, sends, clock := startTimedRoom(t, phaseWaiting, []int{1001, 1002}, []int{1001})
	finishByDissolving(t, room, sends, clock, 1001)
	wantKicked(t, room, 1001, KickRunOver)
	stops[room]()
	if _, ok := room.connSet[1001]; !ok {
		t.Error("connSet lost 1001 before its Disconnect arrived; recycle could close the inbox while 1001 still sends to it")
	}
	if isEmpty(room) {
		t.Error("room reports empty while a kicked connection has not disconnected yet")
	}
}

func TestFinishReleasesEvenAbsentMembers(t *testing.T) {
	var reg occupancy.Registry
	a, _ := reg.Acquire(1001)
	b, _ := reg.Acquire(1002)
	room, sends, clock := startTimedRoomWith(t, phaseWaiting, []int{1001, 1002}, []int{1001}, func(r *Room) { r.leases = map[int]occupancy.Lease{1001: a, 1002: b} })
	finishByDissolving(t, room, sends, clock, 1001)
	wantKicked(t, room, 1001, KickRunOver)
	room.CanRecycle() // 通过 inbox 等待本帧完成
	if reg.Owns(1001, a) || reg.Owns(1002, b) {
		t.Fatal("finished room retained leases")
	}
	stops[room]()
}

func TestReleaseOneSeatBeforeFinish(t *testing.T) {
	var reg occupancy.Registry
	a, _ := reg.Acquire(1001)
	b, _ := reg.Acquire(1002)
	room := New("r", Config{Roster: []int{1001, 1002}, Leases: map[int]occupancy.Lease{1001: a, 1002: b}})
	room.phase = phaseRewarding
	room.players[1001] = &playerState{}
	room.players[1002] = &playerState{}
	room.onLeave(roomMsg{playerID: 1001})
	next, ok := reg.Acquire(1001)
	if !ok || !reg.Owns(1002, b) {
		t.Fatal("leave must release exactly one seat")
	}
	room.onFinished()
	if !reg.Owns(1001, next) || reg.Owns(1002, b) {
		t.Fatal("finish released the wrong leases")
	}
}

func TestExpiredSeatCannotRejoinWaiting(t *testing.T) {
	var reg occupancy.Registry
	a, _ := reg.Acquire(1001)
	room := New("r", Config{Roster: []int{1001}, Leases: map[int]occupancy.Lease{1001: a}})
	now := time.Now()
	room.players[1001] = &playerState{disconnectTimeAt: now}
	room.cleanExpiredPlayers(now.Add(time.Second))
	if !reg.Owns(1001, a) {
		t.Fatal("dropped retained seat")
	}
	room.cleanExpiredPlayers(now.Add(playerRententime + time.Second))
	if reg.Owns(1001, a) || room.joinRefusal(1001) != ErrSeatExpired {
		t.Fatal("expired seat still usable")
	}
}
