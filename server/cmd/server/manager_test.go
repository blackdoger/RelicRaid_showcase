package main

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"relicraid/internal/protocol"
	"relicraid/internal/raid"
)

func TestRoomMonitorAuthorization(t *testing.T) {
	rooms := NewRoomList()
	fakes := make(map[string]*fakeRoom)
	for _, roomID := range []string{"allowed", "missing_list", "nil_list", "empty_list"} {
		fakes[roomID] = newFakeRoom(roomID, 16)
		rooms.rooms[roomID] = fakes[roomID]
	}
	rooms.allowedPlayers["allowed"] = map[int]struct{}{1001: {}}
	rooms.allowedPlayers["nil_list"] = nil
	rooms.allowedPlayers["empty_list"] = map[int]struct{}{}
	rooms.allowedPlayers["missing_room"] = map[int]struct{}{1001: {}}
	cases := []struct {
		name     string
		roomID   string
		playerID int
		connID   int
		wantErr  error
	}{
		{name: "unlisted_player", roomID: "allowed", playerID: 1002, connID: 1001, wantErr: ErrRoomForbidden},
		{name: "missing_allowlist", roomID: "missing_list", playerID: 1001, connID: 11, wantErr: ErrRoomForbidden},
		{name: "nil_allowlist", roomID: "nil_list", playerID: 1001, connID: 12, wantErr: ErrRoomForbidden},
		{name: "empty_allowlist", roomID: "empty_list", playerID: 1001, connID: 13, wantErr: ErrRoomForbidden},
		{name: "missing_room_with_permission", roomID: "missing_room", playerID: 1001, connID: 14, wantErr: ErrRoomNotFound},
		{name: "allowed_after_rejections", roomID: "allowed", playerID: 1001, connID: 15},
		{name: "rejected_after_approval", roomID: "allowed", playerID: 1002, connID: 16, wantErr: ErrRoomForbidden},
	}
	requests := make(chan RoomRequest, len(cases))
	replies := make([]chan BindResult, len(cases))
	for index, testCase := range cases {
		replies[index] = make(chan BindResult, 2)
		requests <- RoomRequest{kind: mgrReqKindJoin, connID: testCase.connID, playerID: testCase.playerID, request: testCase.roomID, reply: replies[index]}
	}
	close(requests)
	finished := make(chan struct{})
	go RoomMonitor(requests, rooms, finished)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("manager did not process all requests and stop")
	}
	for index, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if len(replies[index]) != 1 {
				t.Fatalf("replies=%d, want exactly one", len(replies[index]))
			}
			result := <-replies[index]
			if result.connID != testCase.connID || !errors.Is(result.err, testCase.wantErr) {
				t.Fatalf("result=%+v, want conn=%d error=%v", result, testCase.connID, testCase.wantErr)
			}
			if testCase.wantErr != nil {
				if result.ok || result.room != nil {
					t.Fatalf("rejection exposed a room or became successful: %+v", result)
				}
			} else if !result.ok || result.room != rooms.rooms[testCase.roomID] {
				t.Fatalf("allowed request did not bind to the expected room: %+v", result)
			}
		})
	}
	wantPending := map[string]map[int]struct{}{"allowed": {15: {}}}
	if !reflect.DeepEqual(rooms.pendingJoins, wantPending) {
		t.Errorf("pending joins=%v, want %v", rooms.pendingJoins, wantPending)
	}
	// 审批只回复连接 G，不碰房间：进房由连接 G 拿到房间后自己调用 Join。
	for roomID, room := range fakes {
		if len(room.calls) != 0 {
			t.Errorf("authorization unexpectedly called room %s: %+v", roomID, takeCalls(room))
		}
	}
}

func TestRoomMonitorHandlesBothInputs(t *testing.T) {
	rooms := NewRoomList()
	room := raid.New("fixed", raid.Config{})
	rooms.rooms[room.ID()] = room
	rooms.allowedPlayers[room.ID()] = map[int]struct{}{1001: {}}
	requests := make(chan RoomRequest)
	managerDone := make(chan struct{})
	go room.Run()
	go RoomMonitor(requests, rooms, managerDone)
	var stopOnce sync.Once
	stopManager := func() {
		stopOnce.Do(func() { close(requests) })
		select {
		case <-managerDone:
		case <-time.After(2 * time.Second):
			t.Fatal("manager did not exit when request input closed")
		}
	}
	t.Cleanup(func() {
		stopManager()
		room.Close()
		select {
		case <-room.Done():
		case <-time.After(2 * time.Second):
			t.Error("room did not stop")
		}
	})
	sendCandidate := func(candidate *raid.Room) {
		t.Helper()
		select {
		case rooms.recycleCh <- candidate:
		case <-time.After(2 * time.Second):
			t.Fatal("manager did not receive recycle candidate")
		}
	}
	join := func(connID int) {
		t.Helper()
		reply := make(chan BindResult, 1)
		select {
		case requests <- RoomRequest{kind: mgrReqKindJoin, request: room.ID(), connID: connID, playerID: 1001, reply: reply}:
		case <-time.After(2 * time.Second):
			t.Fatal("manager did not receive join after candidate")
		}
		select {
		case result := <-reply:
			if !result.ok || result.room != room || result.connID != connID || result.err != nil {
				t.Fatalf("join after candidate failed: %+v", result)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("manager did not answer join")
		}
	}
	missingRoom := raid.New("missing", raid.Config{})
	staleRoom := raid.New(room.ID(), raid.Config{})
	sendCandidate(nil)
	sendCandidate(missingRoom)
	sendCandidate(staleRoom)
	sendCandidate(room)
	join(41)
	sendCandidate(room)
	select {
	case requests <- RoomRequest{kind: mgrReqKindPendingEnd, request: room.ID(), connID: 41}:
	case <-time.After(2 * time.Second):
		t.Fatal("manager did not receive pending completion")
	}
	sendCandidate(room)
	join(58)
	stopManager()
	if rooms.rooms[room.ID()] != room || !reflect.DeepEqual(rooms.pendingJoins[room.ID()], map[int]struct{}{58: {}}) {
		t.Error("interleaved candidates changed the fixed room or pending approvals")
	}
	// missingRoom、staleRoom 没有 Run：管理 G 若向它们发 CanRecycle，会一直等回复，后面的 join 就收不到答复。
	// 所以能走到这里，就说明管理 G 没有向未登记或过期的房间发消息。
}

func TestRoomMonitorWaitsForRecycleRecheck(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		t.Run(fmt.Sprintf("reply_%t", allowed), func(t *testing.T) {
			rooms := NewRoomList()
			// 回收复查的答案由真房间给：有回收通道且房间空 → true。这里给一个没人读的回收通道，
			// 房间空时只往它里面非阻塞地发自己，不会打扰管理 G 的 recycleCh。
			cfg := raid.Config{}
			if allowed {
				cfg.RecycleCh = make(chan *raid.Room, 1)
			}
			room := raid.New("candidate", cfg)
			rooms.rooms[room.ID()] = room
			otherRoom := raid.New("other", raid.Config{})
			rooms.rooms[otherRoom.ID()] = otherRoom
			rooms.allowedPlayers[otherRoom.ID()] = map[int]struct{}{1001: {}}
			requests := make(chan RoomRequest, 1)
			managerDone := make(chan struct{})
			// 房间先不 Run：管理 G 的 CanRecycle 发进 inbox 后等不到回复，模拟"复查还没回来"。
			var startOnce sync.Once
			startRoom := func() { startOnce.Do(func() { go room.Run() }) }
			go RoomMonitor(requests, rooms, managerDone)
			t.Cleanup(func() {
				startRoom()
				close(requests)
				select {
				case <-managerDone:
				case <-time.After(2 * time.Second):
					t.Error("manager did not stop after recheck")
					return
				}
				// 管理 G 没回收它，就由测试关掉。
				if rooms.rooms[room.ID()] == room {
					room.Close()
					<-room.Done()
				}
			})
			select {
			case rooms.recycleCh <- room:
			case <-time.After(2 * time.Second):
				t.Fatal("manager did not accept candidate")
			}
			approval := make(chan BindResult, 1)
			requests <- RoomRequest{kind: mgrReqKindJoin, request: otherRoom.ID(), connID: 58, playerID: 1001, reply: approval}
			select {
			case <-approval:
				t.Fatal("manager approved a join before receiving recheck result")
			case <-time.After(50 * time.Millisecond):
			}
			startRoom()
			if allowed {
				// 房间 G 只有在 inbox 被关闭后才会退出，所以 Done 关闭就说明管理 G 调了 Close。
				select {
				case <-room.Done():
				case <-time.After(2 * time.Second):
					t.Fatal("manager did not close recycled room")
				}
			}
			select {
			case result := <-approval:
				if !result.ok || result.room != otherRoom {
					t.Fatal("manager did not resume normal approvals after recheck")
				}
				// 真房间关掉 inbox 后很快就退出，所以这一条抓不稳"管理 G 没等 Done 就继续"，只能偶尔抓到。
				select {
				case <-room.Done():
					if !allowed {
						t.Fatal("manager closed a room whose recheck said it cannot be recycled")
					}
				default:
					if allowed {
						t.Fatal("manager resumed before room exit confirmation")
					}
				}
			case <-time.After(2 * time.Second):
				t.Fatal("manager remained blocked after recheck reply")
			}
			select {
			case rooms.recycleCh <- otherRoom:
			case <-time.After(2 * time.Second):
				t.Fatal("manager did not accept candidate with pending join")
			}
			// 发送也要带超时：管理 G 若卡在对 otherRoom 的 CanRecycle 上，requests 的缓冲满了，裸发送会让测试一直挂着。
			for _, request := range []RoomRequest{
				{kind: mgrReqKindPendingEnd, request: otherRoom.ID(), connID: 58},
				{kind: mgrReqKindJoin, request: otherRoom.ID(), connID: 63, playerID: 1001, reply: approval},
			} {
				select {
				case requests <- request:
				case <-time.After(2 * time.Second):
					t.Fatal("manager stopped taking requests; it may have queried a room with a pending join")
				}
			}
			select {
			case result := <-approval:
				if !result.ok || result.connID != 63 {
					t.Fatal("manager failed to process completion and next join")
				}
			case <-time.After(2 * time.Second):
				// otherRoom 没有 Run：管理 G 若对有 pending 的房间发了 CanRecycle，就会停在这里等回复。
				t.Fatal("pending candidate prevented completion handling; manager may have queried a room with a pending join")
			}
		})
	}
}

func TestRoomMonitorRecyclesIdleRoom(t *testing.T) {
	// 拆包前还有 expired_player_true：预置一个保留期已过的玩家，看房间照样被回收。
	// 预置玩家要写房间内部字段，"过期玩家算空房"由 raid 的 TestRoomEmptyAfterRetentionAndConnectionCleanup 管；
	// 对管理 G 来说两种情况一样（房间自己报候选、复查答 true），所以只留这一种。
	for _, expiredPlayer := range []bool{false} {
		t.Run(fmt.Sprintf("expired_player_%t", expiredPlayer), func(t *testing.T) {
			t.Parallel()
			rooms := NewRoomList()
			room := raid.New("room_1", raid.Config{RecycleCh: rooms.recycleCh})
			fixedRoom := raid.New("room_2", raid.Config{})
			rooms.rooms[room.ID()] = room
			rooms.rooms[fixedRoom.ID()] = fixedRoom
			rooms.allowedPlayers[room.ID()] = map[int]struct{}{1001: {}}
			rooms.allowedPlayers[fixedRoom.ID()] = map[int]struct{}{1001: {}}
			rooms.pendingJoins[room.ID()] = make(map[int]struct{})
			rooms.usedNum = 2
			requests := make(chan RoomRequest)
			managerDone := make(chan struct{})
			go room.Run()
			go fixedRoom.Run()
			go RoomMonitor(requests, rooms, managerDone)
			var stopOnce sync.Once
			stopManager := func() {
				t.Helper()
				stopOnce.Do(func() { close(requests) })
				select {
				case <-managerDone:
				case <-time.After(2 * time.Second):
					t.Fatal("manager did not stop after recycling")
				}
			}
			t.Cleanup(func() {
				stopManager()
				for _, remaining := range rooms.rooms {
					remaining.Close()
				}
				for _, remaining := range rooms.rooms {
					select {
					case <-remaining.Done():
					case <-time.After(2 * time.Second):
						t.Error("remaining room did not stop")
					}
				}
			})
			select {
			case <-room.Done():
			case <-time.After(3 * time.Second):
				t.Fatal("idle room was not recycled by its ticker")
			}
			select {
			case rooms.recycleCh <- room:
			case <-time.After(2 * time.Second):
				t.Fatal("manager did not accept stale candidate")
			}
			ask := func(request RoomRequest) BindResult {
				t.Helper()
				reply := make(chan BindResult, 1)
				request.reply = reply
				select {
				case requests <- request:
				case <-time.After(2 * time.Second):
					t.Fatal("manager did not receive request after recycling")
				}
				select {
				case result := <-reply:
					return result
				case <-time.After(2 * time.Second):
					t.Fatal("manager did not answer after recycling")
					return BindResult{}
				}
			}
			missing := ask(RoomRequest{kind: mgrReqKindJoin, request: room.ID(), connID: 41, playerID: 1001})
			if missing.ok || missing.room != nil || !errors.Is(missing.err, ErrRoomNotFound) {
				t.Fatalf("join to recycled room returned %+v", missing)
			}
			created := ask(RoomRequest{kind: mgrReqKindCreate, request: "CREATE BY USER", connID: 58, playerID: 1001})
			if !created.ok || created.room == nil || created.room.ID() != "room_3" {
				t.Fatal("new room did not receive a fresh ID after recycling")
			}
			stopManager()
			if _, exists := rooms.rooms[room.ID()]; exists {
				t.Error("recycled room remains registered")
			}
			if _, exists := rooms.allowedPlayers[room.ID()]; exists {
				t.Error("recycled room permissions remain registered")
			}
			if _, exists := rooms.pendingJoins[room.ID()]; exists {
				t.Error("recycled room pending set remains registered")
			}
			if len(rooms.rooms) != 2 || rooms.rooms[fixedRoom.ID()] != fixedRoom || rooms.usedNum != 3 {
				t.Error("recycling changed unrelated room or allocation count")
			}
		})
	}
}

func TestRoomMonitorCompletesPendingJoins(t *testing.T) {
	rooms := NewRoomList()
	fakes := make(map[string]*fakeRoom)
	for _, roomID := range []string{"first", "second"} {
		fakes[roomID] = newFakeRoom(roomID, 16)
		rooms.rooms[roomID] = fakes[roomID]
		rooms.allowedPlayers[roomID] = map[int]struct{}{1001: {}}
	}
	firstRoom := fakes["first"]
	approvals := make(chan BindResult, 3)
	unwantedReplies := make(chan BindResult, 6)
	messages := []RoomRequest{
		{kind: mgrReqKindJoin, request: "first", connID: 41, playerID: 1001, reply: approvals},
		{kind: mgrReqKindJoin, request: "first", connID: 58, playerID: 1001, reply: approvals},
		{kind: mgrReqKindJoin, request: "second", connID: 63, playerID: 1001, reply: approvals},
		{kind: mgrReqKindPendingEnd, request: "second", connID: 41, reply: unwantedReplies},
		{kind: mgrReqKindPendingEnd, request: "first", connID: 41, reply: unwantedReplies},
		{kind: mgrReqKindPendingEnd, request: "first", connID: 41, reply: unwantedReplies},
		{kind: mgrReqKindPendingEnd, request: "first", connID: 99, reply: unwantedReplies},
		{kind: mgrReqKindPendingEnd, request: "second", connID: 63, reply: unwantedReplies},
		{kind: mgrReqKindPendingEnd, request: "missing", connID: 58, reply: unwantedReplies},
		{kind: mgrReqKindPendingEnd, request: "missing", connID: 58},
	}
	requests := make(chan RoomRequest, len(messages))
	for _, message := range messages {
		requests <- message
	}
	close(requests)
	finished := make(chan struct{})
	go RoomMonitor(requests, rooms, finished)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("manager blocked while completing pending joins")
	}
	if len(approvals) != 3 || len(unwantedReplies) != 0 {
		t.Fatalf("approval replies=%d completion replies=%d, want 3 and 0", len(approvals), len(unwantedReplies))
	}
	for len(approvals) > 0 {
		if result := <-approvals; !result.ok || result.err != nil {
			t.Fatalf("approval failed: %+v", result)
		}
	}
	if !reflect.DeepEqual(rooms.pendingJoins["first"], map[int]struct{}{58: {}}) || len(rooms.pendingJoins["second"]) != 0 || len(rooms.pendingJoins["missing"]) != 0 {
		t.Errorf("unexpected pending joins after completions: %v", rooms.pendingJoins)
	}
	if len(rooms.rooms) != 2 || rooms.rooms["first"] != firstRoom || len(rooms.allowedPlayers["first"]) != 1 {
		t.Error("completion changed room registration or permissions")
	}
	// 结束 pending 只改管理 G 自己的表，不能通知房间（例如误发 Disconnect 让在线玩家掉线）。
	for roomID, room := range fakes {
		if len(room.calls) != 0 {
			t.Errorf("ending a pending join called room %s: %+v", roomID, takeCalls(room))
		}
	}
}

func TestJoinRequestAndResult(t *testing.T) {
	target := raid.New("first", raid.Config{})
	found := BindResult{connID: 7, room: target, ok: true}
	cases := []struct {
		name         string
		request      protocol.RequestJson
		wantRequest  string // 空字符串表示输入不合法，不能提交申请。
		wantKind     mgrReqKind
		reply        BindResult
		wantErr      bool
		wantError    error
		notFirst     bool
		closeReply   bool
		wantInternal bool
	}{
		{name: "valid", request: protocol.RequestJson{Type: "join", RoomID: "first"}, wantRequest: "first", wantKind: mgrReqKindJoin, reply: found},
		{name: "room_id_is_not_trimmed", request: protocol.RequestJson{Type: "join", RoomID: " first "}, wantRequest: " first ", wantKind: mgrReqKindJoin, reply: BindResult{connID: 7, err: ErrRoomNotFound}, wantErr: true, wantError: ErrRoomNotFound},
		{name: "missing_room", request: protocol.RequestJson{Type: "join", RoomID: "missing"}, wantRequest: "missing", wantKind: mgrReqKindJoin, reply: BindResult{connID: 7, err: ErrRoomNotFound}, wantErr: true, wantError: ErrRoomNotFound},
		{name: "forbidden_room", request: protocol.RequestJson{Type: "join", RoomID: "first"}, wantRequest: "first", wantKind: mgrReqKindJoin, reply: BindResult{connID: 7, err: ErrRoomForbidden}, wantErr: true, wantError: ErrRoomForbidden},
		{name: "wrapped_forbidden", request: protocol.RequestJson{Type: "join", RoomID: "first"}, wantRequest: "first", wantKind: mgrReqKindJoin, reply: BindResult{connID: 7, err: fmt.Errorf("permission denied: %w", ErrRoomForbidden)}, wantErr: true, wantError: ErrRoomForbidden},
		{name: "join_failure_without_cause", request: protocol.RequestJson{Type: "join", RoomID: "first"}, wantRequest: "first", wantKind: mgrReqKindJoin, reply: BindResult{connID: 7}, wantErr: true, wantError: InternalError, wantInternal: true},
		{name: "create_failure_with_cause", request: protocol.RequestJson{Type: "create"}, wantRequest: "CREATE BY USER", wantKind: mgrReqKindCreate, reply: BindResult{connID: 7, err: ErrBadRequest}, wantErr: true, wantError: ErrBadRequest},
		{name: "empty", request: protocol.RequestJson{}, reply: found, wantErr: true, wantError: ErrBadRequest},
		{name: "missing_type", request: protocol.RequestJson{RoomID: "first"}, reply: found, wantErr: true, wantError: ErrBadRequest},
		{name: "missing_id", request: protocol.RequestJson{Type: "join"}, reply: found, wantErr: true, wantError: ErrMissingRoomID},
		{name: "wrong_case", request: protocol.RequestJson{Type: "JOIN", RoomID: "first"}, reply: found, wantErr: true, wantError: ErrBadRequest},
		{name: "wrong_command", request: protocol.RequestJson{Type: "hello", RoomID: "first"}, reply: found, wantErr: true, wantError: ErrBadRequest},
		{name: "not_first", request: protocol.RequestJson{Type: "join", RoomID: "first"}, reply: found, wantErr: true, notFirst: true},
		{name: "create", request: protocol.RequestJson{Type: "create"}, wantRequest: "CREATE BY USER", wantKind: mgrReqKindCreate, reply: found},
		{name: "create_failed", request: protocol.RequestJson{Type: "create"}, wantRequest: "CREATE BY USER", wantKind: mgrReqKindCreate, reply: BindResult{connID: 7}, wantErr: true, wantError: InternalError, wantInternal: true},
		{name: "create_extra_argument", request: protocol.RequestJson{Type: "create", RoomID: "first"}, reply: found, wantErr: true, wantError: ErrBadRequest},
		{name: "create_wrong_case", request: protocol.RequestJson{Type: "CREATE"}, reply: found, wantErr: true, wantError: ErrBadRequest},
		{name: "join_success_without_room", request: protocol.RequestJson{Type: "join", RoomID: "first"}, wantRequest: "first", wantKind: mgrReqKindJoin, reply: BindResult{connID: 7, ok: true}, wantErr: true, wantInternal: true},
		{name: "create_success_without_room", request: protocol.RequestJson{Type: "create"}, wantRequest: "CREATE BY USER", wantKind: mgrReqKindCreate, reply: BindResult{connID: 7, ok: true}, wantErr: true, wantInternal: true},
		{name: "join_reply_closed", request: protocol.RequestJson{Type: "join", RoomID: "first"}, wantRequest: "first", wantKind: mgrReqKindJoin, closeReply: true, wantErr: true, wantInternal: true},
		{name: "create_reply_closed", request: protocol.RequestJson{Type: "create"}, wantRequest: "CREATE BY USER", wantKind: mgrReqKindCreate, closeReply: true, wantErr: true, wantInternal: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan RoomRequest)
			responderDone := make(chan struct{})
			submitted := 0 // 只由回复方修改，等 responderDone 后再读取。
			// 测试回复方只提供预先指定的结果，独立验证 Join 的请求与返回值。
			go func() {
				defer close(responderDone)
				for request := range requests {
					submitted++
					if tc.wantRequest == "" {
						t.Errorf("invalid input %+v was submitted for binding", tc.request)
					} else if request.kind != tc.wantKind || request.connID != 7 || request.playerID != 1001 || request.request != tc.wantRequest {
						t.Errorf("request kind=%d connID=%d playerID=%d body=%q, want %d, 7, 1001 and %q", request.kind, request.connID, request.playerID, request.request, tc.wantKind, tc.wantRequest)
					}
					if tc.closeReply {
						// 模拟管理方未提供结果就结束回复。
						close(request.reply)
					} else {
						request.reply <- tc.reply
					}
				}
			}()
			t.Cleanup(func() {
				close(requests)
				<-responderDone
				wantSubmitted := 0
				if tc.wantRequest != "" {
					wantSubmitted = 1
				}
				if submitted != wantSubmitted {
					t.Errorf("submitted requests=%d, want %d", submitted, wantSubmitted)
				}
			})
			defer func() {
				if recovered := recover(); recovered != nil {
					t.Errorf("Join panicked for input %+v: %v", tc.request, recovered)
				}
			}()

			first := !tc.notFirst
			got, err := Join(&first, tc.request, 7, 1001, requests)
			if tc.wantError != nil && !errors.Is(err, tc.wantError) {
				t.Errorf("input %+v: error=%v, want errors.Is match for %v", tc.request, err, tc.wantError)
			}
			if tc.wantInternal && (errors.Is(err, ErrRoomNotFound) || errors.Is(err, ErrMissingRoomID) || errors.Is(err, ErrBadRequest)) {
				t.Errorf("input %+v: internal reply failure was classified as a client error: %v", tc.request, err)
			}
			if tc.wantErr {
				if first != !tc.notFirst {
					t.Error("failed binding changed the first-message flag")
				}
				if err == nil {
					t.Errorf("input %+v: expected an error", tc.request)
				}
				if got != nil {
					t.Errorf("input %+v: error result must not contain a raid.Room pointer", tc.request)
				}
				return
			}
			if err != nil {
				t.Fatalf("input %+v: unexpected error: %v", tc.request, err)
			}
			if got != target {
				t.Fatal("successful binding must return the existing target raid.Room")
			}
			if first {
				t.Error("successful binding did not consume the first message")
			}
		})
	}
}

func TestJoinDoesNotModifyRoomState(t *testing.T) {
	for _, requestType := range []string{"join", "create"} {
		t.Run(requestType, func(t *testing.T) {
			room := newFakeRoom("target", 16)
			request := protocol.RequestJson{Type: requestType}
			if requestType == "join" {
				request.RoomID = room.ID()
			}
			requests := make(chan RoomRequest)
			responderDone := make(chan struct{})
			go func() {
				defer close(responderDone)
				if submitted, open := <-requests; open {
					submitted.reply <- BindResult{connID: 58, room: room, ok: true}
				}
			}()
			t.Cleanup(func() {
				close(requests)
				<-responderDone
			})
			first := true
			bound, err := Join(&first, request, 58, 1001, requests)
			if err != nil || bound != room || first {
				t.Fatalf("binding result room=%p first=%t err=%v", bound, first, err)
			}
			// Join 只向管理 G 申请、拿回房间；进房由连接 G 之后调用 room.Join，这里不能碰房间。
			if len(room.calls) != 0 {
				t.Errorf("Join called the room before the connection's own join: %+v", takeCalls(room))
			}
		})
	}
}

func TestRoomMonitorDrainsAndStops(t *testing.T) {
	rooms := NewRoomList()
	requests := make(chan RoomRequest, 2)
	createdReply := make(chan BindResult, 1)
	missingReply := make(chan BindResult, 1)
	requests <- RoomRequest{kind: mgrReqKindCreate, connID: 7, request: "CREATE BY USER", reply: createdReply, playerID: 1001}
	requests <- RoomRequest{kind: mgrReqKindJoin, connID: 8, request: "missing", reply: missingReply, playerID: 1001}
	close(requests)
	finished := make(chan struct{})
	go RoomMonitor(requests, rooms, finished)
	t.Cleanup(func() {
		<-finished
		for _, room := range rooms.rooms {
			room.Close()
		}
		for _, room := range rooms.rooms {
			<-room.Done()
		}
	})

	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("RoomMonitor did not finish buffered requests and shut down")
	}
	// 管理 G 已完成，测试才读取房间表；缓冲回复允许管理 G 先完成。
	if len(rooms.rooms) != 1 {
		t.Fatalf("rooms=%d, want 1", len(rooms.rooms))
	}
	target := rooms.rooms["room_1"]
	if target == nil {
		t.Fatal("room_1 was not created")
	}
	// room 必须是接口类型：若写成 *raid.Room，第二行的 nil 是"有类型的 nil 指针"，
	// 和回复里的 nil 接口比较时不相等（接口里装着类型 *raid.Room），测试会误报。
	for _, expected := range []struct {
		reply  <-chan BindResult
		connID int
		room   raidRoom
		ok     bool
	}{
		{reply: createdReply, connID: 7, room: target, ok: true},
		{reply: missingReply, connID: 8, room: nil, ok: false},
	} {
		select {
		case result := <-expected.reply:
			if result.connID != expected.connID || result.room != expected.room || result.ok != expected.ok {
				t.Errorf("unexpected result: %+v", result)
			}
		default:
			t.Error("RoomMonitor finished without replying to a buffered request")
		}
	}
}

func TestRoomMonitorCreatesDistinctRooms(t *testing.T) {
	rooms := NewRoomList()
	builds := recordRoomBuilds(rooms)
	requests := make(chan RoomRequest, 3)
	firstReply := make(chan BindResult, 1)
	secondReply := make(chan BindResult, 1)
	rejoinReply := make(chan BindResult, 1)
	requests <- RoomRequest{kind: mgrReqKindCreate, connID: 7, request: "CREATE BY USER", reply: firstReply, playerID: 1001}
	requests <- RoomRequest{kind: mgrReqKindCreate, connID: 8, request: "CREATE BY USER", reply: secondReply, playerID: 1002}
	// 创建者用另一条连接凭 room_id 回到自己建的房间。
	requests <- RoomRequest{kind: mgrReqKindJoin, connID: 9, request: "room_1", reply: rejoinReply, playerID: 1001}
	close(requests)
	finished := make(chan struct{})
	go RoomMonitor(requests, rooms, finished)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("manager did not answer creation requests and finish")
	}
	// 管理 G 已完成后才访问房间表；清理所有实际启动的房间 G。
	t.Cleanup(func() {
		for _, room := range rooms.rooms {
			room.Close()
		}
		for id, room := range rooms.rooms {
			select {
			case <-room.Done():
			case <-time.After(2 * time.Second):
				t.Errorf("room %s did not stop", id)
			}
		}
	})
	if len(rooms.rooms) != 2 || rooms.usedNum != 2 {
		t.Errorf("rooms=%d usedNum=%d, want 2 and 2", len(rooms.rooms), rooms.usedNum)
	}
	wantPending := map[string]map[int]struct{}{
		"room_1": {7: {}, 9: {}},
		"room_2": {8: {}},
	}
	if !reflect.DeepEqual(rooms.pendingJoins, wantPending) {
		t.Errorf("pending joins=%v, want %v", rooms.pendingJoins, wantPending)
	}
	for roomID, creatorID := range map[string]int{"room_1": 1001, "room_2": 1002} {
		allowed := rooms.allowedPlayers[roomID]
		if len(allowed) != 1 {
			t.Errorf("room %s permissions=%v, want only creator %d", roomID, allowed, creatorID)
		}
		if _, exists := allowed[creatorID]; !exists {
			t.Errorf("room %s does not allow creator %d", roomID, creatorID)
		}
	}
	for _, expected := range []struct {
		reply  <-chan BindResult
		connID int
		roomID string
	}{
		{reply: firstReply, connID: 7, roomID: "room_1"},
		{reply: secondReply, connID: 8, roomID: "room_2"},
		{reply: rejoinReply, connID: 9, roomID: "room_1"},
	} {
		select {
		case result := <-expected.reply:
			if !result.ok || result.connID != expected.connID || result.room == nil || result.room.ID() != expected.roomID || result.room != rooms.rooms[expected.roomID] {
				t.Errorf("reply=%+v, want conn=%d bound to the registered %s", result, expected.connID, expected.roomID)
			}
		default:
			t.Errorf("missing reply for conn=%d", expected.connID)
		}
	}
	// 每个房间有自己的 inbox 由 raid.New 保证；这里查管理 G 每次都新建房间、都交出自己的回收通道。
	if len(builds) != 2 {
		t.Fatalf("manager built %d rooms, want 2", len(builds))
	}
	for len(builds) > 0 {
		build := <-builds
		if build.cfg.RecycleCh != rooms.recycleCh {
			t.Errorf("room %s RecycleCh=%v, want the manager's recycle channel", build.id, build.cfg.RecycleCh)
		}
	}
	seenRooms := make(map[managedRoom]bool)
	seenDone := make(map[<-chan struct{}]bool)
	for id, room := range rooms.rooms {
		if room == nil {
			t.Errorf("room %s is nil", id)
			continue
		}
		if seenRooms[room] || seenDone[room.Done()] {
			t.Errorf("room %s shares its object or channels with another room", id)
		}
		seenRooms[room] = true
		seenDone[room.Done()] = true
	}
}
