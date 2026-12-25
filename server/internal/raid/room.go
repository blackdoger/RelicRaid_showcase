package raid

import (
	crand "crypto/rand"
	"errors"
	"log"
	"maps"
	"math"
	"math/rand/v2"
	"relicraid/internal/drop"
	"relicraid/internal/occupancy"
	"relicraid/internal/protocol"
	"slices"
	"time"
)

const playerRententime = 3 * time.Minute
const roomCapacity = 2

type claimState int

var errSettleUnavailable = errors.New("settle unavailable")

const claimSettling claimState = 1
const claimDone claimState = 2

// Config 是 New 的参数，由管理 G 在建房时填写。
type Config struct {
	// Roster 是这一局的名单（playerID）。New 逐个复制进房间自己的 map，不和管理 G 的 allowedPlayers 共享。
	Roster []int
	// Settle 是领奖时的结算函数；nil 时用 settleUnavailable（一律失败，fail-closed）。
	Settle SettleFunc
	// RecycleCh 非 nil 表示自动回收：房间空了就把自己发过去（非阻塞，发不出去下一秒再试）。nil 表示不回收（测试用）。
	RecycleCh chan<- *Room
	Leases    map[int]occupancy.Lease // 申请后随名单移交，单人房与匹配房共用
	//boss最大血量，从环境变量读取
	BossHP int
}

// JoinResult 是 Join 的结果：成功时 Err 为 nil，SnapShot 是进房时的状态快照。
type JoinResult struct {
	SnapShot protocol.PlayerSnapShot
	Err      error
}
type playerState struct {
	handled           int
	disconnectTimeAt  time.Time
	pos               vector2
	moveDir           vector2
	stamina           int
	action            roomMsgKind
	actionFrame       int
	preInput          *roomMsg
	lastActionEndTick int64
	facing            vector2
	rollDir           vector2
	hp                int
}
type enemyState struct {
	pos                   vector2
	hp                    int
	facing                vector2
	target                int
	rng                   *rand.Rand
	nextAttack            int64
	strikeOrder           []strikeKind
	strikeCount           int
	strikeFrame           int
	struckPlayer          map[int]struct{}
	poise                 int
	tickPoiseReduce       int64
	isWeak                bool
	weakOverTick          int64
	poiseCoolDownOverTick int64
	readCoolDownOverTick  int64
	wakeAt                int64
}
type Room struct {
	id     string
	tick   int64
	inputs map[int][]roomMsg
	tickC  <-chan time.Time

	tickAnchor   time.Time
	anchorTick   int64
	inbox        chan roomMsg
	claimResults chan claimSettle
	handled      int
	connSet      map[int]struct{}
	done         chan struct{}
	playerConn   map[int]int
	connKick     map[int]chan<- KickReason
	players      map[int]*playerState
	recycleCh    chan<- *Room
	connSend     map[int]chan<- protocol.ResponseJson // connID → 该连接的下行队列，由连接 G 创建
	phase        roomPhase
	roster       map[int]struct{} // 这一局的名单（playerID）。管理 G 在 go Run() 之前写入，之后只由房间 G 读取
	boss         enemyState
	deadline     time.Time          // 当前阶段的截止时刻（fighting / rewarding）；同一台机器上设定和比较，用截止时刻
	now          func() time.Time   // 注入时钟（B4）：运行时为 time.Now，测试中替换，计时测试不用 Sleep
	claimed      map[int]claimState // 本局已领奖的 playerID；数据库幂等键 (run_id, player_id) 在内存里的版本
	// waiting 阶段名单从何时起不全；零值表示此刻名单齐全（或还没检查过）。只在 waiting 使用。
	incompleteSince time.Time
	leases          map[int]occupancy.Lease // 非 nil 时，只允许仍有本房占用的成员加入
	// 当前这一局的编号，每次进入 fighting 生成一个新的；还没开过战时为 0。
	// 一局 = 一次开战：解散的房间没有 run_id，打输了再打一次是新的一局。
	runID int64
	// wiped 阶段已同意重开的 playerID。每次进入 wiped 时新建，只在 wiped 使用。
	votedPlayers   map[int]struct{}
	seed           [16]byte
	newSeed        func() [16]byte
	pendingClaims  int
	settle         SettleFunc
	fightStartedAt time.Time
	clearedAt      time.Time
	bossMaxHp      int
}

func (state *playerState) expired(now time.Time, retention time.Duration) bool { //用于判断断线重连是否超时
	if state.disconnectTimeAt.IsZero() {
		return false
	}
	lastestTime := state.disconnectTimeAt.Add(retention)
	if now.Before(lastestTime) {
		return false
	}
	return true
}
func (room *Room) cleanExpiredPlayers(now time.Time) {
	for playerID, state := range room.players {
		_, ok := room.playerConn[playerID]
		if ok {
			continue
		}
		if state.expired(now, playerRententime) {
			room.broadcastLeave(playerID)
			delete(room.players, playerID)
			room.releaseSeat(playerID)
		}
	}
}

const roomMsgJoin roomMsgKind = 1
const roomMsgText roomMsgKind = 2
const roomMsgDisconnect roomMsgKind = 3
const roomMsgRecycleCheck roomMsgKind = 4

// 玩家在副本里的动作。连接 G 不判断阶段，原样转发；是否接受由房间按阶段决定。
const roomMsgEnterBoss roomMsgKind = 5 // 穿过雾门的显式请求
const roomMsgAttack roomMsgKind = 6    // 请求发动攻击
const roomMsgClaim roomMsgKind = 7     // 在祭坛领奖
const roomMsgLeave roomMsgKind = 8     // 领奖阶段主动离开
const roomMsgMove roomMsgKind = 9
const roomMsgRoll roomMsgKind = 10
const roomMsgStagger roomMsgKind = 11
const roomMsgRetry roomMsgKind = 12

type roomMsgKind int

// broadcast 把一条事件推给房间里每条当前连接。只能在房间 G 中调用。
func (room *Room) broadcast(resp protocol.ResponseJson) {
	for connID := range room.connSend {
		room.pushTo(connID, resp)
	}
}

func (room *Room) playerJson(playerID int) protocol.PlayerJson {
	player, ok := room.players[playerID]
	if !ok {
		return protocol.PlayerJson{}
	}
	return protocol.PlayerJson{
		PlayerID: playerID,
		Pos:      protocol.PosJson{X: player.pos.X, Y: player.pos.Y},
		Facing:   protocol.PosJson{X: player.facing.X, Y: player.facing.Y},
		HP:       player.hp,
		Stamina:  player.stamina,
	}
}

// snapshot 构造 playerID 的进房快照：按值复制当前状态，交给连接 G 后与房间内部数据再无关联。
// 剩余时间现场计算（跨机器传剩余时长，不传截止时刻）；没有限时的阶段省略。
func (room *Room) snapshot(playerID int) protocol.PlayerSnapShot {
	snap := protocol.PlayerSnapShot{
		Handled: room.players[playerID].handled,
		Phase:   phaseNames[room.phase],
		HP:      room.players[playerID].hp,
		Tick:    room.tick,
	}
	players := make([]protocol.PlayerJson, 0)
	ids := slices.Sorted(maps.Keys(room.players))
	for _, id := range ids {
		players = append(players, room.playerJson(id))
	}
	snap.Players = players
	if room.phase == phaseFighting {
		snap.Boss = &protocol.BossJson{
			Pos:    switchVectorToPosJson(room.boss.pos),
			Facing: switchVectorToPosJson(room.boss.facing),
			HP:     room.boss.hp,
			MaxHP:  room.bossMaxHp,
			Target: room.boss.target,
			Weak:   room.boss.isWeak,
		}
		if room.boss.strikeOrder != nil {
			snap.Boss.Strike = strikeWireNames[room.boss.strikeOrder[room.boss.strikeCount-1]]
			snap.Boss.StrikeFrame = room.boss.strikeFrame
		}
	}
	if room.phase == phaseWiped {
		snap.Votes = len(room.votedPlayers)
		_, ok := room.votedPlayers[playerID]
		snap.Voted = ok
		snap.Total = len(room.roster)
	}
	switch room.claimed[playerID] {
	case claimSettling:
		snap.Claim = "pending"
	case claimDone:
		snap.Claim = "done"
	default:
		snap.Claim = "none"
	}
	if !room.deadline.IsZero() {
		snap.RemainingMs = room.deadline.Sub(room.now()).Milliseconds()
	}
	return snap
}

// KickReason 是房间踢出连接的原因；房间不知道 WebSocket 关闭码，映射由连接 G 负责。
type KickReason int

const KickReplaced KickReason = 1
const KickTooSlow KickReason = 2
const KickLeft KickReason = 3              // 玩家主动 leave：房间已删除其席位，连接随之结束
const KickRunOver KickReason = 4           // 这一局结束（finished）：所有人被送回大厅
const KickLoggedInElsewhere KickReason = 5 // 同一账号在另一台设备登录（顶号）；由管理 G 经 loginKick 发送，不经房间

type roomMsg struct {
	kind         roomMsgKind
	data         string
	connID       int
	playerID     int
	joined       chan<- JoinResult
	kicked       chan<- KickReason // 必须容量为 1：房间对每条连接至多发送一次原因，且不能因连接 G 正忙而阻塞
	recycleReply chan<- bool
	send         chan<- protocol.ResponseJson
	dir          vector2
}
type claimResult struct {
	relics []drop.Relic
	err    error
}
type claimSettle struct {
	playerID int
	claim    claimResult
}

func isEmpty(room *Room) bool {
	if len(room.players) > 0 {
		return false
	}
	if len(room.connSet) > 0 {
		return false
	}
	if room.pendingClaims > 0 {
		return false
	}
	return true
}

func spawnForPlayer(roster map[int]struct{}, playerID int) (vector2, vector2) {
	ids := slices.Sorted(maps.Keys(roster))
	count := 0
	var position vector2
	for _, id := range ids {
		if id == playerID && count < roomCapacity {
			position = playerSpawns[count]
		}
		count++
	}
	toward := vector2{bossSpawnPos.X - position.X, bossSpawnPos.Y - position.Y}
	l := math.Hypot(toward.X, toward.Y)
	toward = vector2{toward.X / l, toward.Y / l}
	return position, toward
}
func New(id string, cfg Config) *Room {
	room := &Room{
		id:        id,
		settle:    cfg.Settle,
		recycleCh: cfg.RecycleCh,
		leases:    maps.Clone(cfg.Leases),
		bossMaxHp: bossMaxHP,
	}
	if cfg.BossHP != 0 {
		room.bossMaxHp = cfg.BossHP
	}
	room.inbox = make(chan roomMsg, 16)
	room.id = id
	room.handled = 0
	room.connSet = make(map[int]struct{})
	room.done = make(chan struct{})
	room.playerConn = make(map[int]int)
	room.connKick = make(map[int]chan<- KickReason)
	room.players = make(map[int]*playerState)
	room.connSend = make(map[int]chan<- protocol.ResponseJson)
	room.phase = phaseWaiting
	room.roster = make(map[int]struct{})
	room.now = time.Now
	room.claimed = make(map[int]claimState)
	room.inputs = make(map[int][]roomMsg)
	room.boss.pos = bossSpawnPos
	room.newSeed = getSeed
	if room.settle == nil {
		room.settle = settleUnavailable
	}
	room.claimResults = make(chan claimSettle)
	for _, roster := range cfg.Roster {
		room.roster[roster] = struct{}{}
	}
	return room
}
func settleUnavailable(request ClaimRequest) ([]drop.Relic, error) {
	return nil, errSettleUnavailable
}

// pushTo 把一条下行消息交给 connID 对应连接的 send 队列。只能在房间 G 中调用。
func (room *Room) pushTo(connID int, resp protocol.ResponseJson) {
	send, ok := room.connSend[connID]
	if !ok {
		return
	}
	select {
	case send <- resp:
	default:
		delete(room.connSend, connID)
		if room.connKick[connID] != nil {
			room.connKick[connID] <- KickTooSlow
			close(room.connKick[connID])
			delete(room.connKick, connID)
		}
	}
}
func getSeed() [16]byte {
	var result [16]byte
	_, err := crand.Read(result[:])
	if err != nil {
		return [16]byte{}
	}
	return result
}
func (room *Room) Run() {
	defer close(room.done)
	defer room.releaseAll() // 也覆盖成员全未到达就被回收的空房
	if room.tickC == nil {
		ticker := time.NewTicker(tickInterval)
		room.tickC = ticker.C
		defer ticker.Stop()
	}
	inbox := room.inbox
	for {
		select {
		case message, ok := <-inbox:
			if !ok {
				inbox = nil
				break
			}
			room.checkDeadlines()
			if message.kind == roomMsgJoin {
				room.cleanExpiredPlayers(room.now())
				if err := room.joinRefusal(message.playerID); err != nil {
					if message.joined != nil {
						message.joined <- JoinResult{Err: err}
					}
					continue
				}

				_, okPlayers := room.players[message.playerID]
				if !okPlayers && len(room.players) >= roomCapacity {
					if message.joined != nil {
						message.joined <- JoinResult{Err: ErrRoomFull}
					}
					continue
				}
				if !okPlayers {
					pos, facing := spawnForPlayer(room.roster, message.playerID)
					room.players[message.playerID] = &playerState{pos: pos, stamina: staminaMax, facing: facing, hp: playerMaxHP}
				}
				room.players[message.playerID].preInput = nil
				room.players[message.playerID].disconnectTimeAt = time.Time{}
				room.connSet[message.connID] = struct{}{}
				oldConnID, hadOld := room.playerConn[message.playerID]
				room.playerConn[message.playerID] = message.connID
				room.connKick[message.connID] = message.kicked
				if message.send != nil {
					room.connSend[message.connID] = message.send
				}
				// 放在 connSend 登记之后：为了保证规则的普遍性，player_join 也要发给进房者自己。
				if !okPlayers {
					pj := room.playerJson(message.playerID)
					resp := protocol.ResponseJson{
						Type:   "player_join",
						Tick:   room.tick,
						Player: &pj,
					}
					room.broadcast(resp)
				}
				if hadOld && oldConnID != message.connID {
					kickedCh, okkick := room.connKick[oldConnID]
					room.players[message.playerID].moveDir = vector2{}
					if okkick && kickedCh != nil {
						room.connKick[oldConnID] <- KickReplaced
						close(kickedCh)
					}
					delete(room.connKick, oldConnID)
					delete(room.connSend, oldConnID)
				}

				if message.joined != nil { //这个地方才真正完成登记
					message.joined <- JoinResult{room.snapshot(message.playerID), nil}
				}

				continue

			}
			if message.kind == roomMsgDisconnect {
				delete(room.connSet, message.connID)
				delete(room.connKick, message.connID)
				delete(room.connSend, message.connID)
				currentConnID, okConn := room.playerConn[message.playerID]
				if message.connID == currentConnID && okConn {
					delete(room.playerConn, message.playerID)
					room.players[message.playerID].disconnectTimeAt = room.now()
					room.players[message.playerID].moveDir = vector2{}
					room.players[message.playerID].preInput = nil
				}
				continue
			}
			if message.kind == roomMsgText {
				currentConnID, okConn := room.playerConn[message.playerID]
				if message.connID == currentConnID && okConn {
					room.players[message.playerID].handled++ //多处理了一个正文，上下文+1
					log.Printf("room = %s;message = %q;connect ID = %d", room.id, message.data, message.connID)
					room.handled++
					room.broadcast(protocol.ResponseJson{
						Type:     "text",
						RoomID:   room.id,
						PlayerID: message.playerID,
						Data:     message.data,
					})
				}
				continue
			}
			if message.kind == roomMsgRecycleCheck {
				if message.recycleReply != nil {
					message.recycleReply <- room.recycleCh != nil && isEmpty(room)
				}
				continue
			}
			if message.kind == roomMsgEnterBoss || message.kind == roomMsgAttack || message.kind == roomMsgClaim || message.kind == roomMsgLeave || message.kind == roomMsgRoll || message.kind == roomMsgRetry {
				room.handleAction(message)
				continue
			}
			if message.kind == roomMsgMove {
				if currentConnID, okConn := room.playerConn[message.playerID]; !okConn || currentConnID != message.connID {
					continue
				}
				if room.phase == phaseFinished {
					continue
				}
				// 死人不能移动（镜头由客户端自理）。
				if room.players[message.playerID].hp == 0 {
					continue
				}
				// 存原始方向；归一化在 onTick 里做（零向量跳过）。
				room.players[message.playerID].moveDir = message.dir
				continue
			}
			log.Printf("illegal message kind = %d\n, room:%s, conn.id:%d", message.kind, room.id, message.connID)
		case t := <-room.tickC:
			ticksCount := room.ticksDue(t)
			for i := 0; i < int(ticksCount); i++ {
				room.onTick()
			}
		case claim := <-room.claimResults:
			room.onClaimResult(claim)
		}
		if inbox == nil && room.pendingClaims == 0 {
			return
		}
	}
}
