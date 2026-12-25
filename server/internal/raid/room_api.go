package raid

import (
	"errors"
	"relicraid/internal/drop"
	"relicraid/internal/protocol"
	"time"
)

// 进房被拒的原因，由房间经 JoinResult.Err 返回；连接 G 的 errorCode 把它们翻译成协议错误码。
var (
	// ErrRunFinished：这一局已经结束（finished），不再接受任何人进入。
	ErrRunFinished = errors.New("run finished")
	// ErrSeatExpired：开战后不在席位表里（从没进来过，或 3 分钟保留期已过）。
	ErrSeatExpired = errors.New("seat expired")
	// ErrRoomFull：席位已满。
	ErrRoomFull = errors.New("room full")
)

// Action 是玩家可以对房间做的动作，通过 Act 发进房间。线上字符串与 Action 的对应由连接 G 负责。
type Action int

// SettleFunc 是房间领奖时需要的结算能力：在跑腿 G 里调用，可以阻塞。
// 返回错误时房间推 claim_unconfirmed，并允许玩家再领一次（实现必须幂等）。
// 房间只定义需要什么，实现由外面注入（线上是 store.DBSettle，由 main 接线）。
type SettleFunc func(ClaimRequest) ([]drop.Relic, error)

const (
	ActEnterBoss Action = iota + 1
	ActAttack
	ActClaim
	ActLeave
	ActRoll
	ActRetry
)

var actionMsgKinds = map[Action]roomMsgKind{
	ActEnterBoss: roomMsgEnterBoss,
	ActAttack:    roomMsgAttack,
	ActClaim:     roomMsgClaim,
	ActLeave:     roomMsgLeave,
	ActRoll:      roomMsgRoll,
	ActRetry:     roomMsgRetry,
}

// ClaimRequest 是房间交给 SettleFunc 的一次领奖。(RunID, PlayerID) 是幂等键：同一局同一人结算多次，只发一次奖。
type ClaimRequest struct {
	RunID      int64
	RoomID     string
	Seed       [16]byte // 这一局的主种子；结算用它重算掉落（drop.Draw），所以同一请求重试结果相同
	PlayerID   int
	StartedAt  time.Time // 开战时刻
	FinishedAt time.Time // 进入 rewarding 的时刻
	ClaimedAt  time.Time // 房间 G 收到 claim 的时刻（room.now()）
}

// 以下发消息的方法都由房间 G 之外的 G 调用：往 inbox 发一条消息就返回，inbox（容量 16）满时阻塞。
// 必须在 Close 之前调用，Close 之后再调用会 panic（向已关闭的通道发送）。

// ID 返回房间号。房间号在 New 时确定，之后不变，任何 G 都可以读。
func (room *Room) ID() string {
	return room.id
}

// Move 设置玩家当前的移动方向（不是位移）：房间每个 tick 按这个方向推进，(0, 0) 表示停下。
func (room *Room) Move(connID, playerID int, x, y float64) {
	msg := roomMsg{
		kind:     roomMsgMove,
		connID:   connID,
		playerID: playerID,
		dir:      vector2{x, y},
	}
	room.inbox <- msg
}

// Chat 把一条聊天消息广播给房间里的人。
func (room *Room) Chat(connID, playerID int, text string) {
	msg := roomMsg{
		kind:     roomMsgText,
		connID:   connID,
		playerID: playerID,
		data:     text,
	}
	room.inbox <- msg
}

// Act 发一个动作。不认识的 act 直接丢弃：只有 actionMsgKinds 里的种类才能从外面进 inbox，
// 外面拼不出 join、回收检查这类必须带回复通道的消息。是否允许由房间按阶段判断，拒绝经 send 推回。
func (room *Room) Act(connID, playerID int, act Action) {
	kind, ok := actionMsgKinds[act]
	if !ok {
		return
	}
	msg := roomMsg{
		kind:     kind,
		connID:   connID,
		playerID: playerID,
	}
	room.inbox <- msg
}

// Join 请求进房。joined 收结果（房间只回复一次）；kicked 必须容量为 1，房间对每条连接至多发一次踢出原因，
// 且不能因连接 G 正忙而阻塞；send 是这条连接的下行队列，由连接 G 创建，房间只往里发。
func (room *Room) Join(connID, playerID int, joined chan<- JoinResult, kicked chan<- KickReason, send chan<- protocol.ResponseJson) {
	msg := roomMsg{
		kind:     roomMsgJoin,
		connID:   connID,
		playerID: playerID,
		joined:   joined,
		kicked:   kicked,
		send:     send,
	}
	room.inbox <- msg
}

// Disconnect 通知房间这条连接已经断开。玩家的席位保留 playerRententime（3 分钟），期间同一玩家可以重连。
func (room *Room) Disconnect(connID, playerID int) {
	msg := roomMsg{
		kind:     roomMsgDisconnect,
		connID:   connID,
		playerID: playerID,
	}
	room.inbox <- msg
}

// CanRecycle 问房间此刻能否回收（有回收通道且房间已空），阻塞直到房间 G 回复。只由管理 G 调用。
func (room *Room) CanRecycle() bool {
	recycleReply := make(chan bool, 1)
	room.inbox <- roomMsg{
		kind:         roomMsgRecycleCheck,
		recycleReply: recycleReply,
	}
	canRecycle := <-recycleReply
	return canRecycle
}

// Close 关闭 inbox，房间 G 处理完剩下的消息、等跑腿 G 的结算结果都回来后退出，然后关闭 Done。
// 只能调用一次：管理 G 回收时，或 main 停服时（管理 G 退出之后）。
func (room *Room) Close() {
	close(room.inbox)
}

// Done 在房间 G 退出后关闭。只读通道：外面只能等，不能关。
func (room *Room) Done() <-chan struct{} {
	return room.done
}
