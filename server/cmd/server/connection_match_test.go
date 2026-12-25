package main

import (
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"relicraid/internal/match"
	"relicraid/internal/protocol"
	"relicraid/internal/raid"
)

// matchCall 是连接 G 对匹配 G 的一次调用：Enqueue 带完整 entry；Cancel 只填 PlayerID 与 ConnID。
type matchCall struct {
	cancel bool
	entry  match.Entry[raidRoom]
}

// fakeMatcher 代替匹配 G：每次调用都交给测试 G（无缓冲，测试不收就阻塞，与真匹配 G 的请求通道一样）。
type fakeMatcher chan matchCall

func (f fakeMatcher) Enqueue(e match.Entry[raidRoom]) { f <- matchCall{entry: e} }

func (f fakeMatcher) Cancel(playerID, connID int) {
	f <- matchCall{cancel: true, entry: match.Entry[raidRoom]{PlayerID: playerID, ConnID: connID}}
}

// 测试 G 扮演匹配 G：收下取消请求，按场景回复这次排队申请唯一的结果。
func TestSettleMatch(t *testing.T) {
	room := raid.New("room_11", raid.Config{})
	for _, scenario := range []struct {
		name        string
		result      match.Result[raidRoom]
		wantPending bool
	}{
		{name: "cancelled_while_queued", result: match.Result[raidRoom]{Err: match.ErrMatchCancelled}},
		{name: "late_cancel_room_built", result: match.Result[raidRoom]{Room: room}, wantPending: true},
		{name: "late_cancel_build_failed", result: match.Result[raidRoom]{Err: ErrBadRequest}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			matchch := make(fakeMatcher)
			requestch := make(chan RoomRequest, 1)
			reply := make(chan match.Result[raidRoom], 1)
			release := make(chan struct{})
			go func() {
				req := <-matchch
				if !req.cancel || req.entry.PlayerID != 1001 || req.entry.ConnID != 41 {
					t.Errorf("request=%+v, want a cancel for player 1001 conn 41", req)
				}
				<-release
				reply <- scenario.result
			}()

			done := make(chan struct{})
			go func() {
				settleMatch(matchch, requestch, reply, 1001, 41)
				close(done)
			}()

			// 结果到达之前不能返回：提前返回就可能漏发 PendingEnd。
			select {
			case <-done:
				t.Fatal("settleMatch returned before the match result arrived")
			case <-time.After(100 * time.Millisecond):
			}
			close(release)
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("settleMatch did not return after the result arrived")
			}

			if !scenario.wantPending {
				if len(requestch) != 0 {
					t.Fatalf("sent %+v, want no PendingEnd when no room was handed over", <-requestch)
				}
				return
			}
			if len(requestch) != 1 {
				t.Fatal("room was built but no PendingEnd was sent; pendingJoins would block recycling forever")
			}
			got := <-requestch
			if got.kind != mgrReqKindPendingEnd || got.request != room.ID() || got.connID != 41 || got.playerID != 1001 {
				t.Fatalf("PendingEnd=%+v, want kind=PendingEnd request=%s conn=41 player=1001", got, room.ID())
			}
		})
	}
}

// matchHarness 驱动一次排队阶段：服务端连接交给 handlingMatch，测试 G 扮演匹配 G 和客户端。
type matchHarness struct {
	t         *testing.T
	client    *websocket.Conn
	matchch   fakeMatcher
	requestch chan RoomRequest
	stop      chan struct{}
	msgs      chan protocol.ResponseJson
	clientErr chan error
	done      chan struct{}
	loginKick chan raid.KickReason // 测试 G 扮演管理 G，往里发顶号通知

	// 以下只在 done 关闭后读取。
	room                  raidRoom
	ok                    bool
	waitingpong, stopping bool
}

func startMatchHarness(t *testing.T) *matchHarness {
	t.Helper()
	server, client := newWebSocketTestPair(t)
	h := &matchHarness{
		t:         t,
		client:    client,
		matchch:   make(fakeMatcher),
		requestch: make(chan RoomRequest, 4),
		stop:      make(chan struct{}),
		msgs:      make(chan protocol.ResponseJson, 16),
		clientErr: make(chan error, 1),
		done:      make(chan struct{}),
		loginKick: make(chan raid.KickReason, 1),
	}
	out := make(chan WsReadResult)
	readstop := make(chan struct{})
	go readWsLoop(server, out, readstop)
	go func() {
		for {
			var r protocol.ResponseJson
			if err := client.ReadJSON(&r); err != nil {
				h.clientErr <- err
				return
			}
			h.msgs <- r
		}
	}()
	timer := time.NewTimer(10 * time.Second)
	stop := (<-chan struct{})(h.stop)
	go func() {
		defer close(h.done)
		h.room, h.ok = handlingMatch(server, 41, 1001, out, timer, &h.waitingpong, &h.stopping, &stop, h.matchch, h.requestch, h.loginKick)
	}()
	t.Cleanup(func() {
		select {
		case <-h.done:
		case <-time.After(2 * time.Second):
			t.Error("handlingMatch did not return during cleanup")
		}
		timer.Stop()
		close(readstop)
		server.Close()
		client.Close()
		for range out {
		}
	})
	return h
}

func (h *matchHarness) send(req protocol.RequestJson) {
	h.t.Helper()
	if err := h.client.WriteJSON(req); err != nil {
		h.t.Fatal(err)
	}
}

// expectEnqueue 收下排队请求并交出这次申请的回复通道（匹配 G 持有的发送端）。
func (h *matchHarness) expectEnqueue() chan<- match.Result[raidRoom] {
	h.t.Helper()
	select {
	case req := <-h.matchch:
		if req.cancel || req.entry.PlayerID != 1001 || req.entry.ConnID != 41 {
			h.t.Fatalf("first request=%+v, want an enqueue for player 1001 conn 41", req)
		}
		if req.entry.Reply == nil || cap(req.entry.Reply) != 1 {
			h.t.Fatalf("enqueue reply cap=%d, want a dedicated channel with capacity 1", cap(req.entry.Reply))
		}
		return req.entry.Reply
	case <-time.After(time.Second):
		h.t.Fatal("handlingMatch did not send an enqueue request")
	}
	return nil
}

func (h *matchHarness) expectCancel() {
	h.t.Helper()
	select {
	case req := <-h.matchch:
		if !req.cancel || req.entry.PlayerID != 1001 || req.entry.ConnID != 41 {
			h.t.Fatalf("request=%+v, want a cancel for player 1001 conn 41", req)
		}
	case <-time.After(time.Second):
		h.t.Fatal("abandoning the queue did not send a cancel; the entry would stay queued and occupied")
	}
}

func (h *matchHarness) expectMsg(typ, code string) {
	h.t.Helper()
	select {
	case r := <-h.msgs:
		if r.Type != typ || r.Code != code {
			h.t.Fatalf("client received %+v, want type=%q code=%q", r, typ, code)
		}
	case err := <-h.clientErr:
		h.t.Fatalf("client connection ended (%v), want type=%q code=%q", err, typ, code)
	case <-time.After(time.Second):
		h.t.Fatalf("client received nothing, want type=%q code=%q", typ, code)
	}
}

func (h *matchHarness) expectNoMsg() {
	h.t.Helper()
	select {
	case r := <-h.msgs:
		h.t.Fatalf("client received unexpected %+v", r)
	case <-time.After(100 * time.Millisecond):
	}
}

func (h *matchHarness) waitReturn() {
	h.t.Helper()
	select {
	case <-h.done:
	case <-time.After(2 * time.Second):
		h.t.Fatal("handlingMatch did not return")
	}
}

func (h *matchHarness) stillWaiting() {
	h.t.Helper()
	select {
	case <-h.done:
		h.t.Fatal("handlingMatch returned, want it still queued")
	default:
	}
}

func (h *matchHarness) expectNoPendingEnd() {
	h.t.Helper()
	if len(h.requestch) != 0 {
		h.t.Fatalf("sent %+v, want no PendingEnd", <-h.requestch)
	}
}

func TestHandlingMatchSuccess(t *testing.T) {
	h := startMatchHarness(t)
	reply := h.expectEnqueue()
	room := raid.New("room_11", raid.Config{})
	reply <- match.Result[raidRoom]{Room: room}
	h.waitReturn()
	if !h.ok || h.room != room {
		t.Fatalf("returned (%v, %t), want the matched room and true", h.room, h.ok)
	}
	// 匹配成功不是放弃排队：不发取消、不发 PendingEnd（PendingEnd 由后续进房流程在 joined 后发），
	// 也不替调用方写 joined。
	select {
	case req := <-h.matchch:
		t.Fatalf("sent %+v after a successful match", req)
	case <-time.After(50 * time.Millisecond):
	}
	h.expectNoPendingEnd()
	h.expectNoMsg()
}

func TestHandlingMatchFailedResult(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		err      error
		wantCode string
	}{
		{name: "already_queued", err: match.ErrAlreadyQueued, wantCode: "already_queued"},
		{name: "build_failed", err: InternalError, wantCode: "internal_error"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			h := startMatchHarness(t)
			reply := h.expectEnqueue()
			reply <- match.Result[raidRoom]{Err: scenario.err}
			h.expectMsg("error", scenario.wantCode)
			h.waitReturn()
			if h.ok || h.room != nil {
				t.Fatalf("returned (%v, %t), want (nil, false)", h.room, h.ok)
			}
			// 结果已经到手，这次申请已结束：不能再发取消。
			select {
			case req := <-h.matchch:
				t.Fatalf("sent %+v after the request already had its result", req)
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}

func TestHandlingMatchCancel(t *testing.T) {
	t.Run("cancelled_while_queued", func(t *testing.T) {
		h := startMatchHarness(t)
		reply := h.expectEnqueue()
		h.send(protocol.RequestJson{Type: "cancel_match"})
		h.expectCancel()
		reply <- match.Result[raidRoom]{Err: match.ErrMatchCancelled}
		h.expectMsg("match_cancelled", "")
		h.waitReturn()
		if h.ok || h.room != nil {
			t.Fatalf("returned (%v, %t), want (nil, false)", h.room, h.ok)
		}
		h.expectNoPendingEnd()
	})
	t.Run("cancel_too_late_room_built", func(t *testing.T) {
		h := startMatchHarness(t)
		reply := h.expectEnqueue()
		h.send(protocol.RequestJson{Type: "cancel_match"})
		h.expectCancel()
		room := raid.New("room_11", raid.Config{})
		reply <- match.Result[raidRoom]{Room: room}
		h.expectMsg("match_cancelled", "")
		h.waitReturn()
		if h.ok || h.room != nil {
			t.Fatalf("returned (%v, %t), want (nil, false): the player asked to leave, do not enter the room", h.room, h.ok)
		}
		select {
		case got := <-h.requestch:
			if got.kind != mgrReqKindPendingEnd || got.request != room.ID() {
				t.Fatalf("sent %+v, want PendingEnd for %s", got, room.ID())
			}
		default:
			t.Fatal("room was built for a cancelled player but no PendingEnd was sent")
		}
	})
}

// 排队期间不影响匹配的请求：回错误码，继续排队。
func TestHandlingMatchKeepsQueueing(t *testing.T) {
	h := startMatchHarness(t)
	reply := h.expectEnqueue()
	for _, tc := range []struct {
		req  protocol.RequestJson
		code string
	}{
		{protocol.RequestJson{Type: "text", Data: "hello"}, "not_in_room"},
		{protocol.RequestJson{Type: "join", RoomID: "room_1"}, "already_queued"},
		{protocol.RequestJson{Type: "create"}, "already_queued"},
		{protocol.RequestJson{Type: "match"}, "already_queued"},
	} {
		h.send(tc.req)
		h.expectMsg("error", tc.code)
		h.stillWaiting()
	}
	// 未在等待 pong 时收到 pong：不回复、不结束。
	h.send(protocol.RequestJson{Type: "pong"})
	h.expectNoMsg()
	h.stillWaiting()

	room := raid.New("room_11", raid.Config{})
	reply <- match.Result[raidRoom]{Room: room}
	h.waitReturn()
	if !h.ok || h.room != room {
		t.Fatalf("returned (%v, %t), want the matched room after the extra requests", h.room, h.ok)
	}
}

// 所有放弃排队的路径都要经过 settleMatch：发取消并等到这次申请唯一的结果。
func TestHandlingMatchAbandons(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		trigger  func(h *matchHarness)
		wantType string
		wantCode string
		noReply  bool // 客户端已断开或停服：不期待任何回包
		stopping bool
	}{
		{name: "unknown_type", trigger: func(h *matchHarness) { h.send(protocol.RequestJson{Type: "dance"}) }, wantType: "error", wantCode: "bad_request"},
		{name: "client_disconnect", trigger: func(h *matchHarness) { h.client.Close() }, noReply: true},
		{name: "server_stop", trigger: func(h *matchHarness) { close(h.stop) }, noReply: true, stopping: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			h := startMatchHarness(t)
			reply := h.expectEnqueue()
			scenario.trigger(h)
			h.expectCancel()
			// 取消晚了一步、房间已建好：必须发 PendingEnd。用最难的情况检验收尾。
			room := raid.New("room_11", raid.Config{})
			reply <- match.Result[raidRoom]{Room: room}
			if !scenario.noReply {
				h.expectMsg(scenario.wantType, scenario.wantCode)
			}
			h.waitReturn()
			if h.ok || h.room != nil {
				t.Fatalf("returned (%v, %t), want (nil, false)", h.room, h.ok)
			}
			if h.stopping != scenario.stopping {
				t.Fatalf("stopping=%t, want %t", h.stopping, scenario.stopping)
			}
			select {
			case got := <-h.requestch:
				if got.kind != mgrReqKindPendingEnd || got.request != room.ID() {
					t.Fatalf("sent %+v, want PendingEnd for %s", got, room.ID())
				}
			default:
				t.Fatal("abandoned after the room was built but no PendingEnd was sent")
			}
		})
	}
}

// 排队上限是截止时间：客户端一直有活动也不延长。
func TestHandlingMatchQueueTimeout(t *testing.T) {
	old := matchQueueTimeout
	matchQueueTimeout = 300 * time.Millisecond
	t.Cleanup(func() { matchQueueTimeout = old })

	h := startMatchHarness(t)
	reply := h.expectEnqueue()
	// 期间持续有活动：每 100ms 发一次 text，若误用心跳计时器，截止时间会被不断推迟。
	for i := 0; i < 2; i++ {
		time.Sleep(100 * time.Millisecond)
		h.send(protocol.RequestJson{Type: "text", Data: "still here"})
		h.expectMsg("error", "not_in_room")
	}
	h.expectCancel()
	reply <- match.Result[raidRoom]{Err: match.ErrMatchCancelled}
	h.expectMsg("error", "match_timeout")
	h.waitReturn()
	if h.ok || h.room != nil {
		t.Fatalf("returned (%v, %t), want (nil, false)", h.room, h.ok)
	}
	h.expectNoPendingEnd()
}
