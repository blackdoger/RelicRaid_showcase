package raid

import (
	"maps"
	"relicraid/internal/protocol"
	"slices"
	"time"
)

const ticksPerSecond = 24
const tickInterval = time.Second / ticksPerSecond
const maxCatchUpTicks = 12
const inputBufferLimit = 3

// handleAction 处理玩家动作。先确认发送者是该玩家的当前连接（被接替的旧连接发来的动作直接丢弃，
// 与 text 一致），再查阶段：不接受就只给这条连接回 wrong_phase，不改任何状态、不断开连接。
// 走 send 而不是专用回复通道：连接 G 发完动作不等待，错误与广播事件同一队列，顺序与房间处理顺序一致。
func (room *Room) handleAction(message roomMsg) {
	currentConnID, ok := room.playerConn[message.playerID]
	if !ok || currentConnID != message.connID {
		return
	}
	if (message.kind == roomMsgAttack || message.kind == roomMsgRoll) && room.players[message.playerID].hp == 0 {
		return
	}
	if !phaseAllows(room.phase, message.kind) {
		room.pushTo(message.connID, protocol.ResponseJson{Type: "error", Code: "wrong_phase"})
		return
	}
	if len(room.inputs[message.playerID]) >= inputBufferLimit {
		return
	}
	room.inputs[message.playerID] = append(room.inputs[message.playerID], message)
}
func (room *Room) tickInputs() {
	//以下为其他信息处理相关逻辑
	ids := slices.Sorted(maps.Keys(room.inputs))
	for _, id := range ids {
		input := room.inputs[id]
		validMsg := input[0]
		if len(input) > 1 {
			room.inputs[id] = input[1:]
		} else {
			delete(room.inputs, id)
		}
		room.execAction(validMsg)
	}
}
func (room *Room) tickHouseKeeping() {
	//以下为每一秒进行的例行检查
	if room.tick%ticksPerSecond == 0 {
		room.cleanExpiredPlayers(room.now())
		if room.recycleCh != nil && isEmpty(room) {
			select {
			case room.recycleCh <- room:
			default:
			}
		}
	}
}
func (room *Room) ticksDue(t time.Time) int64 {
	if room.tickAnchor.IsZero() {
		room.tickAnchor = t
		room.anchorTick = room.tick + 1
		return 1
	}
	//这是从锚点到现在的帧数，正常应该是1，在服务器卡顿的时候会变大
	tickCount := t.Sub(room.tickAnchor) + tickInterval/2
	tickCount /= tickInterval
	tickCount = min(12, tickCount)
	room.tickAnchor = t
	room.anchorTick += int64(tickCount)
	return int64(tickCount)
}
func (room *Room) onTick() {
	room.tick++
	room.checkDeadlines()
	room.tickStamina()
	room.tickMovement()
	room.tickActions()
	room.tickBoss()
	room.tickInputs()
	room.tickHouseKeeping()
}
