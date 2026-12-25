package raid

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"relicraid/internal/protocol"
)

// 每个 tick 满速走的距离。
const stepDist = moveSpeed / ticksPerSecond

func nearly(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// startMoveRoom 启动一个手动推进 tick 的房间，名单上的人都在线、都站在 pos。
func startMoveRoom(t *testing.T, phase roomPhase, players []int, pos vector2) (*Room, map[int]chan protocol.ResponseJson) {
	t.Helper()
	room, sends := startFightRoomStopped(t, phase, players, players)
	for _, p := range players {
		room.players[p].pos = pos
	}
	go room.Run()
	t.Cleanup(func() { close(room.inbox); <-room.done })
	return room, sends
}

func sendMove(room *Room, player int, x, y float64) {
	room.inbox <- roomMsg{kind: roomMsgMove, connID: player, playerID: player, dir: vector2{x, y}}
}

// 读下一条 pos 事件，检查是谁、在哪、哪个 tick。
func wantPos(t *testing.T, send <-chan protocol.ResponseJson, player int, x, y float64, tick int64) {
	t.Helper()
	got := next(t, send, "pos")
	if got.Type != "pos" || got.PlayerID != player || got.Pos == nil || !nearly(got.Pos.X, x) || !nearly(got.Pos.Y, y) || got.Tick != tick {
		t.Fatalf("got %+v (pos %+v), want pos of %d at (%.4f, %.4f) on tick %d", got, got.Pos, player, x, y, tick)
	}
}

// 出生点按名单里 playerID 从小到大分配：第一个人在 playerSpawns[0]，第二个人在 playerSpawns[1]，与进房先后无关。
// 出生时面朝 boss（单位向量）。不动就不推 pos。
func TestPlayersSpawnByRosterOrder(t *testing.T) {
	room := New("room_1", Config{})
	room.roster[1002] = struct{}{}
	room.roster[1001] = struct{}{}
	manualTicks(room)
	go room.Run()
	for _, p := range []int{1002, 1001} { // 后排的人先进来
		joined := make(chan JoinResult, 1)
		room.inbox <- roomMsg{kind: roomMsgJoin, connID: p, playerID: p, joined: joined, kicked: make(chan KickReason, 1), send: make(chan protocol.ResponseJson, 32)}
		<-joined
	}
	stepTicks(t, room, 1)
	close(room.inbox)
	<-room.done
	for i, p := range []int{1001, 1002} {
		got := room.players[p]
		if got.pos != playerSpawns[i] {
			t.Errorf("player %d spawned at %+v, want %+v (slot %d by playerID order)", p, got.pos, playerSpawns[i], i)
		}
		to := vector2{bossSpawnPos.X - playerSpawns[i].X, bossSpawnPos.Y - playerSpawns[i].Y}
		l := math.Hypot(to.X, to.Y)
		if !nearly(got.facing.X, to.X/l) || !nearly(got.facing.Y, to.Y/l) {
			t.Errorf("player %d faces %+v, want towards the boss (%.4f, %.4f)", p, got.facing, to.X/l, to.Y/l)
		}
	}
}

// move 只改方向，不进动作缓冲；位移在 tick 上发生，每个 tick 走 moveSpeed/ticksPerSecond，并广播给所有人。
// 方向保持到下一次 move：按住摇杆不用每个 tick 重发。
func TestMoveAdvancesEachTick(t *testing.T) {
	room, sends := startMoveRoom(t, phaseWaiting, []int{1001, 1002}, vector2{20, 20})
	sendMove(room, 1001, 1, 0)
	stepTicks(t, room, 0)
	wantQuiet(t, sends[1001], "move must not take effect before a tick")

	stepTicks(t, room, 1)
	for _, p := range []int{1001, 1002} {
		wantPos(t, sends[p], 1001, 20+stepDist, 20, 1)
	}
	stepTicks(t, room, 1)
	wantPos(t, sends[1001], 1001, 20+2*stepDist, 20, 2)
	wantQuiet(t, sends[1001], "only the moving player is reported")
}

// WASD：客户端每个轴发 -1、0 或 1。服务器不信客户端只发这几个值：非零方向一律缩放到长度 1。
// 所以斜着走（W+D 是 (1,1)）不会快 41%，改过的客户端发 (10,0) 也只是满速；长度为 0 就停下、不再推 pos。
func TestMoveDirectionNormalised(t *testing.T) {
	room, sends := startMoveRoom(t, phaseWaiting, []int{1001, 1002, 1003}, vector2{20, 20})
	sendMove(room, 1001, 1, 1)   // W+D
	sendMove(room, 1002, 10, 0)  // 改过的客户端
	sendMove(room, 1003, 0.5, 0) // 不是 ±1 的值：也按满速，不按比例
	stepTicks(t, room, 1)
	d := stepDist / math.Sqrt2
	wantPos(t, sends[1001], 1001, 20+d, 20+d, 1)
	wantPos(t, sends[1001], 1002, 20+stepDist, 20, 1)
	wantPos(t, sends[1001], 1003, 20+stepDist, 20, 1)

	for _, p := range []int{1001, 1002, 1003} {
		sendMove(room, p, 0, 0)
	}
	stepTicks(t, room, 2)
	wantQuiet(t, sends[1001], "releasing every key stops the player")
}

// 撞墙：位置限制在 [0, arenaSize]。斜着撞墙时，撞墙的那一轴停在墙上，另一轴照走（贴墙滑），停下来就不再推 pos。
func TestMoveClampsAtWalls(t *testing.T) {
	room, sends := startMoveRoom(t, phaseWaiting, []int{1001}, vector2{arenaSize - stepDist/2, 20})
	sendMove(room, 1001, 1, 0)
	stepTicks(t, room, 1)
	wantPos(t, sends[1001], 1001, arenaSize, 20, 1) // 不穿墙，正好停在墙上
	stepTicks(t, room, 1)
	wantQuiet(t, sends[1001], "pressing into the wall does not change the position, so no pos")

	sendMove(room, 1001, 3, 4) // 斜着往右上推：x 已在墙上不动，y 照走
	stepTicks(t, room, 1)
	wantPos(t, sends[1001], 1001, arenaSize, 20+0.8*stepDist, 3)
}

// 一个 tick 里改了好几次方向，只算最后一次（方向是状态，新的覆盖旧的）。
// 移动不占动作缓冲：按着摇杆时攻击照样在下一个 tick 生效，而且先移动、后结算动作。
func TestMoveLatestWinsAndDoesNotBlockActions(t *testing.T) {
	room, sends := startMoveRoom(t, phaseFighting, []int{1001}, vector2{20, 20})
	sendMove(room, 1001, 1, 0)
	sendMove(room, 1001, -1, 0)
	sendMove(room, 1001, 0, 1)
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	wantPos(t, sends[1001], 1001, 20, 20+stepDist, 1)
	if got := next(t, sends[1001], "attack"); got.Type != "action" || got.Tick != 1 {
		t.Errorf("attack after moves: got %+v, want the attack to start (action) on tick 1, after the pos", got)
	}
}

// 同一个 tick 里多人移动，按 playerID 顺序推送，和到达先后无关。
func TestMoveOrderedByPlayerID(t *testing.T) {
	room, sends := startMoveRoom(t, phaseWaiting, []int{1001, 1002}, vector2{20, 20})
	sendMove(room, 1002, 1, 0)
	sendMove(room, 1001, -1, 0)
	stepTicks(t, room, 1)
	wantPos(t, sends[1001], 1001, 20-stepDist, 20, 1)
	wantPos(t, sends[1001], 1002, 20+stepDist, 20, 1)
}

// 掉线的人留在原地：不会顺着最后一次方向一直走到墙边。
func TestDisconnectStopsMovement(t *testing.T) {
	room, sends := startMoveRoom(t, phaseFighting, []int{1001, 1002}, vector2{20, 20})
	sendMove(room, 1002, 1, 0)
	stepTicks(t, room, 1)
	wantPos(t, sends[1001], 1002, 20+stepDist, 20, 1)
	room.inbox <- roomMsg{kind: roomMsgDisconnect, connID: 1002, playerID: 1002}
	stepTicks(t, room, 3)
	wantQuiet(t, sends[1001], "a disconnected player keeps moving")
}

// 换设备接替：旧设备按着摇杆时新设备登录，角色要从静止开始，不能顺着旧设备的方向一直走，
// 直到新设备发来第一条 move。规则和掉线一样。
func TestReplacementStopsMovement(t *testing.T) {
	room, sends := startMoveRoom(t, phaseFighting, []int{1001, 1002}, vector2{20, 20})
	sendMove(room, 1001, 1, 0)
	stepTicks(t, room, 1)
	wantPos(t, sends[1002], 1001, 20+stepDist, 20, 1)
	joined := make(chan JoinResult, 1)
	room.inbox <- roomMsg{kind: roomMsgJoin, connID: 77, playerID: 1001, joined: joined, kicked: make(chan KickReason, 1), send: make(chan protocol.ResponseJson, 32)}
	<-joined
	stepTicks(t, room, 2)
	wantQuiet(t, sends[1002], "the character kept walking in the old device's direction after a replacement")
}

// 被接替的旧连接、finished 阶段的 move 都直接丢掉，不回 wrong_phase（移动是高频输入，回错误会刷屏）。
func TestMoveIgnoredFromStaleConnectionAndWhenFinished(t *testing.T) {
	room, sends := startMoveRoom(t, phaseFighting, []int{1001}, vector2{20, 20})
	room.inbox <- roomMsg{kind: roomMsgMove, connID: 40, playerID: 1001, dir: vector2{1, 0}}
	stepTicks(t, room, 1)
	wantQuiet(t, sends[1001], "a replaced connection must not steer the player")

	finished, finishedSends := startMoveRoom(t, phaseFinished, []int{1001}, vector2{20, 20})
	sendMove(finished, 1001, 1, 0)
	stepTicks(t, finished, 1)
	wantQuiet(t, finishedSends[1001], "moving after the run is over")
}

// 坐标 0 是合法位置（贴着左墙），必须真的出现在 JSON 里。
func TestPosZeroIsSerialized(t *testing.T) {
	data, err := json.Marshal(protocol.ResponseJson{Type: "pos", Pos: &protocol.PosJson{X: 0, Y: 0}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"pos":{"x":0,"y":0}`) {
		t.Errorf("json=%s, want pos {x:0, y:0} present", data)
	}
}
