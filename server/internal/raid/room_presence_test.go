package raid

import (
	"math"
	"reflect"
	"testing"
	"time"

	"relicraid/internal/protocol"
)

// 客户端靠快照知道房里每个人在哪，靠 player_join / player_leave 知道有人来了、走了。
// 规则：快照带 tick 与 players（房内每人，按 player_id 升序）；新玩家第一次进房广播 player_join（发给所有人，
// 含他自己，客户端见到自己的 ID 就丢弃）；重连不发；从 players 里删掉一个人（主动 leave、保留期到期）广播 player_leave。

// 期望的出生朝向：从出生点指向 boss 出生点的单位向量。
func spawnFacing(pos vector2) vector2 {
	d := vector2{bossSpawnPos.X - pos.X, bossSpawnPos.Y - pos.Y}
	l := math.Hypot(d.X, d.Y)
	return vector2{d.X / l, d.Y / l}
}

func playerJSON(id int, pos, facing vector2, hp, stamina int) protocol.PlayerJson {
	return protocol.PlayerJson{
		PlayerID: id,
		Pos:      protocol.PosJson{X: pos.X, Y: pos.Y},
		Facing:   protocol.PosJson{X: facing.X, Y: facing.Y},
		HP:       hp,
		Stamina:  stamina,
	}
}

// joinRoomWithSend 同 joinRoom，另返回这条新连接的下行队列。
func joinRoomWithSend(t *testing.T, room *Room, connID, playerID int) (JoinResult, chan protocol.ResponseJson) {
	t.Helper()
	joined := make(chan JoinResult, 1)
	send := make(chan protocol.ResponseJson, 32)
	room.inbox <- roomMsg{kind: roomMsgJoin, connID: connID, playerID: playerID, joined: joined,
		kicked: make(chan KickReason, 1), send: send}
	select {
	case result := <-joined:
		return result, send
	case <-time.After(2 * time.Second):
		t.Fatal("join got no result")
		return JoinResult{}, nil
	}
}

// 快照列出房里每个人（含断线保留中的人），按 player_id 升序，字段逐个对上；tick 是房间当前的 tick。
// 1002 的 hp 与 stamina 取不同的值、朝向与 1001 不同：字段填错位置会被抓住。
func TestSnapshotListsEveryPlayer(t *testing.T) {
	room, _ := startFightRoomSetup(t, Config{}, phaseWaiting, 0, []int{1001, 1002}, []int{1001}, func(room *Room) {
		p := room.players[1002]
		p.pos = vector2{3, 4}
		p.facing = vector2{1, 0}
		p.hp = 40
		p.disconnectTimeAt = fixedNow // 断线保留中
	})
	stepTicks(t, room, 5)
	result := joinRoom(t, room, 77, 1002)
	if result.Err != nil {
		t.Fatalf("join: %v", result.Err)
	}
	if result.SnapShot.Tick != 5 {
		t.Errorf("snapshot tick=%d, want 5 (the room's current tick)", result.SnapShot.Tick)
	}
	want := []protocol.PlayerJson{
		playerJSON(1001, inReach, vector2{0, 1}, playerMaxHP, staminaMax),
		playerJSON(1002, vector2{3, 4}, vector2{1, 0}, 40, staminaMax),
	}
	if !reflect.DeepEqual(result.SnapShot.Players, want) {
		t.Errorf("snapshot players=%+v, want %+v (everyone in the room, sorted by player_id)", result.SnapShot.Players, want)
	}
}

// 第一次进房的人在快照里站在出生点、面朝 boss：客户端不知道名单排序，算不出自己的出生点，只能靠快照。
// 第二个人进来时，快照里有两个人。
func TestFirstJoinSnapshotShowsSpawn(t *testing.T) {
	room, _ := startFightRoomSetup(t, Config{}, phaseWaiting, 0, []int{1001, 1002}, nil, func(room *Room) {
		clear(room.players) // 名单上有两人，但还没人进过房
	})
	spawn0, spawn1 := playerSpawns[0], playerSpawns[1]
	result := joinRoom(t, room, 1002, 1002)
	want := []protocol.PlayerJson{playerJSON(1002, spawn1, spawnFacing(spawn1), playerMaxHP, staminaMax)}
	if result.Err != nil || !reflect.DeepEqual(result.SnapShot.Players, want) {
		t.Fatalf("first join: err=%v players=%+v, want %+v", result.Err, result.SnapShot.Players, want)
	}
	result = joinRoom(t, room, 1001, 1001)
	want = []protocol.PlayerJson{
		playerJSON(1001, spawn0, spawnFacing(spawn0), playerMaxHP, staminaMax),
		playerJSON(1002, spawn1, spawnFacing(spawn1), playerMaxHP, staminaMax),
	}
	if result.Err != nil || !reflect.DeepEqual(result.SnapShot.Players, want) {
		t.Errorf("second join: err=%v players=%+v, want %+v", result.Err, result.SnapShot.Players, want)
	}
}

// 新玩家第一次进房：房里已有的人收到 player_join，内容和快照里他那一项相同；他自己也收到一条。
func TestNewPlayerJoinBroadcastsToEveryone(t *testing.T) {
	room, sends := startFightRoomSetup(t, Config{}, phaseWaiting, 0, []int{1001, 1002}, []int{1001}, func(room *Room) {
		delete(room.players, 1002)
	})
	stepTicks(t, room, 3)
	result, send1002 := joinRoomWithSend(t, room, 1002, 1002)
	if result.Err != nil {
		t.Fatalf("join: %v", result.Err)
	}
	spawn := playerSpawns[1]
	pj := playerJSON(1002, spawn, spawnFacing(spawn), playerMaxHP, staminaMax)
	want := protocol.ResponseJson{Type: "player_join", Tick: 3, Player: &pj}
	if got := next(t, sends[1001], "1001"); !reflect.DeepEqual(got, want) {
		t.Errorf("1001 got %+v (player=%+v), want %+v (player=%+v)", got, got.Player, want, pj)
	}
	if got := next(t, send1002, "1002"); !reflect.DeepEqual(got, want) {
		t.Errorf("1002 itself got %+v, want the same player_join", got)
	}
}

// 重连（players 里已有这个人）不发 player_join：队友的客户端一直都有他，位置也没变（掉线即停）。
func TestRejoinDoesNotBroadcastPlayerJoin(t *testing.T) {
	room, sends := startFightRoomSetup(t, Config{}, phaseWaiting, 0, []int{1001, 1002}, []int{1001}, func(room *Room) {
		room.players[1002].disconnectTimeAt = fixedNow
	})
	result, send1002 := joinRoomWithSend(t, room, 77, 1002)
	if result.Err != nil {
		t.Fatalf("rejoin: %v", result.Err)
	}
	syncInbox(t, room)
	wantQuiet(t, sends[1001], "1001 after 1002 reconnected")
	wantQuiet(t, send1002, "1002 after reconnecting")
}

// 领奖阶段主动 leave：留下的人收到 player_leave（tick 是执行 leave 的那个 tick）。
func TestLeaveBroadcastsPlayerLeave(t *testing.T) {
	room, sends := startFightRoom(t, phaseRewarding, 0, []int{1001, 1002}, []int{1001, 1002})
	stepTicks(t, room, 2)
	room.inbox <- roomMsg{kind: roomMsgLeave, connID: 1002, playerID: 1002}
	stepTicks(t, room, 1) // leave 进输入缓冲，第 3 个 tick 执行
	want := protocol.ResponseJson{Type: "player_leave", Tick: 3, PlayerID: 1002}
	if got := next(t, sends[1001], "1001"); !reflect.DeepEqual(got, want) {
		t.Errorf("1001 got %+v, want %+v", got, want)
	}
}

// 断线保留期到期被清出 players：也是"永远离开"，同样广播 player_leave。到期检查每秒一次（第 24 个 tick）。
func TestExpiredPlayerBroadcastsPlayerLeave(t *testing.T) {
	room, sends := startFightRoomSetup(t, Config{}, phaseRewarding, 0, []int{1001, 1002}, []int{1001}, func(room *Room) {
		room.players[1002].disconnectTimeAt = fixedNow.Add(-playerRententime - time.Second)
	})
	stepTicks(t, room, ticksPerSecond-1)
	wantQuiet(t, sends[1001], "before the once-per-second check")
	stepTicks(t, room, 1)
	want := protocol.ResponseJson{Type: "player_leave", Tick: ticksPerSecond, PlayerID: 1002}
	if got := next(t, sends[1001], "1001"); !reflect.DeepEqual(got, want) {
		t.Errorf("1001 got %+v, want %+v", got, want)
	}
}
