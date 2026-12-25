package raid

import (
	"maps"
	"math"
	"relicraid/internal/protocol"
	"slices"
)

const preInputWindow = 10
const staminaMax = 100
const staminaRegenDelay = 12
const staminaRegenPerTick = 1
const rollDistance = 3.0
const attackDamage = 100 // 单次攻击伤害由服务端决定。
// playerStagger 是玩家受击后的硬直帧数。
// 命中后接上来的下一刀，前摇 < 硬直才躲不掉（硬直中预输入的翻滚在硬直结束那个 tick 开始，第 5 帧才无敌）：
// 普通刀前摇 20，所以至少 21。
const playerStagger = 21

type actionSpec struct {
	startup    int
	active     int
	recovery   int
	stamina    int
	cancelable int
}

// total 是动作的总帧数。由三段算出而不另存：另存一份就可能和三段对不上。
func (s actionSpec) total() int { return s.startup + s.active + s.recovery }

var actionSpecs = map[roomMsgKind]actionSpec{
	roomMsgAttack: {startup: 8, active: 3, recovery: 12, stamina: 20},
	// 滚动段 12 帧无敌：要完整盖住 boss 的 5 帧判定，可按的时机有 12-5+1 = 8 个 tick（333ms）
	roomMsgRoll:    {startup: 4, active: 12, recovery: 4, stamina: 15, cancelable: 4},
	roomMsgStagger: {recovery: playerStagger, cancelable: 0},
}
var actionWireNames = map[roomMsgKind]string{
	roomMsgRoll:    "roll",
	roomMsgAttack:  "attack",
	roomMsgStagger: "stagger",
}

func (room *Room) startAction(playerID int, p *playerState, kind roomMsgKind) {
	acSe, ok := actionSpecs[kind]
	if !ok {
		return
	}
	p.action = kind
	p.actionFrame = 0
	p.stamina = max(0, p.stamina-acSe.stamina)
	rtp := p.stamina
	if kind == roomMsgRoll {
		if p.moveDir.X == 0 && p.moveDir.Y == 0 {

			p.rollDir = vector2{-p.facing.X, -p.facing.Y}
		} else {
			rollLengthX := p.moveDir.X / math.Hypot(p.moveDir.X, p.moveDir.Y)
			rollLengthY := p.moveDir.Y / math.Hypot(p.moveDir.X, p.moveDir.Y)
			p.rollDir = vector2{rollLengthX, rollLengthY}
			p.facing = vector2{rollLengthX, rollLengthY}
		}
	}
	resp := protocol.ResponseJson{
		Type:     "action",
		Action:   actionWireNames[p.action],
		PlayerID: playerID,
		Tick:     room.tick,
		Stamina:  &rtp,
	}
	for connID := range room.connSend {
		room.pushTo(connID, resp)
	}
}

// onAttack：服务器决定伤害，广播结果（boss_hp 发绝对值，客户端直接覆盖，不自己做减法）；血量归零转入领奖。
// 先推 attack_result 再推 phase：同一条 send 队列，客户端一定先看到 boss 倒下，再看到祭坛出现。
func (room *Room) onAttack(playerID int) {
	room.boss.hp -= attackDamage
	if room.boss.hp < 0 {
		room.boss.hp = 0
	}
	hp := room.boss.hp
	room.broadcast(protocol.ResponseJson{Type: "attack_result", RoomID: room.id, PlayerID: playerID, Damage: attackDamage, BossHP: &hp, Tick: room.tick})
	if room.boss.hp == 0 {
		room.enterPhase(phaseRewarding)
		return
	}
	room.addPoise()
}
func inCancelWindow(p *playerState) bool {
	spec := actionSpecs[p.action]
	if p.actionFrame > spec.total()-spec.cancelable {
		return true
	}
	return false
}
func isInvincible(p *playerState) bool {
	//翻滚无敌检测函数
	if p.action != roomMsgRoll {
		return false
	}
	rollFrm := p.actionFrame
	spec := actionSpecs[roomMsgRoll]
	if rollFrm > spec.startup && rollFrm <= spec.startup+spec.active {
		return true
	}
	return false
}

func (room *Room) execAction(message roomMsg) {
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
	switch message.kind {
	case roomMsgEnterBoss:
		room.onEnterBoss(message)
	case roomMsgAttack, roomMsgRoll:
		if player := room.players[message.playerID]; player.action != 0 {
			//当前有动作正在执行
			if message.kind == roomMsgRoll && inCancelWindow(player) && player.preInput == nil {
				//翻滚接翻滚可以取消后摇
				if player.stamina > 0 {
					room.startAction(message.playerID, player, roomMsgRoll)
				}
				return
			}
			p := room.players[message.playerID].action
			totalFrame := actionSpecs[p].total()
			lastFrame := totalFrame - room.players[message.playerID].actionFrame
			if lastFrame <= preInputWindow && room.players[message.playerID].preInput == nil && room.players[message.playerID].stamina > 0 {
				room.players[message.playerID].preInput = &message
			}
			return
		}
		if room.players[message.playerID].stamina > 0 {
			room.startAction(message.playerID, room.players[message.playerID], message.kind)
		}
	case roomMsgClaim:
		room.onClaim(message)
	case roomMsgLeave:
		room.onLeave(message)
	case roomMsgRetry:
		room.onRetry(message)
	}
}
func (room *Room) tickStamina() {
	for _, player := range room.players {
		if player.action == 0 { //此刻没有动作
			endTick := room.tick - player.lastActionEndTick
			if endTick > staminaRegenDelay {
				player.stamina = min(player.stamina+staminaRegenPerTick, staminaMax)
			}
		}
	}
}
func (room *Room) tickActions() {
	idsplayer := slices.Sorted(maps.Keys(room.players))
	for _, id := range idsplayer {
		player := room.players[id]
		if player.action == 0 {
			continue
		}
		spec := actionSpecs[player.action]
		player.actionFrame++
		if isInvincible(player) {
			//以下为翻滚相关逻辑
			ps := player.pos
			player.pos.X = max(0, min(rollDistance/float64(spec.active)*player.rollDir.X+player.pos.X, arenaSize))
			player.pos.Y = max(0, min(rollDistance/float64(spec.active)*player.rollDir.Y+player.pos.Y, arenaSize))
			p := switchVectorToPosJson(player.pos)
			if ps.X != player.pos.X || ps.Y != player.pos.Y {
				//位置发生变化
				resp := protocol.ResponseJson{
					Type:     "pos",
					PlayerID: id,
					Tick:     room.tick,
					Pos:      &p,
				}
				for connID, _ := range room.connSend {
					room.pushTo(connID, resp)
				}
			}
		}
		if player.actionFrame == spec.startup+1 {
			if room.phase == phaseFighting && player.action == roomMsgAttack {
				if inFan(player.pos, player.facing, playerAttackRange, playerAttackHalfAngle, room.boss.pos) {
					room.onAttack(id)
				}
			}
		}
		//以下为识别后摇是否可以取消
		if inCancelWindow(player) && player.actionFrame != spec.total() {
			//先判断预输入
			if player.preInput != nil && player.stamina > 0 {
				prePut := player.preInput.kind
				player.preInput = nil
				room.startAction(id, player, prePut)
				continue
			}
			if player.moveDir.X != 0 || player.moveDir.Y != 0 {
				player.action = 0
				player.actionFrame = 0
				player.lastActionEndTick = room.tick
				continue
			}
		}
		if player.actionFrame == spec.total() {
			player.action = 0
			player.actionFrame = 0
			player.lastActionEndTick = room.tick
			if player.preInput != nil {
				//存在预输入
				msg := player.preInput
				player.preInput = nil
				if player.stamina > 0 {
					room.startAction(id, player, msg.kind)
				}
			}
		}
	}
}
