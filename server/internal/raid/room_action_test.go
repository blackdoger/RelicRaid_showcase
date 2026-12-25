package raid

import (
	"fmt"
	"testing"
	"time"

	"relicraid/internal/protocol"
)

var actionNames = map[roomMsgKind]string{
	roomMsgEnterBoss: "enter_boss",
	roomMsgAttack:    "attack",
	roomMsgClaim:     "claim",
	roomMsgLeave:     "leave",
	roomMsgRoll:      "roll",
	roomMsgStagger:   "stagger", // 不是客户端消息：任何阶段都不接受
	roomMsgRetry:     "retry",
}

// 阶段 × 动作的完整表。表外的阶段（零值）一律不接受：未知状态默认拒绝。
func TestPhaseAllows(t *testing.T) {
	allowed := map[roomPhase]map[roomMsgKind]bool{
		phaseWaiting:   {roomMsgEnterBoss: true, roomMsgRoll: true},
		phaseFighting:  {roomMsgAttack: true, roomMsgRoll: true},
		phaseRewarding: {roomMsgClaim: true, roomMsgLeave: true, roomMsgRoll: true},
		phaseWiped:     {roomMsgRetry: true, roomMsgLeave: true},
		phaseFinished:  {},
		0:              {},
	}
	for phase, row := range allowed {
		for kind, name := range actionNames {
			if got := phaseAllows(phase, kind); got != row[kind] {
				t.Errorf("phaseAllows(phase=%d, %s)=%t, want %t", phase, name, got, row[kind])
			}
		}
	}
}

// startRoomWithPlayer 启动一个已在 phase 阶段、玩家 1001 经连接 41 在场的房间 G，返回该连接的下行队列与踢出通道。
// 直接在 go Run() 之前写好房间状态，不经过 Join：本测试只关心动作的阶段判定，不受进房规则变化影响。
func startRoomWithPlayer(t *testing.T, phase roomPhase) (*Room, chan protocol.ResponseJson, chan KickReason) {
	t.Helper()
	room := New("room_1", Config{})
	room.settle = settleUntilTestEnds(t) // 见其注释：领奖阶段放行的 claim 会派出跑腿 G
	send := make(chan protocol.ResponseJson, 32)
	room.phase = phase
	room.boss.hp = bossMaxHP
	room.roster[1001] = struct{}{}
	room.players[1001] = &playerState{hp: playerMaxHP} // hp 0 表示死亡（3c-5）
	room.playerConn[1001] = 41
	room.connSet[41] = struct{}{}
	kicked := make(chan KickReason, 1)
	room.connKick[41] = kicked
	room.connSend[41] = send
	manualTicks(room)
	go room.Run()
	t.Cleanup(func() {
		close(room.inbox)
		select {
		case <-room.done:
		case <-time.After(2 * time.Second):
			t.Error("room did not stop")
		}
	})
	return room, send, kicked
}

// readUntilText 读这条连接的下行队列直到收到 text，返回之前收到的 wrong_phase 个数。
// text 是同步点：房间按顺序处理 inbox、按顺序推进 send，先发的动作的结果一定先到。
// 其他事件（以后的阶段广播、领奖结果等）跳过，不影响本测试。
func readUntilText(t *testing.T, send <-chan protocol.ResponseJson) int {
	t.Helper()
	wrong := 0
	for {
		select {
		case resp := <-send:
			if resp.Type == "text" {
				return wrong
			}
			if resp.Type == "error" && resp.Code == "wrong_phase" {
				wrong++
			}
		case <-time.After(2 * time.Second):
			t.Fatal("text broadcast did not arrive")
		}
	}
}

// 每个阶段：表里不接受的动作各回一次 wrong_phase；接受的动作不回 wrong_phase。连接都不断开。
// leave 不在"接受"这一侧测：放行后玩家会离开房间，之后的 text 不再被处理，同步点失效。
func TestRoomRejectsActionsOutsideTheirPhase(t *testing.T) {
	for _, phase := range []roomPhase{phaseWaiting, phaseFighting, phaseRewarding, phaseFinished} {
		t.Run(fmt.Sprintf("phase_%d", phase), func(t *testing.T) {
			room, send, kicked := startRoomWithPlayer(t, phase)
			// 先发全部被拒的动作，再发允许的：允许的动作会改变阶段（如 enter_boss 转入 fighting），
			// 若先发它，后面的动作就是在新阶段里判定的。顺序固定，不用 map 遍历（顺序随机）。
			var rejected, allowed []roomMsgKind
			for _, kind := range []roomMsgKind{roomMsgEnterBoss, roomMsgAttack, roomMsgClaim, roomMsgLeave} {
				shouldAllow := (phase == phaseWaiting && kind == roomMsgEnterBoss) ||
					(phase == phaseFighting && kind == roomMsgAttack) ||
					(phase == phaseRewarding && (kind == roomMsgClaim || kind == roomMsgLeave))
				switch {
				case !shouldAllow:
					rejected = append(rejected, kind)
				case kind != roomMsgLeave:
					allowed = append(allowed, kind)
				}
			}
			for _, kind := range append(rejected, allowed...) {
				room.inbox <- roomMsg{kind: kind, connID: 41, playerID: 1001}
			}
			// 推进一个 tick，让放进缓冲的那条真的执行：执行之后也不能回 wrong_phase。
			stepTicks(t, room, 1)
			room.inbox <- roomMsg{kind: roomMsgText, connID: 41, playerID: 1001, data: "sync"}
			if got := readUntilText(t, send); got != len(rejected) {
				t.Errorf("wrong_phase replies=%d, want %d (one per rejected action, none for allowed ones)", got, len(rejected))
			}
			select {
			case reason := <-kicked:
				t.Errorf("connection was kicked (%d) for a wrong-phase action", reason)
			default:
			}
		})
	}
}

// 被接替的旧连接发来的动作：不处理、也不回错误（与 text 一致，旧连接已不代表这个玩家）。
func TestRoomIgnoresActionsFromStaleConnection(t *testing.T) {
	room, send, _ := startRoomWithPlayer(t, phaseFighting)
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 40, playerID: 1001}
	stepTicks(t, room, 1)
	room.inbox <- roomMsg{kind: roomMsgText, connID: 41, playerID: 1001, data: "sync"}
	if got := readUntilText(t, send); got != 0 {
		t.Errorf("stale connection got %d wrong_phase replies on the current connection's queue, want 0", got)
	}
}
