package main

import (
	"errors"
	"log"
	"net/http"
	"relicraid/internal/match"
	"relicraid/internal/protocol"
	"relicraid/internal/raid"
	"relicraid/internal/ratelimit"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type WsReadResult struct {
	Request protocol.RequestJson `json:"request"`
	Err     error                `json:"err"`
}

// 存的是全服所有send通道达到的最大峰值
var sendBacklogMax atomic.Int64

// 每个连接G从send中取消息的时候会更新
func recordSendBacklog(n int64) {
	for {
		old := sendBacklogMax.Load()
		if n <= old {
			return
		}
		if sendBacklogMax.CompareAndSwap(old, n) {
			return
		}

	}
}
func readWsLoop(conn *websocket.Conn,
	out chan<- WsReadResult,
	readstop <-chan struct{},
) {
	defer close(out)
	for {
		request, errRead := readWsJson(conn)
		readresult := WsReadResult{
			Request: request,
			Err:     errRead,
		}
		select {
		case out <- readresult:
			if errRead != nil {
				log.Printf("read error: %v", errRead)
				return
			}

		case <-readstop:
			return
		}
	}
}

func upgradeWs(w http.ResponseWriter, r *http.Request) (*websocket.Conn, error) {
	upgrader := websocket.Upgrader{}
	upgrader.HandshakeTimeout = 2 * time.Second
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println("upgradeWs upgrade error:", err)
		return nil, err
	}
	conn.SetReadLimit(1024)
	return conn, nil
}

func closeFrame(reason raid.KickReason, conn *websocket.Conn, connID int) {
	if reason == raid.KickReplaced {
		errWrite := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4001, "connect replaced"), time.Now().Add(time.Second))
		if errWrite != nil {
			log.Printf("conn: %d WriteControl error: %v", connID, errWrite)
		}
		return
	}
	if reason == raid.KickTooSlow {
		errWrite := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4002, "connect too slow"), time.Now().Add(time.Second))
		if errWrite != nil {
			log.Printf("conn: %d WriteControl error: %v", connID, errWrite)
		}
		return
	}
	if reason == raid.KickRunOver {
		// 4004：这一局结束，客户端回大厅，不要用同一个 room_id 重连（会得到 run_finished）
		errWrite := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4004, "run over"), time.Now().Add(time.Second))
		if errWrite != nil {
			log.Printf("conn: %d WriteControl error: %v", connID, errWrite)
		}
		return
	}
	if reason == raid.KickLoggedInElsewhere {
		// 4005：同一账号在另一台设备登录。客户端不要自动重连（重连会把新设备顶下去，两台设备来回互踢）
		errWrite := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4005, "logged in elsewhere"), time.Now().Add(time.Second))
		if errWrite != nil {
			log.Printf("conn: %d WriteControl error: %v", connID, errWrite)
		}
		return
	}
	if reason == raid.KickLeft {
		// 1000 是 WebSocket 的正常关闭：玩家自己要走，不是异常
		errWrite := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "left"), time.Now().Add(time.Second))
		if errWrite != nil {
			log.Printf("conn: %d WriteControl error: %v", connID, errWrite)
		}
		return
	}
	errWrite := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4003, "unknow reason"), time.Now().Add(time.Second))
	if errWrite != nil {
		log.Printf("conn: %d WriteControl error: %v", connID, errWrite)
	}
}

// errorCode 把内部错误映射成协议错误码。未知错误一律 internal_error，
// 不把内部错误文字暴露给客户端。
func errorCode(err error) string {
	if errors.Is(err, ErrBadRequest) {
		return "bad_request"
	}
	if errors.Is(err, ErrMissingRoomID) {
		return "missing_room_id"
	}
	if errors.Is(err, ErrRoomNotFound) {
		return "room_not_found"
	}
	if errors.Is(err, ErrRoomForbidden) {
		return "room_forbidden"
	}
	if errors.Is(err, raid.ErrRoomFull) {
		return "room_full"
	}
	if errors.Is(err, match.ErrAlreadyQueued) {
		return "already_queued"
	}
	if errors.Is(err, raid.ErrRunFinished) {
		return "run_finished"
	}
	if errors.Is(err, raid.ErrSeatExpired) {
		return "seat_expired"
	}
	return "internal_error"
}

// writeError 在未停服时发送协议错误回包，写失败时记录日志。
// 是否结束连接由调用者决定。
func writeError(code string, stopping bool, conn *websocket.Conn, connID int) {
	if !stopping {
		resp := protocol.ResponseJson{
			Type: "error",
			Code: code,
		}
		errWrite := writeWsJson(conn, resp)
		if errWrite != nil {
			log.Printf("conn :%d write error: %v", connID, errWrite)
			return
		}
	}
	return
}

// waitingJoined 等待房间完成登记。返回快照与是否登记成功；ok 为 false 时调用方应结束连接
// （被接替/太慢已发 Close 帧，登记失败已尽力回错误码）。stopping 与 stop 是跨阶段的连接状态，
// 停服信号在此阶段到达时由本函数原地更新。
func waitingJoined(requestch chan<- RoomRequest, joinedCh chan raid.JoinResult, timer *time.Timer, stopping *bool, stop *<-chan struct{}, room raidRoom, conn *websocket.Conn, connID int, kickedCh chan raid.KickReason, loginKick <-chan raid.KickReason, playerID int) (protocol.PlayerSnapShot, bool) {
	for {
		select {
		case reason := <-kickedCh:
			closeFrame(reason, conn, connID)
			return protocol.PlayerSnapShot{}, false
		case reason := <-loginKick:
			closeFrame(reason, conn, connID)
			return protocol.PlayerSnapShot{}, false
		case result := <-joinedCh:
			if result.Err != nil {
				writeError(errorCode(result.Err), *stopping, conn, connID)
				return protocol.PlayerSnapShot{}, false
			}
			requestch <- RoomRequest{
				kind:     mgrReqKindPendingEnd,
				connID:   connID,
				playerID: playerID,
				request:  room.ID(),
			}
			return result.SnapShot, true
		case <-*stop:
			*stopping = true
			*stop = nil
			timer.Stop()
			errClose := conn.Close()
			if errClose != nil {
				log.Printf("conn=%d close connection error: %v", connID, errClose)
			}
		}
	}
}

// raidRoom 是连接 G 对房间的全部依赖：进房，以及之后往 inbox 送消息的几种方法。
// 生产中是 *raid.Room；测试换成 fakeRoom，记录调用而不跑真房间 G。
type raidRoom interface {
	ID() string
	Join(connID, playerID int, joined chan<- raid.JoinResult, kicked chan<- raid.KickReason, send chan<- protocol.ResponseJson)
	Move(connID, playerID int, x, y float64)
	Chat(connID, playerID int, text string)
	Act(connID, playerID int, act raid.Action)
	Disconnect(connID, playerID int)
}

// matchmaker 是连接 G 对匹配 G 的全部依赖。生产中是 *match.Matcher[raidRoom]；测试换成 fakeMatcher，记录调用。
type matchmaker interface {
	Enqueue(e match.Entry[raidRoom])
	Cancel(playerID, connID int)
}

// actionKinds 把协议里的玩家动作映射为房间消息种类。只读，多个连接 G 并发读取是安全的。
var actionKinds = map[string]raid.Action{
	"enter_boss": raid.ActEnterBoss,
	"attack":     raid.ActAttack,
	"claim":      raid.ActClaim,
	"leave":      raid.ActLeave,
	"roll":       raid.ActRoll,
	"retry":      raid.ActRetry,
}

func handlingText(waitingpong bool, request protocol.RequestJson, stopping bool, conn *websocket.Conn, connID int, playerID int, room raidRoom, timer *time.Timer) (bool, bool) { //0代表无事发生，1代表continue，2代表return
	switch request.Type {
	case "move":
		room.Move(connID, playerID, request.X, request.Y)
		if !stopping {
			if waitingpong {
				waitingpong = false
			}
			timer.Reset(time.Second * 10)
		}
		return waitingpong, false
	case "text":
		if request.Data == "" {
			writeError("bad_request", stopping, conn, connID)
			return waitingpong, true
		}
		room.Chat(connID, playerID, request.Data)
		if !stopping {
			if waitingpong {
				waitingpong = false
			}
			timer.Reset(time.Second * 10)
		}
		return waitingpong, false
	case "enter_boss", "attack", "claim", "leave", "roll", "retry":
		// 不在连接 G 判断阶段：阶段只归房间 G，拒绝结果由房间经 send 推回（wrong_phase）。
		room.Act(connID, playerID, actionKinds[request.Type])
		if !stopping {
			waitingpong = false
			timer.Reset(time.Second * 10)
		}
		return waitingpong, false
	case "pong":
		if waitingpong && !stopping {
			waitingpong = false
			timer.Reset(time.Second * 10)
		}
		return waitingpong, false
	case "join", "create":
		writeError("already_bound", stopping, conn, connID)
		return waitingpong, true
	default:
		writeError("bad_request", stopping, conn, connID)
		return waitingpong, true
	}
}

// settleMatch 在连接 G 放弃排队时调用（客户端取消、断开、超时、停服）：发出取消，
// 然后等待这次排队申请唯一的那个结果。若结果带房间（取消晚了一步，房间已经建好），
// 本连接已持有房间指针，必须发 PendingEnd 让管理 G 解除对该房间的在途保护。
// 不设超时：放弃等待会留下无人清理的 pendingJoins；上限由匹配 G 与管理 G 存活保证。
func settleMatch(matchch matchmaker, requestch chan<- RoomRequest, reply <-chan match.Result[raidRoom], playerID, connID int) {
	matchch.Cancel(playerID, connID)
	result := <-reply
	if result.Err == nil {
		requestch <- RoomRequest{
			kind:     mgrReqKindPendingEnd,
			connID:   connID,
			playerID: playerID,
			request:  result.Room.ID(),
		}
	}
}

// matchQueueTimeout 是从开始排队算起的上限（截止时间，不因客户端活动而重置），到期即放弃排队。
// 心跳仍由 timer 负责（空闲超时，有活动就重置）。测试中可替换。
var matchQueueTimeout = 60 * time.Second

// handlingMatch 是排队等待阶段：向匹配 G 发排队请求，同时等匹配结果、客户端消息、心跳、排队上限与停服。
// 返回 (room, true) 表示匹配成功，调用方接着走现有进房流程；返回 (nil, false) 表示应结束连接——
// 需要回给客户端的内容已在函数内写出，凡是放弃排队的路径都已经通过 settleMatch 收尾。
// waitingpong、stopping、stop 是跨阶段的连接状态，原地更新。
func handlingMatch(conn *websocket.Conn, connID, playerID int,
	out <-chan WsReadResult, timer *time.Timer, waitingpong *bool,
	stopping *bool, stop *<-chan struct{},
	matchch matchmaker, requestch chan<- RoomRequest, loginKick <-chan raid.KickReason) (raidRoom, bool) {
	reply := make(chan match.Result[raidRoom], 1)
	entry := match.Entry[raidRoom]{
		ConnID:   connID,
		PlayerID: playerID,
		Reply:    reply,
	}
	matchch.Enqueue(entry)
	queueTimer := time.NewTimer(matchQueueTimeout)
	defer queueTimer.Stop()
	timer.Reset(time.Second * 10)
	for {
		select {
		case <-*stop:
			*stopping = true
			*stop = nil
			timer.Stop()
			errClose := conn.Close()
			if errClose != nil {
				log.Printf("conn=%d close connection error: %v", connID, errClose)
			}
			settleMatch(matchch, requestch, reply, playerID, connID)
			return nil, false
		case reason := <-loginKick:
			// 被顶号也是放弃排队：先取消、等到这次申请唯一的结果（带房间就 PendingEnd），再关连接。
			settleMatch(matchch, requestch, reply, playerID, connID)
			closeFrame(reason, conn, connID)
			return nil, false
		case result, _ := <-reply:
			//这一条是真正等待匹配结果
			if result.Err != nil {
				writeError(errorCode(result.Err), *stopping, conn, connID)
				log.Printf("conn=%d matching error: %v", connID, result.Err)
				return nil, false
			}
			return result.Room, true
		case readResult, ok := <-out:
			if !ok {
				settleMatch(matchch, requestch, reply, playerID, connID)
				return nil, false
			}
			if readResult.Err != nil {
				settleMatch(matchch, requestch, reply, playerID, connID)
				if errors.Is(readResult.Err, ErrBadRequest) {
					writeError("bad_request", *stopping, conn, connID)
				}
				log.Printf("conn=%d read result error: %v", connID, readResult.Err)
				return nil, false
			}
			req := readResult.Request
			switch req.Type {
			case "pong":
				if *waitingpong && !*stopping {
					*waitingpong = false
					timer.Reset(time.Second * 10)
				}
			case "cancel_match":
				settleMatch(matchch, requestch, reply, playerID, connID)
				if !*stopping {
					errWrite := writeWsJson(conn, protocol.ResponseJson{Type: "match_cancelled"})
					if errWrite != nil {
						log.Printf("conn=%d write error: %v", connID, errWrite)
						return nil, false
					}
				}
				return nil, false
			case "text":
				writeError("not_in_room", *stopping, conn, connID)
			case "join", "create", "match":
				writeError("already_queued", *stopping, conn, connID)
			default:
				settleMatch(matchch, requestch, reply, playerID, connID)
				writeError("bad_request", *stopping, conn, connID)
				return nil, false
			}
		case <-timer.C:
			if *stopping {
				continue
			}
			select {
			case <-*stop:
				continue
			default:
				if *waitingpong {
					log.Printf("conn=%d heartbeat timeout", connID)
					settleMatch(matchch, requestch, reply, playerID, connID)
					writeError("heartbeat timeout", *stopping, conn, connID)
					return nil, false
				}
				//能进行到这说明应该发送ping了
				responsejson := protocol.ResponseJson{
					Type:   "ping",
					Code:   "",
					RoomID: "",
				}
				errWrite := writeWsJson(conn, responsejson)
				if errWrite != nil {
					settleMatch(matchch, requestch, reply, playerID, connID)
					log.Printf("conn=%d write error: %v", connID, errWrite)
					return nil, false
				}
				*waitingpong = true
				timer.Reset(time.Second * 15)
			}
		case <-queueTimer.C:
			settleMatch(matchch, requestch, reply, playerID, connID)
			writeError("match_timeout", *stopping, conn, connID)
			return nil, false
		}
	}
}
func limitedType(t string) bool {
	switch t {
	case "move", "text":
		return true
	default:
		_, ok := actionKinds[t]
		return ok
	}
}
func closeTooManyMessages(conn *websocket.Conn, connID int) {
	errWrite := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4006, "too many messages"), time.Now().Add(time.Second))
	if errWrite != nil {
		log.Printf("conn=%d write error: %v", connID, errWrite)
	}
}
func responseWs(conn *websocket.Conn, connID int, wg *sync.WaitGroup, stop <-chan struct{}, requestch chan<- RoomRequest, playerID int, matchch matchmaker) {
	defer wg.Done()
	out := make(chan WsReadResult)
	readstop := make(chan struct{})
	kickedCh := make(chan raid.KickReason, 1)
	// loginKick 只由管理 G 发送（顶号），与房间 G 发送的 kickedCh 分开：每条通道各自只有一个发送方。
	loginKick := make(chan raid.KickReason, 1)
	/*逻辑：连接G先建立kickCh通道，然后房间G维护一个kickedConn表，键代表某个连接，
	值代表这个连接的kickedCH，当新的连接接入的时候，房间G关闭旧连接的kickCh，
	连接G发现kickCh被关闭之后就关闭连接*/
	send := make(chan protocol.ResponseJson, 32)
	timer := time.NewTimer(time.Second * 10)
	defer func() {
		timer.Stop()
		close(readstop)
		if err := conn.Close(); err != nil {
			log.Printf("connID :%d, close connection error: %v", connID, err)
		}
		for {
			_, ok := <-out
			if !ok {
				break
			}
		}
	}()
	go readWsLoop(conn, out, readstop)
	log.Printf("player:%d has logged in,connID:%d", playerID, connID)
	// 先登记在线、再做任何进房/排队请求：同一条 requestch 上先发的先到，
	// 管理 G 处理这条连接的 Join/Create 之前一定已经处理了它的 Login。
	requestch <- RoomRequest{kind: mgrReqKindLogin, connID: connID, playerID: playerID, loginKick: loginKick}
	// 任何退出路径都注销。defer 后注册先执行：它晚于下面进房后注册的 Disconnect/PendingEnd 运行。
	defer func() {
		requestch <- RoomRequest{kind: mgrReqKindLogout, connID: connID, playerID: playerID}
	}()
	first := true
	stopping := false
	waitingpong := false
	var room raidRoom
	var pendingC <-chan time.Time
	limiter := ratelimit.NewConnLimiter(time.Now())
	for {
		select {
		case reason := <-kickedCh:
			closeFrame(reason, conn, connID)
			return
		case reason := <-loginKick:
			closeFrame(reason, conn, connID)
			return
		case readresult, ok := <-out:
			if !ok {
				return
			}
			if readresult.Err != nil {
				if errors.Is(readresult.Err, ErrBadRequest) {
					writeError("bad_request", stopping, conn, connID)
				}
				return
			}
			if first {
				var errjoin error
				typeRequest := readresult.Request.Type
				if typeRequest == "match" {
					var okMatch bool
					room, okMatch = handlingMatch(conn, connID, playerID, out, timer, &waitingpong, &stopping, &stop, matchch, requestch, loginKick)
					if !okMatch {
						return
					}
					first = false
				} else {
					room, errjoin = Join(&first, readresult.Request, connID, playerID, requestch)
				}
				if errjoin != nil {
					log.Printf("conn=%d bind failed: %v", connID, errjoin)
					if errWrite := conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); errWrite != nil {
						log.Printf("conn=%d set write deadline error: %v", connID, errWrite)
						return
					}
					code := errorCode(errjoin)
					writeError(code, stopping, conn, connID)
					return
				}
				defer func() {
					room.Disconnect(connID, playerID)
					requestch <- RoomRequest{kind: mgrReqKindPendingEnd, request: room.ID(), connID: connID, playerID: playerID}
				}()
				joinedCh := make(chan raid.JoinResult, 1)
				room.Join(connID, playerID, joinedCh, kickedCh, send)
				snapshot, okW := waitingJoined(requestch, joinedCh, timer, &stopping, &stop, room, conn, connID, kickedCh, loginKick, playerID)
				if !okW {
					return
				}
				if !stopping {
					responsejson := protocol.ResponseJson{
						Type:     "joined",
						RoomID:   room.ID(),
						Code:     "",
						State:    &snapshot,
						PlayerID: playerID,
					}
					if errWrite := writeWsJson(conn, responsejson); errWrite != nil {
						log.Printf("conn=%d write error: %v", connID, errWrite)
						return
					}
					timer.Reset(time.Second * 10)
				}

				continue
			}
			var ifReturn bool
			reqs := []protocol.RequestJson{readresult.Request}
			if limitedType(readresult.Request.Type) {
				ifKick := false
				reqs, ifKick = limiter.OnMessage(readresult.Request, time.Now())
				if ifKick {
					closeTooManyMessages(conn, connID)
					return
				}
			}
			for _, req := range reqs {
				waitingpong, ifReturn = handlingText(waitingpong, req, stopping, conn, connID, playerID, room, timer)
				if ifReturn {
					return
				}
			}
			if pendingC == nil {
				d, okT := limiter.TimerWait(time.Now())
				if okT {
					pendingC = time.After(d)
				}
			}
		case <-pendingC:
			pendingC = nil
			req, okr := limiter.OnTimer(time.Now())
			ifReturn := false
			if okr {
				waitingpong, ifReturn = handlingText(waitingpong, req, stopping, conn, connID, playerID, room, timer)
				if ifReturn {
					return
				}
			}
			d, okT := limiter.TimerWait(time.Now())
			if okT {
				pendingC = time.After(d)
			}
		case <-timer.C:
			if stopping {
				continue
			}
			select {
			case <-stop:
				continue
			default:
				if first {
					log.Printf("conn:%d first request timeout", connID)
					return
				}
				if waitingpong {
					log.Printf("conn=%d roomID=%s heartbeat timeout", connID, room.ID())
					writeError("heartbeat timeout", stopping, conn, connID)
					return
				}
				//能进行到这说明应该发送ping了
				responsejson := protocol.ResponseJson{
					Type:   "ping",
					Code:   "",
					RoomID: "",
				}
				errWrite := writeWsJson(conn, responsejson)
				if errWrite != nil {
					log.Printf("conn=%d write error: %v", connID, errWrite)
					return
				}
				waitingpong = true
				timer.Reset(time.Second * 15)
			}
		case sendMsg, _ := <-send:
			length := int64(len(send) + 1)
			recordSendBacklog(length)
			if !stopping {
				errWrite := writeWsJson(conn, sendMsg)
				if errWrite != nil {
					log.Printf("conn: %d write response error: %v", connID, errWrite)
					return
				}
			}
		case <-stop:
			stopping = true
			stop = nil
			timer.Stop()
			if errClose := conn.Close(); errClose != nil {
				log.Printf("conn=%d close: %v", connID, errClose)
			}
		}
	}
}
