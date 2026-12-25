package raid

import (
	"reflect"
	"relicraid/internal/drop"
	"testing"
	"time"

	"relicraid/internal/protocol"
)

// 每人每局只能领一次：结算成功后再 claim 回 already_claimed，不再结算。结果只回领奖者，另一人什么都收不到。
// 领奖不结束阶段：领完后 claim 仍被接受（回 already_claimed，而不是 wrong_phase）。
// 结算在跑腿 G 里做（假函数代替数据库），抽奖与保底由 settleClaimTx 负责，见 settle_test.go。
func TestClaimOncePerPlayer(t *testing.T) {
	f := newFakeSettle()
	room, sends := startClaimRoom(t, []int{1001, 1002}, []int{1001, 1002}, f)
	claim(t, room, 1001, 1001)
	if req := f.waitCall(t, "1001 claims"); req.PlayerID != 1001 {
		t.Fatalf("settle got playerID %d, want 1001", req.PlayerID)
	}
	f.finish(t, settledRelics, nil)
	if got := next(t, sends[1001], "1001"); !reflect.DeepEqual(got, protocol.ResponseJson{Type: "claimed", RoomID: "room_1", PlayerID: 1001, Relics: settledWire}) {
		t.Errorf("1001 first reply=%+v, want claimed", got)
	}
	claim(t, room, 1001, 1001)
	if got := next(t, sends[1001], "1001 again"); !reflect.DeepEqual(got, protocol.ResponseJson{Type: "error", Code: "already_claimed"}) {
		t.Errorf("1001 second reply=%+v, want already_claimed", got)
	}
	f.wantNoCall(t, "claim after claimed")

	claim(t, room, 1002, 1002)
	if req := f.waitCall(t, "1002 claims"); req.PlayerID != 1002 {
		t.Fatalf("settle got playerID %d, want 1002", req.PlayerID)
	}
	relics1002 := []drop.Relic{{Quality: drop.QualityPurple, Part: drop.PartGoblet}, {Quality: drop.QualityWhite, Part: drop.PartPlume}, {Quality: drop.QualityWhite, Part: drop.PartFlower}}
	f.finish(t, relics1002, nil)
	want1002 := protocol.ResponseJson{Type: "claimed", RoomID: "room_1", PlayerID: 1002,
		Relics: []protocol.RelicJson{{Quality: "purple", Part: "goblet"}, {Quality: "white", Part: "plume"}, {Quality: "white", Part: "flower"}}}
	if got := next(t, sends[1002], "1002"); !reflect.DeepEqual(got, want1002) {
		t.Errorf("1002 reply=%+v, want %+v", got, want1002)
	}
	room.inbox <- roomMsg{kind: roomMsgText, connID: 1001, playerID: 1001, data: "sync"}
	for _, p := range []int{1001, 1002} {
		if got := next(t, sends[p], "sync"); got.Type != "text" {
			t.Errorf("player %d got %+v before the sync text, want nothing else (claims are private)", p, got)
		}
	}
}

// 断线重连换了一条连接，仍是同一个玩家：不能再领一次（幂等按玩家，不按连接）。
func TestClaimIsPerPlayerNotPerConnection(t *testing.T) {
	f := newFakeSettle()
	room, sends := startClaimRoom(t, []int{1001}, []int{1001}, f)
	claim(t, room, 1001, 1001)
	f.waitCall(t, "first claim")
	f.finish(t, settledRelics, nil)
	if got := next(t, sends[1001], "first conn"); got.Type != "claimed" {
		t.Fatalf("first claim=%+v, want claimed", got)
	}
	// 新连接 77 接替旧连接 1001。
	newSend := make(chan protocol.ResponseJson, 32)
	joined := make(chan JoinResult, 1)
	room.inbox <- roomMsg{kind: roomMsgJoin, connID: 77, playerID: 1001, joined: joined, kicked: make(chan KickReason, 1), send: newSend}
	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("rejoin was not confirmed")
	}
	room.inbox <- roomMsg{kind: roomMsgClaim, connID: 77, playerID: 1001}
	stepTicks(t, room, 1)
	if got := next(t, newSend, "new conn"); !reflect.DeepEqual(got, protocol.ResponseJson{Type: "error", Code: "already_claimed"}) {
		t.Errorf("claim after reconnect=%+v, want already_claimed", got)
	}
}

// 主动离开：立即删除席位（不进入保留期），用 KickLeft 结束这条连接，另一人不受影响。
// connSet 留到这条连接的 Disconnect 到达才删（回收保护）；Disconnect 到达时玩家已不在，房间不能因此出错。
func TestLeaveRemovesSeatImmediately(t *testing.T) {
	room := New("room_1", Config{})
	room.phase = phaseRewarding
	room.now = func() time.Time { return fixedNow }
	kicked := make(chan KickReason, 1)
	sendA := make(chan protocol.ResponseJson, 32)
	sendB := make(chan protocol.ResponseJson, 32)
	for p, send := range map[int]chan protocol.ResponseJson{1001: sendA, 1002: sendB} {
		room.roster[p] = struct{}{}
		room.players[p] = &playerState{hp: playerMaxHP}
		room.playerConn[p] = p
		room.connSet[p] = struct{}{}
		room.connSend[p] = send
		room.connKick[p] = make(chan KickReason, 1)
	}
	room.connKick[1001] = kicked
	manualTicks(room)
	go room.Run()

	room.inbox <- roomMsg{kind: roomMsgLeave, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	select {
	case reason, ok := <-kicked:
		if !ok || reason != KickLeft {
			t.Fatalf("leave: kicked reason=%d ok=%t, want KickLeft", reason, ok)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("leaving connection was not told to close")
	}
	// 离开后的连接再发的动作不再被处理（它已不是该玩家的当前连接）。
	room.inbox <- roomMsg{kind: roomMsgClaim, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	// 连接 G 退出时照常发 Disconnect：玩家已无席位，房间不能 panic，也不能把他放回保留期。
	room.inbox <- roomMsg{kind: roomMsgDisconnect, connID: 1001, playerID: 1001}
	// 另一人照常：text 广播只到 1002，不到已离开的 1001。
	room.inbox <- roomMsg{kind: roomMsgText, connID: 1002, playerID: 1002, data: "sync"}
	if got := next(t, sendB, "1002"); got.Type != "player_leave" || got.PlayerID != 1001 {
		t.Fatalf("1002 got %+v, want player_leave for 1001 first", got)
	}
	if got := next(t, sendB, "1002"); got.Type != "text" {
		t.Fatalf("1002 got %+v, want the text broadcast", got)
	}
	select {
	case got := <-sendA:
		t.Errorf("player who left still received %+v", got)
	default:
	}

	close(room.inbox)
	select {
	case <-room.done:
	case <-time.After(2 * time.Second):
		t.Fatal("room did not stop")
	}
	// 房间 G 已退出，才读它的状态。
	if _, ok := room.players[1001]; ok {
		t.Error("player 1001 still has a seat after leaving (would sit in the 3-minute retention)")
	}
	if _, ok := room.connSet[1001]; ok {
		t.Error("connSet still has 1001 after its Disconnect arrived")
	}
	if _, ok := room.players[1002]; !ok {
		t.Error("player 1002 lost the seat because someone else left")
	}
	if _, ok := room.claimed[1001]; ok {
		t.Error("the claim sent after leaving was processed")
	}
}
