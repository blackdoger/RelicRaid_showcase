package main

import (
	"relicraid/internal/protocol"
	"time"
)

// bot 是一个机器人的状态机。只由它所在的主 G 访问，不加锁。
// 不碰连接：onMessage / onTick 只返回要发的消息，由 runBot 写出，所以测试可以不起服务器、传假的 now。
type bot struct {
	playerID int // 由登录接口返回

	samples []sample // 每个机器人一份，结束后交给 main 拼接

	phase             string
	lastEnterRequest  time.Time //上次请求开始战斗的时间
	lastAttackRequest time.Time //上次攻击的时间
	attackStarted     time.Time
	isDead            bool
	isWiped           bool
	hitWhilePending   bool
}

const requestBetweenTime = 500 * time.Millisecond
const attackBetweenTime = 1500 * time.Millisecond
const attackResultTimeout = 2 * time.Second

func newBot(playerID int) *bot {
	return &bot{playerID: playerID}
}

// onMessage 处理一条服务器消息：更新状态，返回要立刻发出的消息（例如 pong）。
// now 是读 G 收到这条消息的时刻。
func (b *bot) onMessage(msg protocol.ResponseJson, now time.Time) []protocol.RequestJson {
	switch msg.Type {
	case "ping":
		return []protocol.RequestJson{
			protocol.RequestJson{Type: "pong"},
		}
	case "joined":
		b.phase = msg.State.Phase
	case "phase":
		b.phase = msg.Phase
		if b.phase == "rewarding" {
			return []protocol.RequestJson{{Type: "claim"}}
		}
		b.isWiped = false
	case "action":
		if msg.PlayerID == b.playerID && msg.Action == "attack" {
			if !b.lastAttackRequest.IsZero() {
				b.samples = append(b.samples, sample{
					sentAt:  b.lastAttackRequest,
					action:  msg.Action,
					latency: now.Sub(b.lastAttackRequest),
					ok:      true,
				})
			}
			b.hitWhilePending = false
			b.lastAttackRequest = time.Time{}
			b.attackStarted = now
		}
	case "player_hit":
		if msg.PlayerID == b.playerID {
			b.attackStarted = now
			if !b.lastAttackRequest.IsZero() {
				b.hitWhilePending = true
			}
		}
	case "player_dead":
		if msg.PlayerID == b.playerID {
			b.isDead = true
			b.lastAttackRequest = time.Time{}
			b.hitWhilePending = false
		}
	case "player_revive":
		if msg.PlayerID == b.playerID {
			b.isDead = false

		}
	}
	return nil

}

// onTick 每 100ms 调用一次：看状态决定要不要发 enter_boss / attack / retry，并检查等结果是否超时。
// now 是这一拍实际执行的时刻，记作动作的发出时刻。
func (b *bot) onTick(now time.Time) []protocol.RequestJson {
	var resp []protocol.RequestJson
	switch b.phase {
	case "waiting":
		if b.lastEnterRequest.Add(requestBetweenTime).After(now) {
			break
		}
		resp = []protocol.RequestJson{
			{Type: "enter_boss"},
		}
		b.lastEnterRequest = now
	case "fighting":
		if b.isDead {
			break
		}
		if b.lastAttackRequest.IsZero() && b.attackStarted.Add(attackBetweenTime).Before(now) {
			resp = []protocol.RequestJson{
				{Type: "attack"},
			}
			b.lastAttackRequest = now
		} else if !b.lastAttackRequest.IsZero() {
			if b.lastAttackRequest.Add(attackResultTimeout).Before(now) {
				b.samples = append(b.samples, sample{
					sentAt: b.lastAttackRequest,
					action: "attack",
					hit:    b.hitWhilePending,
					ok:     false,
				})
				b.hitWhilePending = false
				b.lastAttackRequest = time.Time{}
			}
		}
	case "wiped":
		if !b.isWiped {
			resp = []protocol.RequestJson{
				{Type: "retry"},
			}
			b.isWiped = true
		}
	}
	return resp
}
