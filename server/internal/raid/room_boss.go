package raid

import (
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"math"
	"math/rand/v2"
	"relicraid/internal/protocol"
	"slices"
)

type strikeKind int

const strikeFast strikeKind = 1
const strikeSlow strikeKind = 2
const strikeNormal strikeKind = 3

// strikeRead 只用于读指令（目标在攻击范围内刚按下攻击时立刻单独出一刀），不进 planStrikes 的连招。
// 被读的人必定挨打：玩家攻击 23 帧不可取消、不能走也不能滚，而这一刀在 boss 出招后第 3 帧就判定，
// 也早于玩家那一刀的第 9 帧，所以贪的那一刀被打断（例外：队友在这几帧里打出虚弱，按原规则打断出招）。
const strikeRead strikeKind = 4
const bossFinisherRecovery = 18
const bossAttackInterval = 36
const bossFirstAttackDelay = 2 * ticksPerSecond
const bossAttackRange = 3
const bossAttackHalfAngle = math.Pi / 4
const playerMaxHP = 100
const bossPoiseMax = 6
const bossPoiseDecay = 2 * ticksPerSecond
const bossWeakTicks = 3 * ticksPerSecond
const bossPoiseCooldown = 10 * ticksPerSecond
const bossChaseSpeed = 1.7
const bossLungeSpeed = 4.0
const bossStopDistance = 1.5
const bossReadCoolDown = 5 * ticksPerSecond

// 出招 tick 是第 0 帧，第 1..startup 帧前摇，第 startup+1 帧起判定 active 帧。
// 慢刀靠长前摇压迫、诱导早滚；普通刀考反应；快刀施压，也用于读指令惩罚贪刀（玩家攻击 23 帧不可取消）。
var bossStrikes = map[strikeKind]bossStrike{
	strikeFast:   bossStrike{12, 5, 15},
	strikeSlow:   bossStrike{40, 5, 50},
	strikeNormal: bossStrike{20, 5, 30},
	strikeRead:   bossStrike{2, 5, 15},
}
var strikeWireNames = map[strikeKind]string{
	strikeFast:   "fast",
	strikeSlow:   "slow",
	strikeNormal: "normal",
	strikeRead:   "read",
}

type bossStrike struct {
	startup, active, damage int
}

func planStrikes(rng *rand.Rand) []strikeKind {
	strikeCount := rng.IntN(3) + 1
	threeKinds := []strikeKind{strikeFast, strikeSlow, strikeNormal}
	threeKind := rng.Perm(3)
	strikeResult := make([]strikeKind, strikeCount)
	for i := 0; i < strikeCount; i++ {
		strikeResult[i] = threeKinds[threeKind[i]]
	}
	return strikeResult
}
func (room *Room) startBossFight() {
	rng := rand.New(rand.NewPCG(bossSeeds(room.seed)))
	room.boss.rng = rng
	room.pickTarget()
	room.boss.nextAttack = room.tick + bossFirstAttackDelay
	room.boss.wakeAt = room.tick + bossFirstAttackDelay
	if room.boss.strikeOrder != nil {
		room.boss.strikeOrder = nil
	}
}
func (room *Room) tickBoss() {
	if room.phase != phaseFighting || room.boss.target == 0 {
		return
	}
	if room.boss.isWeak {
		//虚弱状态
		if room.tick < room.boss.weakOverTick {
			return
		}
		room.pickTarget()
		room.boss.poiseCoolDownOverTick = room.tick + bossPoiseCooldown
		room.boss.nextAttack = room.tick + bossFirstAttackDelay
		room.boss.wakeAt = room.tick + bossFirstAttackDelay
		resp := protocol.ResponseJson{
			Type: "boss_recover",
			Tick: room.tick,
		}
		room.boss.isWeak = false
		room.broadcast(resp)
		return
	} else {
		//不在虚弱状态
		if room.tick >= room.boss.tickPoiseReduce && room.boss.poise > 0 {
			room.boss.poise--
			room.boss.tickPoiseReduce = room.tick + bossPoiseDecay
		}
	}
	boss := &room.boss
	if room.tick < boss.wakeAt {
		return
	}
	player1, ok := room.players[boss.target]
	if !ok || (player1.hp == 0 && boss.strikeOrder == nil) {
		room.pickTarget()
		player1, ok = room.players[boss.target]
		if !ok || (player1.hp == 0 && boss.strikeOrder == nil) {
			return
		}
	}
	dis := math.Hypot(player1.pos.X-boss.pos.X, player1.pos.Y-boss.pos.Y)
	if boss.strikeOrder == nil && dis <= bossAttackRange && room.tick >= boss.readCoolDownOverTick && player1.action == roomMsgAttack && player1.actionFrame <= 1 {
		boss.strikeOrder = []strikeKind{strikeRead}
		boss.strikeCount = 1
		boss.startStrike(room)
		boss.readCoolDownOverTick = room.tick + bossReadCoolDown
		return
	}
	if (room.tick < boss.nextAttack || dis > bossAttackRange) && boss.strikeOrder == nil {
		room.moveBoss(player1.pos, bossChaseSpeed)
		return
	}

	if boss.strikeOrder == nil && room.tick >= room.boss.nextAttack {
		//目前不在任意一个攻击中，但是可以攻击
		boss.strikeOrder = planStrikes(boss.rng)
		boss.strikeCount = 1
		boss.startStrike(room)
		return
	}
	if boss.strikeOrder != nil {
		boss.strikeFrame++
		nowStrike := bossStrikes[boss.strikeOrder[boss.strikeCount-1]]
		if boss.strikeFrame <= nowStrike.startup {
			room.faceTo(player1)
			room.moveBoss(player1.pos, bossLungeSpeed)
		}
		if boss.strikeFrame > nowStrike.startup && boss.strikeFrame <= nowStrike.active+nowStrike.startup {
			//处于攻击判断
			slc := slices.Sorted(maps.Keys(room.players))
			for _, id := range slc {
				player := room.players[id]
				if isInvincible(player) || !inFan(boss.pos, boss.facing, bossAttackRange, bossAttackHalfAngle, player.pos) {
					continue
				}
				if _, ok := boss.struckPlayer[id]; ok {
					continue
				}
				if player.hp == 0 {
					continue
				}
				boss.struckPlayer[id] = struct{}{}
				//到这里说明有玩家被击中
				player.hp = max(0, player.hp-nowStrike.damage)
				hp := player.hp

				resp := protocol.ResponseJson{
					Type:     "player_hit",
					PlayerID: id,
					Damage:   nowStrike.damage,
					HP:       &hp,
					Tick:     room.tick,
				}
				room.broadcast(resp)
				// 致命一击不进硬直：硬直结束会执行预输入、恢复移动。直接死亡，清掉 tickActions / tickMovement 每帧会读的状态。
				if hp != 0 {
					room.startAction(id, player, roomMsgStagger)
				} else {
					player.action = 0
					player.actionFrame = 0
					player.preInput = nil
					player.moveDir = vector2{0, 0}
					respDead := protocol.ResponseJson{
						Type:     "player_dead",
						PlayerID: id,
						Tick:     room.tick,
					}
					room.broadcast(respDead)
					// 最后一个活着的人死了（掉线但活着的也算活人）：进入 wiped，boss 这一 tick 不能再做任何事，所以 return。
					countOfAlive := 0
					for _, p := range room.players {
						if p.hp > 0 {
							countOfAlive++
						}
					}
					if countOfAlive == 0 {
						room.enterPhase(phaseWiped)
						return
					}
				}
			}
		}
		if boss.strikeFrame == nowStrike.active+nowStrike.startup {
			nextStrike := boss.strikeCount + 1
			if nextStrike <= len(boss.strikeOrder) {
				boss.strikeCount++
				boss.startStrike(room)
			}
		}
		if boss.strikeFrame == nowStrike.active+bossFinisherRecovery+nowStrike.startup {
			boss.strikeOrder = nil
			boss.nextAttack = room.tick + bossAttackInterval
		}
	}
}
func (enemy *enemyState) startStrike(room *Room) {
	if enemy.strikeOrder == nil {
		return
	}
	enemy.strikeFrame = 0
	enemy.struckPlayer = make(map[int]struct{})
	target, ok := room.players[enemy.target]
	if ok {
		room.faceTo(target)
	}
	resp := protocol.ResponseJson{
		Type:     "boss_strike",
		Action:   strikeWireNames[enemy.strikeOrder[enemy.strikeCount-1]],
		Tick:     room.tick,
		PlayerID: enemy.target,
	}
	room.broadcast(resp)
}
func (room *Room) addPoise() {
	if room.boss.isWeak || room.boss.poiseCoolDownOverTick > room.tick {
		return
	}
	room.boss.poise++
	room.boss.tickPoiseReduce = room.tick + bossPoiseDecay
	if room.boss.poise == bossPoiseMax {
		room.boss.poise = 0
		room.boss.isWeak = true
		room.boss.strikeOrder = nil
		room.boss.weakOverTick = room.tick + bossWeakTicks
		resp := protocol.ResponseJson{
			Type: "boss_weak",
			Tick: room.tick,
		}
		room.broadcast(resp)
	}
}

// pickTarget 从名单上还有席位、而且活着的人里随机选一个目标（排好序后调用一次 rng.IntN）。没有人可选时不改目标。
func (room *Room) pickTarget() {
	slc := slices.Sorted(maps.Keys(room.roster))
	nowPlayerID := make([]int, 0)
	for id := range slc {
		player, ok := room.players[slc[id]]
		if ok && player.hp > 0 {
			nowPlayerID = append(nowPlayerID, slc[id])
		}
	}
	if len(nowPlayerID) == 0 {
		return
	}
	id := room.boss.rng.IntN(len(nowPlayerID))
	room.boss.target = nowPlayerID[id]
}
func (room *Room) moveBoss(to vector2, speed float64) {
	distance := math.Hypot(to.X-room.boss.pos.X, to.Y-room.boss.pos.Y)
	if distance <= bossStopDistance {
		return
	}
	l := math.Hypot(room.boss.pos.X-to.X, room.boss.pos.Y-to.Y)
	facing := vector2{(to.X - room.boss.pos.X) / l, (to.Y - room.boss.pos.Y) / l}
	l = min(speed/ticksPerSecond, distance-bossStopDistance)
	room.boss.pos.X = room.boss.pos.X + l*facing.X
	room.boss.pos.Y = room.boss.pos.Y + l*facing.Y
	p := switchVectorToPosJson(room.boss.pos)
	resp := protocol.ResponseJson{
		Type: "boss_pos",
		Tick: room.tick,
		Pos:  &p,
	}
	room.broadcast(resp)
}
func (room *Room) faceTo(target *playerState) {
	facing := vector2{target.pos.X - room.boss.pos.X, target.pos.Y - room.boss.pos.Y}
	l := math.Hypot(facing.X, facing.Y)
	if l != 0 {
		facing = vector2{facing.X / l, facing.Y / l}
		room.boss.facing = facing
	}
}

func bossSeeds(seed [16]byte) (uint64, uint64) {
	data := append([]byte("relicraid/boss"), seed[:]...)
	hash := sha256.Sum256(data)
	up8 := binary.BigEndian.Uint64(hash[0:8])
	next8 := binary.BigEndian.Uint64(hash[8:16])
	return up8, next8
}
