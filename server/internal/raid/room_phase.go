package raid

import (
	"errors"
	"log"
	"maps"
	"relicraid/internal/drop"
	"relicraid/internal/protocol"
	"slices"
	"time"
)

// roomPhase 是副本房间的阶段。只由房间 G 读写；
// 连接 G 不保存阶段副本，只转发房间给出的结果。零值不是合法阶段，未初始化的房间能被测试发现。
type roomPhase int

var errUnknownPhase = errors.New("unknown room phase")

const phaseWaiting roomPhase = 1   // 等名单到齐、等有人进雾门
const phaseFighting roomPhase = 2  // 打 boss，限时 3 分钟
const phaseRewarding roomPhase = 3 // 祭坛领奖，限时 2 分钟
const phaseFinished roomPhase = 4  // 一局结束，不再接受任何人进入，人走光后由管理 G 回收
const phaseWiped roomPhase = 5     // 全员死亡，重开投票，限时 1 分钟；全员同意回 waiting，否则 finished

const bossMaxHP = 10000
const fightDuration = 3 * time.Minute
const rewardDuration = 2 * time.Minute
const wipedDuration = 1 * time.Minute // wiped 阶段的限时
const retryDelay = 3 * time.Second    // 全员同意后等多久回到 waiting

var phaseNames = map[roomPhase]string{
	phaseWaiting:   "waiting",
	phaseFighting:  "fighting",
	phaseRewarding: "rewarding",
	phaseFinished:  "finished",
	phaseWiped:     "wiped",
}

const rosterWaitLimit = 20 * time.Second // waiting 阶段名单不全的容忍时长，到了就解散

// phaseAllows 是阶段 × 消息表中"玩家动作"那四列：当前阶段是否接受这种动作。
// 只回答"阶段对不对"；守卫条件（如 enter_boss 要求名单上的人都在线）不在这里判断。
// text、Disconnect、RecycleCheck 任何阶段都接受，Join 另有规则，它们都不经过这里。
func phaseAllows(phase roomPhase, kind roomMsgKind) bool {
	switch phase {
	case phaseWaiting:
		switch kind {
		case roomMsgEnterBoss, roomMsgRoll:
			return true
		default:
			return false
		}
	case phaseFighting:
		switch kind {
		case roomMsgAttack, roomMsgRoll:
			return true
		default:
			return false
		}
	case phaseRewarding:
		switch kind {
		case roomMsgClaim, roomMsgLeave, roomMsgRoll:
			return true
		default:
			return false
		}
	case phaseWiped:
		switch kind {
		case roomMsgRetry, roomMsgLeave:
			return true
		default:
			return false
		}
	default:
		return false
	}
}

// enterPhase 是所有阶段转换的唯一入口：改阶段、设截止时刻、广播一条 phase 事件。
// 无论转换由谁触发（enter_boss、最后一刀、计时到），客户端都只收到这一种消息。
func (room *Room) enterPhase(phase roomPhase) {
	for _, p := range room.players {
		p.preInput = nil
	}
	room.phase = phase
	room.deadline = time.Time{}
	switch phase {
	case phaseFighting:
		room.seed = room.newSeed()
		room.runID = runIDs.Next()
		room.boss = enemyState{}
		log.Printf("room = %s run_id = %d fight started, seed = %x", room.id, room.runID, room.seed)
		room.boss.hp = room.bossMaxHp
		room.boss.pos = bossSpawnPos
		room.startBossFight()
		now := room.now
		room.deadline = now().Add(fightDuration)
		room.fightStartedAt = now()
	case phaseRewarding:
		room.deadline = room.now().Add(rewardDuration)
		room.clearedAt = room.now()
	case phaseWiped:
		room.deadline = room.now().Add(wipedDuration)
		room.votedPlayers = make(map[int]struct{})
	}
	resp := protocol.ResponseJson{Type: "phase", RoomID: room.id, Phase: phaseNames[phase], Tick: room.tick}
	if room.phase == phaseFighting {
		resp.BossMaxHP = room.bossMaxHp
	}
	if !room.deadline.IsZero() {
		resp.RemainingMs = room.deadline.Sub(room.now()).Milliseconds()
	}
	room.broadcast(resp)
	// 从 wiped 回到 waiting 是新的一局：每个人换成新的 PlayerState，只保留属于玩家本人的 handled 与 disconnectTimeAt。
	// 紧跟在 phase 事件之后，按 playerID 升序每人一条 player_revive。
	if phase == phaseWaiting {
		slc := slices.Sorted(maps.Keys(room.players))
		for _, playerID := range slc {
			player := room.players[playerID]
			pos, dir := spawnForPlayer(room.roster, playerID)
			newPlayerState := &playerState{
				pos:              pos,
				facing:           dir,
				hp:               playerMaxHP,
				stamina:          staminaMax,
				handled:          player.handled,
				disconnectTimeAt: player.disconnectTimeAt,
			}
			room.players[playerID] = newPlayerState
			hp := room.players[playerID].hp
			p := switchVectorToPosJson(pos)
			respNew := protocol.ResponseJson{
				Type:     "player_revive",
				PlayerID: playerID,
				Pos:      &p,
				HP:       &hp,
				Tick:     room.tick,
			}
			room.broadcast(respNew)
		}
	}
	// 打赢：所有人原地回满血（活着的也回满），同样每人一条 player_revive；客户端按本地是否已死决定播复活还是只补血条。
	if phase == phaseRewarding {
		slc := slices.Sorted(maps.Keys(room.players))
		for _, playerID := range slc {
			player := room.players[playerID]
			player.hp = playerMaxHP
			p := switchVectorToPosJson(player.pos)
			hp := player.hp
			respRevive := protocol.ResponseJson{
				Type:     "player_revive",
				PlayerID: playerID,
				Pos:      &p,
				HP:       &hp,
				Tick:     room.tick,
			}
			room.broadcast(respRevive)
		}
	}
	// 先广播再收尾：收尾会删掉每条连接的 send，之后就推不出去了。
	if phase == phaseFinished {
		room.onFinished()
	}
}

// onFinished 是一局结束的统一出口。解散、战斗失败、领奖到期、全员离开，都经 enterPhase(phaseFinished) 汇合到这里，
// 所以这些副作用只写一处，任何一条结束路径都不会漏。要做三件事：
//  1. 把还在房间里的每条连接踢出去（KickRunOver），连接 G 随后退出并发来 Disconnect；
//  2. 一局结束不再给任何人保留席位：清掉席位与在线记录，让那些 Disconnect 不会再把人放进 3 分钟保留；
//  3. 释放仍属于本房的占用，包括从未到达的名单成员。
//
// 注意哪些不能删：connSet 要等每条连接自己的 Disconnect 到达（回收保护）。
func (room *Room) onFinished() {
	for connID, kick := range room.connKick {
		kick <- KickRunOver
		close(kick)
		delete(room.connSend, connID)
		delete(room.connKick, connID)
	}
	for player := range room.players {
		delete(room.players, player)
	}
	for player := range room.playerConn {
		delete(room.playerConn, player)
	}
	room.releaseAll()
}

func (room *Room) releaseSeat(id int) {
	if lease, ok := room.leases[id]; ok {
		delete(room.leases, id)
		lease.Release()
	}
}
func (room *Room) releaseAll() {
	for id := range room.leases {
		room.releaseSeat(id)
	}
}

// joinRefusal 是 Join 的阶段规则：返回 nil 表示可以继续走进房流程（容量、接替等规则照旧），
// 否则返回拒绝原因，由调用方经 joined 回给连接 G。调用前已清理过保留期到期的玩家。
//   - waiting：已有席位被释放后，即使原名单允许也不能复活旧席位。
//   - fighting / rewarding：只有 players 里仍有记录的人可以回来（保留期内重连、或接替自己的连接）；
//     记录已被清理的人即使在名单上也拒绝，否则 3 分钟保留期形同虚设。
//   - finished：一律拒绝，这一局已经结束。
func (room *Room) joinRefusal(playerID int) error {
	phase := room.phase
	switch phase {
	case phaseWaiting:
		if _, ok := room.leases[playerID]; room.leases != nil && !ok {
			return ErrSeatExpired
		}
		return nil
	case phaseFighting, phaseRewarding, phaseWiped:
		if _, ok := room.players[playerID]; !ok {
			return ErrSeatExpired
		}
		return nil
	case phaseFinished:
		return ErrRunFinished
	default:
		return errUnknownPhase
	}
}

// rosterAllOnline 回答"名单上的每个人此刻都在线吗"。进雾门的守卫与 waiting 的解散计时共用这一个判断。
// 用名单逐个查 playerConn：players 含断线保留中的人，connSet 含尚未断开的旧连接，都不等于"此刻在线"。
func (room *Room) rosterAllOnline() bool {
	for player := range room.roster {
		if _, ok := room.playerConn[player]; !ok {
			return false
		}
	}
	return true
}

// onEnterBoss：有人穿过雾门。守卫条件是名单上的每个人此刻都在线；不满足只回发起者 not_all_present，阶段不变。
func (room *Room) onEnterBoss(message roomMsg) {
	if !room.rosterAllOnline() {
		room.pushTo(message.connID, protocol.ResponseJson{Type: "error", Code: "not_all_present"})
		return
	}
	room.enterPhase(phaseFighting)
}

// checkDeadlines 检查当前阶段的时间规则，到点就转阶段。每次 tick、以及处理每条消息之前都调用：
// 只靠 tick 的话，截止后最多一秒内到达的动作仍会被当作"还没到点"处理（比如时间到了还能砍死 boss）。
// 先检查截止、再处理消息，"到点"就完全由服务器的时钟说了算。
func (room *Room) checkDeadlines() {
	now := room.now()
	switch room.phase {
	case phaseWaiting:
		room.checkRosterTimeout(now)
	case phaseFighting, phaseRewarding:
		// 截止时刻为零说明没设限时（只在直接构造房间的测试里出现），不做判断。
		if !room.deadline.IsZero() && !now.Before(room.deadline) {
			room.enterPhase(phaseFinished)
		}
	case phaseWiped:
		if !room.deadline.IsZero() && !now.Before(room.deadline) {
			if len(room.votedPlayers) == len(room.roster) {
				room.enterPhase(phaseWaiting)
			} else {
				room.enterPhase(phaseFinished)
			}
		}
	}
}

// checkRosterTimeout 是 waiting 阶段的解散规则：名单不全持续满 rosterWaitLimit 就解散（转入 finished）。
// 规则描述的是"名单不全"这个状态，不区分原因：从未到达、到齐后又掉线，都是名单不全。
// 不全的起点记在 incompleteSince；名单一旦齐全就清零，之后再不全就重新计时（不累计）。
// 每个逻辑帧和每条消息处理前检查；解散时由 onFinished 统一清理。
func (room *Room) checkRosterTimeout(now time.Time) {
	if room.rosterAllOnline() {
		room.incompleteSince = time.Time{}
		return
	}
	if room.incompleteSince.IsZero() {
		room.incompleteSince = now
		return
	}
	if !now.Before(room.incompleteSince.Add(rosterWaitLimit)) {
		room.enterPhase(phaseFinished)
	}
}

// onClaim：在祭坛领奖，每个玩家每局只能领一次。结果只回领奖者本人（claimed / already_claimed），不广播。
// 不领就没有，不补发；领完可以留在房间里，claim 不结束领奖阶段。
func (room *Room) onClaim(message roomMsg) {
	state := room.claimed[message.playerID]
	//如果目前已经有了状态
	if state == claimSettling {
		resp := protocol.ResponseJson{
			Type: "error",
			Code: "claim_pending",
		}
		room.pushTo(message.connID, resp)
		return
	}
	if state == claimDone {
		resp := protocol.ResponseJson{
			Type: "error",
			Code: "already_claimed",
		}
		room.pushTo(message.connID, resp)
		return
	}
	room.claimed[message.playerID] = claimSettling
	claimReq := ClaimRequest{
		PlayerID:   message.playerID,
		RunID:      room.runID,
		RoomID:     room.id,
		Seed:       room.seed,
		StartedAt:  room.fightStartedAt,
		FinishedAt: room.clearedAt,
		ClaimedAt:  room.now(),
	}
	settle := room.settle
	req := claimReq
	clMsg := room.claimResults
	room.pendingClaims++
	go func() {
		relics, err := settle(req)
		result := claimResult{relics: relics, err: err}
		clMsg <- claimSettle{
			playerID: message.playerID,
			claim:    result,
		}
	}()
}

func (room *Room) broadcastLeave(playerID int) {
	resp := protocol.ResponseJson{
		Type:     "player_leave",
		Tick:     room.tick,
		PlayerID: playerID,
	}
	room.broadcast(resp)
}

// onLeave：领奖阶段主动离开。与掉线不同，离开表示不会回来：立即删除席位，不进入 3 分钟保留，
// 否则 isEmpty 会被保留记录挡住，"全员离开即回收"要多等 3 分钟。
// 不在这里删 connSet：这条连接 G 退出时还会发 Disconnect，connSet 要留到它到达（回收保护）。
func (room *Room) onLeave(message roomMsg) {
	delete(room.players, message.playerID)
	delete(room.playerConn, message.playerID)
	room.releaseSeat(message.playerID)
	delete(room.connSend, message.connID)
	room.broadcastLeave(message.playerID)
	if kick := room.connKick[message.connID]; kick != nil {
		kick <- KickLeft // 容量 1、只发一次，一定有空位
		close(kick)
	}
	delete(room.connKick, message.connID)
	// rewarding：所有人都走了，领奖提前结束。断线保留中的人还在 players 里：他可能回来领，所以继续等到限时。
	// wiped：离开就是不同意重开，"全员同意"已不可能，有一个人离开就结束。
	if len(room.players) == 0 || room.phase == phaseWiped {
		room.enterPhase(phaseFinished)
	}
}

// onRetry：wiped 阶段同意重开。每人一票、不能撤回，重复的 retry 直接忽略（不广播、不回错误）。
// 每计一票广播 retry_vote（已同意人数 / 名单人数，发绝对值）。全员同意时把截止时刻改为 retryDelay 之后，
// 到点由 checkDeadlines 送回 waiting——wiped 只有这一个计时器。
func (room *Room) onRetry(message roomMsg) {
	if _, ok := room.votedPlayers[message.playerID]; ok {
		return
	}
	room.votedPlayers[message.playerID] = struct{}{}

	resp := protocol.ResponseJson{
		Type:     "retry_vote",
		PlayerID: message.playerID,
		Votes:    len(room.votedPlayers),
		Total:    len(room.roster),
		Tick:     room.tick,
	}

	if len(room.votedPlayers) == len(room.roster) {
		// 名单上的人都同意了：3 秒后回到 waiting
		room.deadline = room.now().Add(retryDelay)
		resp.RemainingMs = int64(retryDelay.Milliseconds())
	}
	room.broadcast(resp)
}
func (room *Room) onClaimResult(claim claimSettle) {
	room.pendingClaims--
	connID, ok := room.playerConn[claim.playerID]
	if claim.claim.err != nil {
		resp := protocol.ResponseJson{
			Type: "error",
			Code: "claim_unconfirmed",
		}
		delete(room.claimed, claim.playerID)
		room.pushTo(connID, resp)
		return
	}
	relics := make([]protocol.RelicJson, 0)
	for _, r := range claim.claim.relics {
		relic := protocol.RelicJson{
			Quality: drop.QualityName(r.Quality),
			Part:    drop.PartName(r.Part),
		}

		relics = append(relics, relic)
	}
	resp := protocol.ResponseJson{
		Type:     "claimed",
		PlayerID: claim.playerID,
		Relics:   relics,
		RoomID:   room.id,
	}
	room.claimed[claim.playerID] = claimDone
	if ok {
		room.pushTo(connID, resp)
	}
}
