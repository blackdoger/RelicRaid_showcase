package raid

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"relicraid/internal/protocol"
)

// joinRoom 让 playerID 经 connID 向房间发 Join，返回房间给出的结果。
func joinRoom(t *testing.T, room *Room, connID, playerID int) JoinResult {
	t.Helper()
	joined := make(chan JoinResult, 1)
	room.inbox <- roomMsg{kind: roomMsgJoin, connID: connID, playerID: playerID, joined: joined,
		kicked: make(chan KickReason, 1), send: make(chan protocol.ResponseJson, 32)}
	select {
	case result := <-joined:
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("join got no result")
		return JoinResult{}
	}
}

// 重连者的快照要能让他接着打：阶段、boss 血量（在 boss 对象里）、剩余时间都在里面，剩余时间按房间时钟现场算。
func TestRejoinSnapshotCarriesFightState(t *testing.T) {
	room, _ := startFightRoom(t, phaseWaiting, 0, []int{1001, 1002}, []int{1001, 1002})
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1+attackSpec().startup+1) // 前摇过完、判定第一帧扣血
	room.inbox <- roomMsg{kind: roomMsgDisconnect, connID: 1002, playerID: 1002}
	result := joinRoom(t, room, 77, 1002)
	want := protocol.PlayerSnapShot{Phase: "fighting", RemainingMs: fightDuration.Milliseconds(), HP: playerMaxHP}
	// tick 与 players 由 room_presence_test.go 检查，boss 与 claim 由 room_snapshot_more_test.go 检查，这里只看战斗状态。
	got := result.SnapShot
	if b := got.Boss; b == nil || b.HP != bossMaxHP-attackDamage || b.MaxHP != bossMaxHP {
		t.Errorf("rejoin boss = %+v, want hp %d and max_hp %d", b, bossMaxHP-attackDamage, bossMaxHP)
	}
	got.Tick, got.Players, got.Boss, got.Claim = 0, nil, nil, ""
	if result.Err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("rejoin result=%+v, want snapshot %+v", result, want)
	}
}

// 阶段 × Join：waiting 放行；fighting / rewarding 只放行 players 里仍有记录的人；finished 一律拒绝。
// "有记录"包括在线接替自己（换设备）和断线保留期内重连；保留期已过、记录被清掉的人即使在名单上也拒绝。
func TestJoinFollowsPhase(t *testing.T) {
	type seat int
	const (
		noSeat seat = iota
		retained
		expired
		online
	)
	cases := []struct {
		name    string
		phase   roomPhase
		seat    seat
		wantErr error
	}{
		{"waiting_first_arrival", phaseWaiting, noSeat, nil},
		{"fighting_retained", phaseFighting, retained, nil},
		{"fighting_replaces_own_connection", phaseFighting, online, nil},
		{"fighting_seat_expired", phaseFighting, expired, ErrSeatExpired},
		{"fighting_never_arrived", phaseFighting, noSeat, ErrSeatExpired},
		{"rewarding_retained", phaseRewarding, retained, nil},
		{"rewarding_seat_expired", phaseRewarding, expired, ErrSeatExpired},
		{"wiped_retained", phaseWiped, retained, nil},
		{"wiped_seat_expired", phaseWiped, expired, ErrSeatExpired},
		{"finished_retained", phaseFinished, retained, ErrRunFinished},
		{"finished_online", phaseFinished, online, ErrRunFinished},
		// 零值阶段说明房间没初始化，是服务器自己的 bug：不确定就拒绝，不能放人进来。
		{"unknown_phase", 0, retained, errUnknownPhase},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			present := []int{1001}
			if tc.seat == online {
				present = append(present, 1002)
			}
			room, _ := startFightRoomStopped(t, tc.phase, []int{1001, 1002}, present)
			switch tc.seat {
			case noSeat:
				delete(room.players, 1002)
			case retained:
				room.players[1002].disconnectTimeAt = fixedNow.Add(-time.Minute)
			case expired:
				room.players[1002].disconnectTimeAt = fixedNow.Add(-playerRententime - time.Second)
			}
			go room.Run()
			t.Cleanup(func() { close(room.inbox); <-room.done })
			result := joinRoom(t, room, 77, 1002)
			if !errors.Is(result.Err, tc.wantErr) {
				t.Fatalf("join err=%v, want %v", result.Err, tc.wantErr)
			}
			if tc.wantErr == nil && result.SnapShot.Phase != phaseNames[tc.phase] {
				t.Errorf("snapshot phase=%q, want %q", result.SnapShot.Phase, phaseNames[tc.phase])
			}
		})
	}
}

// 拒绝必须不留下任何登记：连接 G 收到拒绝后直接退出，不会发 Disconnect，留下的 connSet 会永远挡住回收。
func TestRefusedJoinLeavesNoTrace(t *testing.T) {
	room, _ := startFightRoomStopped(t, phaseFinished, []int{1001, 1002}, []int{1001})
	room.players[1002].disconnectTimeAt = fixedNow.Add(-time.Minute)
	go room.Run()
	if result := joinRoom(t, room, 77, 1002); !errors.Is(result.Err, ErrRunFinished) {
		t.Fatalf("join err=%v, want run finished", result.Err)
	}
	close(room.inbox)
	<-room.done
	if _, ok := room.connSet[77]; ok {
		t.Error("refused connection 77 is in connSet")
	}
	if _, ok := room.connSend[77]; ok {
		t.Error("refused connection 77 has a send queue")
	}
	if conn, ok := room.playerConn[1002]; ok {
		t.Errorf("refused join set playerConn[1002]=%d", conn)
	}
}

// startFightRoomStopped 与 startFightRoom 相同，但不启动房间 G、不注册收尾：调用方先改状态，再 go room.Run()。
func startFightRoomStopped(t *testing.T, phase roomPhase, roster []int, online []int) (*Room, map[int]chan protocol.ResponseJson) {
	t.Helper()
	room := New("room_1", Config{})
	room.settle = settleUntilTestEnds(t) // 见其注释；要看结算结果的测试用 startClaimRoom
	room.phase = phase
	room.boss.hp = bossMaxHP
	room.now = func() time.Time { return fixedNow }
	if phase == phaseFighting || phase == phaseRewarding {
		room.deadline = fixedNow.Add(time.Minute)
	}
	for _, p := range roster {
		room.roster[p] = struct{}{}
		room.players[p] = &playerState{stamina: staminaMax, pos: inReach, facing: vector2{0, 1}, hp: playerMaxHP}
	}
	manualTicks(room)
	sends := make(map[int]chan protocol.ResponseJson)
	kickOf[room] = make(map[int]chan KickReason)
	for _, p := range online {
		send := make(chan protocol.ResponseJson, 32)
		sends[p] = send
		kick := make(chan KickReason, 1)
		kickOf[room][p] = kick
		room.playerConn[p] = p
		room.connSet[p] = struct{}{}
		room.connKick[p] = kick
		room.connSend[p] = send
	}
	return room, sends
}

// kickOf 保留每条连接踢出通道的接收端（房间里存的是只能发送的一端），供测试检查谁被踢、因为什么。
// 只在测试 G 里读写（房间 G 只拿到发送端），测试串行运行，不需要加锁。
var kickOf = map[*Room]map[int]chan KickReason{}
