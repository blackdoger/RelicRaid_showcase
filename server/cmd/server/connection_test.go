package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"relicraid/internal/protocol"
	"relicraid/internal/raid"
)

// newAutoJoinRoom 是只记录调用的假房间，每次 Join 立刻回复空的 JoinResult（快照全为零值）。
func newAutoJoinRoom(id string) *fakeRoom {
	room := newFakeRoom(id, 16)
	room.autoJoin = true
	return room
}

func TestResponseWsWaitsForRoomConfirmation(t *testing.T) {
	for _, stopWhileWaiting := range []bool{false, true} {
		name := "reply_after_confirmation"
		if stopWhileWaiting {
			name = "stop_while_waiting_preserves_read_text"
		}
		t.Run(name, func(t *testing.T) {
			const join = `{"type":"join","token":"test-token","room_id":"r"}`
			const body = `{"type":"text","data":"already read"}`
			accepted := make(chan *shutdownReadGateConn, 1)
			server, client := newWebSocketTestPair(t, func(listener net.Listener) net.Listener {
				return &shutdownReadGateListener{Listener: listener, accepted: accepted}
			})
			gate := <-accepted
			if stopWhileWaiting {
				gate.armed = true
				gate.before = 6 + len(join)
				gate.hold = 6 + len(body)
			}
			// 真房间先不 Run：Join 转进它的 inbox 后没人处理，连接 G 就停在等确认上。
			inner := raid.New("r", raid.Config{})
			room := newRecordingRoom(inner)
			rooms := NewRoomList()
			rooms.rooms[room.ID()] = room
			rooms.allowedPlayers[room.ID()] = map[int]struct{}{1001: {}}
			requests := make(chan RoomRequest)
			managerDone := make(chan struct{})
			go RoomMonitor(requests, rooms, managerDone)
			var group sync.WaitGroup
			group.Add(1)
			stop := make(chan struct{})
			connectionDone := make(chan struct{})
			go func() {
				defer close(connectionDone)
				responseWs(server, 81, &group, stop, requests, 1001, nil)
			}()
			var startOnce, finishOnce sync.Once
			startRoom := func() {
				startOnce.Do(func() { go inner.Run() })
			}
			finishRoom := func() {
				finishOnce.Do(func() { inner.Close() })
				select {
				case <-inner.Done():
				case <-time.After(2 * time.Second):
					t.Fatal("room did not finish")
				}
			}
			t.Cleanup(func() {
				startRoom()
				client.Close()
				server.Close()
				select {
				case <-connectionDone:
				case <-time.After(3 * time.Second):
					t.Error("connection did not finish after room confirmation")
					return
				}
				close(requests)
				<-managerDone
				if pending := rooms.pendingJoins[room.ID()]; len(pending) != 0 {
					t.Errorf("pending joins remained after room confirmation and connection exit: %v", pending)
				}
				finishRoom()
			})
			if err := client.WriteMessage(websocket.TextMessage, []byte(join)); err != nil {
				t.Fatal(err)
			}
			assertRoomCall(t, 0, waitCall(t, room), roomCall{kind: callJoin, playerID: 1001, connID: 81})
			type readResult struct {
				reply protocol.ResponseJson
				err   error
			}
			readDone := make(chan readResult, 1)
			go func() {
				var reply protocol.ResponseJson
				err := client.ReadJSON(&reply)
				readDone <- readResult{reply: reply, err: err}
			}()
			select {
			case result := <-readDone:
				t.Fatalf("reply arrived before room confirmation: %+v", result)
			case <-time.After(75 * time.Millisecond):
			}
			if stopWhileWaiting {
				if err := client.WriteMessage(websocket.TextMessage, []byte(body)); err != nil {
					t.Fatal(err)
				}
				select {
				case <-gate.staged:
				case <-time.After(2 * time.Second):
					t.Fatal("body was not read before shutdown")
				}
				close(stop)
				select {
				case <-gate.closed:
				case <-time.After(2 * time.Second):
					t.Fatal("stop did not close network while waiting for confirmation")
				}
				result := <-readDone
				var networkError net.Error
				if result.err == nil || (errors.As(result.err, &networkError) && networkError.Timeout()) {
					t.Fatalf("expected close without joined reply: %+v", result)
				}
				select {
				case <-connectionDone:
					t.Fatal("connection returned before pending room confirmation")
				default:
				}
				startRoom()
			} else {
				startRoom()
				result := <-readDone
				if result.err != nil || !reflect.DeepEqual(withoutPresence(result.reply), protocol.ResponseJson{Type: "joined", RoomID: "r", PlayerID: 1001, State: &protocol.PlayerSnapShot{Phase: "waiting", HP: freshHP}}) {
					t.Fatalf("reply after confirmation: %+v", result)
				}
				if err := client.WriteMessage(websocket.TextMessage, []byte(body)); err != nil {
					t.Fatal(err)
				}
				if err := client.WriteJSON(protocol.RequestJson{Type: "unknown"}); err != nil {
					t.Fatal(err)
				}
				// 正文会广播回发送者自己。这条 text 回显和 bad_request 由两个 G 产生：
				// 回显是房间 G 推进 send 队列、再由连接 G 写出；bad_request 是连接 G 直接写出。谁先到达没有保证，
				// 所以先跳过回显再看 bad_request，不要求先后。只能是回显或 bad_request，不能出现第二次 joined。
				var reply protocol.ResponseJson
				for {
					if err := readNonPresence(client, &reply); err != nil {
						t.Fatalf("reading reply after body: %v", err)
					}
					if reply.Type != "text" {
						break
					}
				}
				if !reflect.DeepEqual(reply, protocol.ResponseJson{Type: "error", Code: "bad_request"}) {
					t.Fatalf("reply after body=%+v, want bad_request without repeated joined", reply)
				}
			}
			select {
			case <-connectionDone:
			case <-time.After(2 * time.Second):
				t.Fatal("connection failed to finish")
			}
			group.Wait()
			finishRoom()
			// 两种情况下，等确认期间读到的那条正文都要交给房间，最后 Disconnect。房间收到后怎么登记、注销由 raid 的测试管。
			assertCalls(t, takeCalls(room), []roomCall{
				{kind: callText, data: "already read", connID: 81, playerID: 1001},
				{kind: callDisconnect, connID: 81, playerID: 1001},
			})
			gate.writeMu.Lock()
			writesAfterClose := gate.writesAfterClose
			gate.writeMu.Unlock()
			if writesAfterClose != 0 {
				t.Errorf("wrote %d times after closing the network", writesAfterClose)
			}
		})
	}
}

func TestResponseWsRejectedRoomJoin(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		err      error
		code     string
		stopping bool
	}{
		{name: "full", err: raid.ErrRoomFull, code: "room_full"},
		{name: "wrapped_full", err: fmt.Errorf("join: %w", raid.ErrRoomFull), code: "room_full"},
		{name: "unexpected_error", err: errors.New("unexpected rejection"), code: "internal_error"},
		{name: "stop_before_rejection", err: raid.ErrRoomFull, stopping: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			accepted := make(chan *shutdownReadGateConn, 1)
			server, client := newWebSocketTestPair(t, func(listener net.Listener) net.Listener {
				return &shutdownReadGateListener{Listener: listener, accepted: accepted}
			})
			gate := <-accepted
			// 容量 0：每次调用都要等测试读走，测试可以决定房间什么时候、怎么回复。
			room := newFakeRoom("r", 0)
			requests := make(chan RoomRequest)
			stop := make(chan struct{})
			connectionDone := make(chan struct{})
			var group sync.WaitGroup
			group.Add(1)
			go func() {
				defer close(connectionDone)
				responseWs(server, 81, &group, stop, requests, 1001, nil)
			}()
			t.Cleanup(func() {
				client.Close()
				server.Close()
				deadline := time.NewTimer(2 * time.Second)
				defer deadline.Stop()
				for {
					select {
					case call := <-room.calls:
						if call.joined != nil {
							call.joined <- raid.JoinResult{Err: raid.ErrRoomFull}
						}
					case request := <-requests:
						if request.reply != nil {
							request.reply <- BindResult{connID: 81, err: InternalError}
						}
					case <-connectionDone:
						return
					case <-deadline.C:
						t.Error("rejected connection failed to stop")
						return
					}
				}
			})
			if err := client.WriteJSON(protocol.RequestJson{Type: "join", RoomID: room.ID(), Token: "test-token"}); err != nil {
				t.Fatal(err)
			}
			// 认证通过后连接 G 先发 Login（不带回复通道），再发进房审批。测试 G 扮演管理 G，跳过 Login。
			for approved := false; !approved; {
				select {
				case request := <-requests:
					if request.kind == mgrReqKindLogin {
						continue
					}
					request.reply <- BindResult{connID: 81, room: room, ok: true}
					approved = true
				case <-time.After(2 * time.Second):
					t.Fatal("missing manager approval request")
				}
			}
			join := waitCall(t, room)
			if scenario.stopping {
				close(stop)
				select {
				case <-gate.closed:
				case <-time.After(2 * time.Second):
					join.joined <- raid.JoinResult{Err: scenario.err}
					t.Fatal("connection did not enter stopping before rejection")
				}
			}
			join.joined <- raid.JoinResult{Err: scenario.err}
			if !scenario.stopping {
				client.SetReadDeadline(time.Now().Add(2 * time.Second))
				var reply protocol.ResponseJson
				if err := client.ReadJSON(&reply); err != nil || !reflect.DeepEqual(reply, protocol.ResponseJson{Type: "error", Code: scenario.code}) {
					t.Errorf("rejection reply=%+v err=%v, want code=%s without snapshot", reply, err, scenario.code)
				}
			}
			var events []string
			deadline := time.NewTimer(2 * time.Second)
			defer deadline.Stop()
			for {
				select {
				case call := <-room.calls:
					events = append(events, fmt.Sprintf("room:%s", call.kind))
					if call.connID != 81 || call.playerID != 1001 {
						t.Error("disconnect contains wrong identity")
					}
				case request := <-requests:
					events = append(events, fmt.Sprintf("manager:%d", request.kind))
					if request.connID != 81 || (request.kind == mgrReqKindPendingEnd && request.request != room.ID()) {
						t.Error("completion contains wrong room or connection")
					}
				case <-connectionDone:
					// Disconnect → PendingEnd → Logout：Logout 的 defer 注册得早，所以最后执行。
					if !reflect.DeepEqual(events, []string{"room:disconnect", "manager:4", "manager:7"}) {
						t.Errorf("cleanup order=%v, want [room:disconnect manager:4 manager:7]", events)
					}
					gate.writeMu.Lock()
					writesAfterClose := gate.writesAfterClose
					gate.writeMu.Unlock()
					if writesAfterClose != 0 {
						t.Errorf("wrote %d times after closing network", writesAfterClose)
					}
					return
				case <-deadline.C:
					t.Fatal("connection did not finish rejection cleanup")
				}
			}
		})
	}
}

// 保留期内重连恢复进度、过期后从头开始，由房间判断（raid 的 TestRoomJoinStateRetention）。
// 这里测连接 G 一侧：房间回什么快照，joined 里就原样带什么；之后的正文照常交给房间、写出房间的广播。
func TestResponseWsSnapshotRecovery(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		snapshot protocol.PlayerSnapShot // 房间对这次进房给出的快照
	}{
		{name: "first_join", snapshot: protocol.PlayerSnapShot{Phase: "waiting", HP: freshHP}},
		{name: "retained_progress", snapshot: protocol.PlayerSnapShot{Handled: 7, Phase: "waiting", HP: freshHP}},
		{name: "expired_progress", snapshot: protocol.PlayerSnapShot{Phase: "waiting", HP: freshHP}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			server, client := newWebSocketTestPair(t)
			room := newFakeRoom("snapshot", 16)
			rooms := NewRoomList()
			rooms.rooms[room.ID()] = room
			rooms.allowedPlayers[room.ID()] = map[int]struct{}{1001: {}}
			requests := make(chan RoomRequest)
			managerDone := make(chan struct{})
			go RoomMonitor(requests, rooms, managerDone)
			var group sync.WaitGroup
			group.Add(1)
			connectionDone := make(chan struct{})
			go func() {
				defer close(connectionDone)
				responseWs(server, 58, &group, make(chan struct{}), requests, 1001, nil)
			}()
			// 断言提前失败时也要回复确认，否则连接 G 停在等待 joined 的循环里，清理无法结束。
			var join roomCall
			confirmed := false
			t.Cleanup(func() {
				if !confirmed && join.joined != nil {
					join.joined <- raid.JoinResult{Err: InternalError}
				}
				client.Close()
				server.Close()
				select {
				case <-connectionDone:
				case <-time.After(2 * time.Second):
					t.Error("connection failed to exit during cleanup")
					return
				}
				close(requests)
				select {
				case <-managerDone:
				case <-time.After(2 * time.Second):
					t.Error("manager failed to stop")
				}
			})
			if err := client.WriteJSON(protocol.RequestJson{Type: "join", Token: "test-token", RoomID: room.ID()}); err != nil {
				t.Fatal(err)
			}
			join = waitCall(t, room)
			assertRoomCall(t, 0, join, roomCall{kind: callJoin, connID: 58, playerID: 1001})
			join.joined <- raid.JoinResult{SnapShot: scenario.snapshot}
			confirmed = true
			var joined protocol.ResponseJson
			want := protocol.ResponseJson{Type: "joined", RoomID: room.ID(), PlayerID: 1001, State: &scenario.snapshot}
			if err := client.ReadJSON(&joined); err != nil || !reflect.DeepEqual(joined, want) {
				t.Fatalf("joined=%+v state=%+v err=%v, want %+v", joined, joined.State, err, want.State)
			}
			if err := client.WriteJSON(protocol.RequestJson{Type: "text", Data: "after snapshot"}); err != nil {
				t.Fatal(err)
			}
			assertRoomCall(t, 1, waitCall(t, room), roomCall{kind: callText, data: "after snapshot", connID: 58, playerID: 1001})
			// 测试 G 扮演房间广播正文。先等广播送到，再发非法请求：否则连接 G 可能先写错误并退出，广播留在队列里。
			echo := protocol.ResponseJson{Type: "text", RoomID: room.ID(), PlayerID: 1001, Data: "after snapshot"}
			join.send <- echo
			var got protocol.ResponseJson
			if err := client.ReadJSON(&got); err != nil || !reflect.DeepEqual(got, echo) {
				t.Fatalf("text echo=%+v err=%v", got, err)
			}
			if err := client.WriteJSON(protocol.RequestJson{Type: "unknown"}); err != nil {
				t.Fatal(err)
			}
			var failure protocol.ResponseJson
			if err := client.ReadJSON(&failure); err != nil || !reflect.DeepEqual(failure, protocol.ResponseJson{Type: "error", Code: "bad_request"}) {
				t.Fatalf("error reply=%+v err=%v", failure, err)
			}
			select {
			case <-connectionDone:
			case <-time.After(2 * time.Second):
				t.Fatal("connection did not exit after invalid request")
			}
			group.Wait()
			assertCalls(t, takeCalls(room), []roomCall{{kind: callDisconnect, connID: 58, playerID: 1001}})
		})
	}
}

func TestResponseWsReplacement(t *testing.T) {
	for _, scenario := range []string{"after_confirmation", "waiting_for_confirmation", "stopped_while_waiting"} {
		t.Run(scenario, func(t *testing.T) {
			oldServer, oldClient := newWebSocketTestPair(t)
			newServer, newClient := newWebSocketTestPair(t)
			for _, server := range []*websocket.Conn{oldServer, newServer} {
				if err := server.SetReadDeadline(time.Time{}); err != nil {
					t.Fatal(err)
				}
			}
			// Join 由测试转给真房间：旧连接的 joined 换成测试自己的通道，截下房间的确认，测试决定何时交给旧连接。
			inner := raid.New("replacement", raid.Config{})
			room := newRecordingRoom(inner)
			room.manualJoin = true
			rooms := NewRoomList()
			rooms.rooms[room.ID()] = room
			rooms.allowedPlayers[room.ID()] = map[int]struct{}{1001: {}}
			requests := make(chan RoomRequest)
			managerDone := make(chan struct{})
			go RoomMonitor(requests, rooms, managerDone)
			var group sync.WaitGroup
			group.Add(2)
			oldStop := make(chan struct{})
			newStop := make(chan struct{})
			oldDone := make(chan struct{})
			newDone := make(chan struct{})

			go func() {
				defer close(oldDone)
				responseWs(oldServer, 41, &group, oldStop, requests, 1001, nil)
			}()
			connections := []chan struct{}{oldDone}
			var originalConfirmation chan<- raid.JoinResult
			var originalResult raid.JoinResult
			var startOnce, finishOnce, confirmOnce sync.Once
			startRoom := func() {
				startOnce.Do(func() { go inner.Run() })
			}
			releaseConfirmation := func() {
				if originalConfirmation != nil {
					confirmOnce.Do(func() { originalConfirmation <- originalResult })
				}
			}
			finishRoom := func() {
				finishOnce.Do(func() { inner.Close() })
				select {
				case <-inner.Done():
				case <-time.After(2 * time.Second):
					t.Fatal("room failed to stop after connection cleanup")
				}
			}
			t.Cleanup(func() {
				startRoom()
				releaseConfirmation()
				oldClient.Close()
				newClient.Close()
				oldServer.Close()
				newServer.Close()
				for _, done := range connections {
					select {
					case <-done:
					case <-time.After(2 * time.Second):
						t.Error("connection failed to exit during cleanup")
						return
					}
				}
				close(requests)
				select {
				case <-managerDone:
					if pending := rooms.pendingJoins[room.ID()]; len(pending) != 0 {
						t.Errorf("pending joins remained after replacement and connection cleanup: %v", pending)
					}
				case <-time.After(2 * time.Second):
					t.Error("manager failed to stop")
				}
				finishRoom()
			})
			join := protocol.RequestJson{Type: "join", Token: "test-token", RoomID: room.ID()}
			if err := oldClient.WriteJSON(join); err != nil {
				t.Fatal(err)
			}
			roomConfirmation := make(chan raid.JoinResult, 1)
			oldJoin := waitCall(t, room)
			assertRoomCall(t, 0, oldJoin, roomCall{kind: callJoin, playerID: 1001, connID: 41})
			originalConfirmation = oldJoin.joined
			inner.Join(oldJoin.connID, oldJoin.playerID, roomConfirmation, oldJoin.kicked, oldJoin.send)
			startRoom()
			select {
			case originalResult = <-roomConfirmation:
				if originalResult.Err != nil {
					t.Fatalf("replacement join failed: %v", originalResult.Err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("room did not apply the old join")
			}
			readJoined := func(client *websocket.Conn) {
				t.Helper()
				var reply protocol.ResponseJson
				if err := client.ReadJSON(&reply); err != nil || !reflect.DeepEqual(withoutPresence(reply), protocol.ResponseJson{Type: "joined", RoomID: room.ID(), PlayerID: 1001, State: &protocol.PlayerSnapShot{Phase: "waiting", HP: freshHP}}) {
					t.Fatalf("joined reply=%+v err=%v", reply, err)
				}
			}
			readClosed := func(client *websocket.Conn) {
				t.Helper()
				var reply protocol.ResponseJson
				err := readNonPresence(client, &reply)
				var networkError net.Error
				if err == nil || (errors.As(err, &networkError) && networkError.Timeout()) {
					t.Fatalf("expected network closure, got reply=%+v err=%v", reply, err)
				}
			}
			if scenario == "after_confirmation" {
				releaseConfirmation()
				readJoined(oldClient)
			}
			if scenario == "stopped_while_waiting" {
				close(oldStop)
				readClosed(oldClient)
				select {
				case <-oldDone:
					t.Fatal("stop returned before confirmation or replacement")
				default:
				}
			}
			connections = append(connections, newDone)
			go func() {
				defer close(newDone)
				responseWs(newServer, 58, &group, newStop, requests, 1001, nil)
			}()
			if err := newClient.WriteJSON(join); err != nil {
				t.Fatal(err)
			}
			// 新连接登录时管理 G 会顶掉旧连接：旧连接已确认进房的话（after_confirmation），它的 Disconnect 可能先于新连接的 Join 到达。
			var beforeNewJoin []roomCall
			newJoin := waitCall(t, room)
			for newJoin.kind != callJoin {
				beforeNewJoin = append(beforeNewJoin, newJoin)
				newJoin = waitCall(t, room)
			}
			assertRoomCall(t, 1, newJoin, roomCall{kind: callJoin, playerID: 1001, connID: 58})
			inner.Join(newJoin.connID, newJoin.playerID, newJoin.joined, newJoin.kicked, newJoin.send)
			readJoined(newClient)
			select {
			case <-oldDone:
			case <-time.After(2 * time.Second):
				t.Fatal("replaced connection did not exit promptly")
			}
			if scenario != "stopped_while_waiting" {
				readClosed(oldClient)
			}
			if err := newClient.WriteJSON(protocol.RequestJson{Type: "text", Data: "new connection remains active"}); err != nil {
				t.Fatal(err)
			}
			// 只有接替后的新连接收到自己正文的广播；旧连接已退出，不在 connSend 中。先等广播，原因同上。
			var echo protocol.ResponseJson
			if err := newClient.ReadJSON(&echo); err != nil || !reflect.DeepEqual(echo, protocol.ResponseJson{Type: "text", RoomID: room.ID(), PlayerID: 1001, Data: "new connection remains active"}) {
				t.Fatalf("new connection echo=%+v err=%v", echo, err)
			}
			if err := newClient.WriteJSON(protocol.RequestJson{Type: "unknown"}); err != nil {
				t.Fatal(err)
			}
			var reply protocol.ResponseJson
			if err := newClient.ReadJSON(&reply); err != nil || !reflect.DeepEqual(reply, protocol.ResponseJson{Type: "error", Code: "bad_request"}) {
				t.Fatalf("new connection reply=%+v err=%v", reply, err)
			}
			select {
			case <-newDone:
			case <-time.After(2 * time.Second):
				t.Fatal("new connection did not finish")
			}
			group.Wait()
			finishRoom()
			// 被接替的旧连接退出时也 Disconnect（房间按 connID 认出它已不是当前连接，忽略）；正文只来自新连接。
			// 测试先等旧连接退出、再让新连接发正文，所以三种情况下除新 Join 外的调用顺序都一样。
			assertCalls(t, append(beforeNewJoin, takeCalls(room)...), []roomCall{
				{kind: callDisconnect, connID: 41, playerID: 1001},
				{kind: callText, data: "new connection remains active", connID: 58, playerID: 1001},
				{kind: callDisconnect, connID: 58, playerID: 1001},
			})
		})
	}
}

func TestResponseWsJoinLifecycle(t *testing.T) {
	server, client := newWebSocketTestPair(t)
	room := newAutoJoinRoom("room_1")
	rooms := NewRoomList()
	rooms.rooms[room.ID()] = room
	rooms.allowedPlayers[room.ID()] = map[int]struct{}{1001: {}}
	requestch := make(chan RoomRequest)
	managerDone := make(chan struct{})
	go RoomMonitor(requestch, rooms, managerDone)

	const connID = 71
	var wg sync.WaitGroup
	wg.Add(1)
	stop := make(chan struct{})
	connectionDone := make(chan struct{})
	go func() {
		defer close(connectionDone)
		responseWs(server, connID, &wg, stop, requestch, 1001, nil)
	}()
	t.Cleanup(func() {
		client.Close()
		server.Close()
		select {
		case <-connectionDone:
		case <-time.After(3 * time.Second):
			t.Error("responseWs did not exit after connection close")
			return
		}
		// 连接 G 结束后，才可以关闭它可能投递的管理请求通道。
		close(requestch)
		select {
		case <-managerDone:
		case <-time.After(3 * time.Second):
			t.Error("room manager did not exit")
		}
	})
	if err := client.WriteMessage(websocket.TextMessage, []byte(`{"type":"join","token":"test-token","room_id":"room_1"}`)); err != nil {
		t.Fatal(err)
	}
	typ, data, err := client.ReadMessage()
	if err != nil {
		t.Fatalf("read joined reply: %v", err)
	}
	if typ != websocket.TextMessage {
		t.Fatalf("joined reply type=%d, want TextMessage", typ)
	}
	var reply protocol.ResponseJson
	if err := json.Unmarshal(data, &reply); err != nil {
		t.Fatal(err)
	}
	if want := (protocol.ResponseJson{Type: "joined", RoomID: "room_1", PlayerID: 1001, State: &protocol.PlayerSnapShot{}}); !reflect.DeepEqual(reply, want) {
		t.Fatalf("joined reply=%+v, want %+v", reply, want)
	}
	client.Close()
	select {
	case <-connectionDone:
	case <-time.After(3 * time.Second):
		t.Fatal("responseWs kept running after the client disconnected")
	}
	// 连接 G 返回后检查完整的接入/断开调用序列。
	want := []roomCall{{kind: callJoin, connID: connID, playerID: 1001}, {kind: callDisconnect, connID: connID, playerID: 1001}}
	assertCalls(t, takeCalls(room), want)
}

func TestResponseWsInitialRequests(t *testing.T) {
	cases := []struct {
		name    string
		typ     int
		message string
		want    protocol.ResponseJson
	}{
		{name: "create", typ: websocket.TextMessage, message: `{"type":"create"}`, want: protocol.ResponseJson{Type: "joined", RoomID: "room_2", PlayerID: 1001, State: &protocol.PlayerSnapShot{Phase: "waiting", HP: freshHP}}},
		{name: "forged_identity", typ: websocket.TextMessage, message: `{"type":"create","token":"other-token","player_id":1002}`, want: protocol.ResponseJson{Type: "joined", RoomID: "room_2", PlayerID: 1001, State: &protocol.PlayerSnapShot{Phase: "waiting", HP: freshHP}}},
		{name: "forbidden_room", typ: websocket.TextMessage, message: `{"type":"join","token":"other-token","room_id":"room_1","player_id":1001}`, want: protocol.ResponseJson{Type: "error", Code: "room_forbidden"}},
		{name: "missing_room", typ: websocket.TextMessage, message: `{"type":"join","token":"test-token","room_id":"missing"}`, want: protocol.ResponseJson{Type: "error", Code: "room_not_found"}},
		{name: "missing_room_id", typ: websocket.TextMessage, message: `{"type":"join","token":"test-token"}`, want: protocol.ResponseJson{Type: "error", Code: "missing_room_id"}},
		{name: "create_with_room_id", typ: websocket.TextMessage, message: `{"type":"create","token":"test-token","room_id":"room_1"}`, want: protocol.ResponseJson{Type: "error", Code: "bad_request"}},
		{name: "text_before_binding", typ: websocket.TextMessage, message: `{"type":"text","data":"hello","token":"test-token"}`, want: protocol.ResponseJson{Type: "error", Code: "bad_request"}},
		{name: "invalid_json", typ: websocket.TextMessage, message: `{"type":`, want: protocol.ResponseJson{Type: "error", Code: "bad_request"}},
		{name: "binary_json", typ: websocket.BinaryMessage, message: `{"type":"create","token":"test-token"}`, want: protocol.ResponseJson{Type: "error", Code: "bad_request"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, client := newWebSocketTestPair(t)
			known := newFakeRoom("room_1", 16)
			rooms := NewRoomList()
			rooms.rooms[known.ID()] = known
			rooms.allowedPlayers[known.ID()] = map[int]struct{}{1001: {}}
			rooms.usedNum = 1
			requestch := make(chan RoomRequest)
			managerDone := make(chan struct{})
			go RoomMonitor(requestch, rooms, managerDone)
			var wg sync.WaitGroup
			wg.Add(1)
			stop := make(chan struct{})
			connectionDone := make(chan struct{})
			playerID := 1001
			if tc.name == "forbidden_room" {
				playerID = 1002
			}
			go func() {
				defer close(connectionDone)
				responseWs(server, 72, &wg, stop, requestch, playerID, nil)
			}()
			t.Cleanup(func() {
				client.Close()
				server.Close()
				select {
				case <-connectionDone:
				case <-time.After(3 * time.Second):
					t.Error("responseWs did not exit")
					return
				}
				close(requestch)
				select {
				case <-managerDone:
				case <-time.After(3 * time.Second):
					t.Error("manager did not exit")
					return
				}
				// 管理 G 已结束才读房间表；排空动态房间后才检查它的状态。
				for _, room := range rooms.rooms {
					room.Close()
				}
				for _, room := range rooms.rooms {
					// 新建的真房间断开后怎么注销连接，由 raid 的 TestRoomConnectionSet 管；这里只等它退出。
					select {
					case <-room.Done():
					case <-time.After(3 * time.Second):
						t.Errorf("room %s did not finish", room.ID())
					}
				}
				wantRooms := 1
				if tc.want.Type == "joined" {
					wantRooms = 2
					if rooms.rooms[tc.want.RoomID] == nil {
						t.Errorf("joined reply named missing room %s", tc.want.RoomID)
					}
				}
				if len(rooms.rooms) != wantRooms {
					t.Errorf("room count=%d, want %d", len(rooms.rooms), wantRooms)
				}
				if len(known.calls) != 0 {
					t.Errorf("unrelated room received calls %+v", takeCalls(known))
				}
			})
			if err := client.WriteMessage(tc.typ, []byte(tc.message)); err != nil {
				t.Fatal(err)
			}
			typ, data, err := client.ReadMessage()
			if err != nil {
				t.Fatalf("read reply: %v", err)
			}
			var reply protocol.ResponseJson
			if err := json.Unmarshal(data, &reply); err != nil {
				t.Fatal(err)
			}
			if typ != websocket.TextMessage || !reflect.DeepEqual(withoutPresence(reply), tc.want) {
				t.Fatalf("reply type=%d payload=%+v, want TextMessage and %+v", typ, reply, tc.want)
			}
			if tc.want.Type == "error" {
				if _, data, err := client.ReadMessage(); err == nil {
					t.Fatalf("extra message after rejected request: %q", data)
				} else {
					var networkError net.Error
					if errors.As(err, &networkError) && networkError.Timeout() {
						t.Fatal("connection remained open after rejection")
					}
				}
			} else {
				client.Close()
			}
			select {
			case <-connectionDone:
			case <-time.After(3 * time.Second):
				t.Fatal("connection did not finish after reply and close")
			}
		})
	}
}

func TestResponseWsBoundRequests(t *testing.T) {
	cases := []struct {
		name      string
		requests  []string
		wantTexts []string
		wantCode  string
	}{
		{
			name: "text_pong_text_then_unknown_type",
			requests: []string{
				`{"type":"text","data":"first","room_id":"room_2","conn_id":999}`,
				`{"type":"pong"}`,
				`{"type":"text","data":"second","room_id":"missing"}`,
				`{"type":"unknown"}`,
			},
			wantTexts: []string{"first", "second"},
			wantCode:  "bad_request",
		},
		{
			name: "body_cannot_replace_authenticated_player",
			requests: []string{
				`{"type":"text","data":"forged player","player_id":1002}`,
				`{"type":"text","data":"other credential","token":"other-token","player_id":1002}`,
				`{"type":"unknown"}`,
			},
			wantTexts: []string{"forged player", "other credential"},
			wantCode:  "bad_request",
		},
		{name: "empty_text", requests: []string{`{"type":"text","data":""}`}, wantCode: "bad_request"},
		{name: "repeat_join", requests: []string{`{"type":"join","token":"test-token","room_id":"room_2"}`}, wantCode: "already_bound"},
		{name: "repeat_create", requests: []string{`{"type":"create","token":"test-token"}`}, wantCode: "already_bound"},
		{name: "unknown_type", requests: []string{`{"type":"dance","data":"hello"}`}, wantCode: "bad_request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, client := newWebSocketTestPair(t)
			bound := newAutoJoinRoom("room_1")
			other := newFakeRoom("room_2", 16)
			rooms := NewRoomList()
			rooms.rooms[bound.ID()] = bound
			rooms.allowedPlayers[bound.ID()] = map[int]struct{}{1001: {}}
			rooms.rooms[other.ID()] = other
			rooms.usedNum = 2
			requestch := make(chan RoomRequest)
			managerDone := make(chan struct{})
			go RoomMonitor(requestch, rooms, managerDone)

			const connID = 73
			var wg sync.WaitGroup
			wg.Add(1)
			stop := make(chan struct{})
			connectionDone := make(chan struct{})
			go func() {
				defer close(connectionDone)
				responseWs(server, connID, &wg, stop, requestch, 1001, nil)
			}()
			t.Cleanup(func() {
				client.Close()
				server.Close()
				select {
				case <-connectionDone:
				case <-time.After(3 * time.Second):
					t.Error("responseWs did not exit")
					return
				}
				close(requestch)
				select {
				case <-managerDone:
				case <-time.After(3 * time.Second):
					t.Error("manager did not exit")
					return
				}
				// 管理 G 已退出，才检查房间表和编号有没有被重复请求改变。
				if len(rooms.rooms) != 2 || rooms.usedNum != 2 {
					t.Errorf("room count=%d usedNum=%d, want 2 and 2", len(rooms.rooms), rooms.usedNum)
				}
				if len(other.calls) != 0 {
					t.Errorf("unrelated room received calls %+v", takeCalls(other))
				}
				// 若回归错误意外创建了动态房间，也让它退出。
				for _, room := range rooms.rooms {
					room.Close()
				}
				for _, room := range rooms.rooms {
					select {
					case <-room.Done():
					case <-time.After(3 * time.Second):
						t.Errorf("room %s did not exit", room.ID())
					}
				}
			})

			readReply := func(want protocol.ResponseJson) {
				t.Helper()
				typ, data, err := client.ReadMessage()
				if err != nil {
					t.Fatalf("read reply: %v", err)
				}
				var got protocol.ResponseJson
				if err := json.Unmarshal(data, &got); err != nil {
					t.Fatal(err)
				}
				if typ != websocket.TextMessage || !reflect.DeepEqual(got, want) {
					t.Fatalf("reply type=%d payload=%+v, want TextMessage and %+v", typ, got, want)
				}
				if want.Type == "error" {
					var fields map[string]json.RawMessage
					if err := json.Unmarshal(data, &fields); err != nil {
						t.Fatal(err)
					}
					if _, present := fields["room_id"]; present {
						t.Fatalf("error reply must omit room_id: %s", data)
					}
				}
			}
			if err := client.WriteMessage(websocket.TextMessage, []byte(`{"type":"join","token":"test-token","room_id":"room_1"}`)); err != nil {
				t.Fatal(err)
			}
			readReply(protocol.ResponseJson{Type: "joined", RoomID: "room_1", PlayerID: 1001, State: &protocol.PlayerSnapShot{}})
			for _, request := range tc.requests {
				if err := client.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
					t.Fatal(err)
				}
			}
			// 最后一条非法请求提供处理完成的观察点，之前的正文和 PONG 不应生成回复。
			readReply(protocol.ResponseJson{Type: "error", Code: tc.wantCode})
			if _, data, err := client.ReadMessage(); err == nil {
				t.Fatalf("extra reply after rejection: %s", data)
			} else {
				var netErr net.Error
				if errors.As(err, &netErr) && netErr.Timeout() {
					t.Fatalf("connection stayed open after rejection: %v", err)
				}
			}
			select {
			case <-connectionDone:
			case <-time.After(3 * time.Second):
				t.Fatal("responseWs did not finish after rejection")
			}
			want := []roomCall{{kind: callJoin, connID: connID, playerID: 1001}}
			for _, body := range tc.wantTexts {
				want = append(want, roomCall{kind: callText, data: body, connID: connID, playerID: 1001})
			}
			want = append(want, roomCall{kind: callDisconnect, connID: connID, playerID: 1001})
			assertCalls(t, takeCalls(bound), want)
		})
	}
}

func TestResponseWsHeartbeat(t *testing.T) {
	cases := []struct {
		name       string
		unbound    bool
		normalText bool
		probeReply string
		latePong   bool
		wantTexts  []string
	}{
		{name: "unbound_timeout", unbound: true},
		{name: "probe_timeout"},
		{name: "pong_recovers", probeReply: `{"type":"pong"}`},
		{name: "text_recovers", probeReply: `{"type":"text","data":"probe activity"}`, wantTexts: []string{"probe activity"}},
		{name: "late_pong_does_not_renew", probeReply: `{"type":"text","data":"probe activity"}`, latePong: true, wantTexts: []string{"probe activity"}},
		{name: "normal_text_renews", normalText: true, wantTexts: []string{"normal activity"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server, client := newWebSocketTestPair(t)
			// 原辅助函数的 3 秒读期限只适合即时收发测试；心跳由业务 timer 决定。
			if err := server.SetReadDeadline(time.Time{}); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(40 * time.Second)
			if err := client.SetReadDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			if err := client.SetWriteDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			room := newAutoJoinRoom("room_1")
			rooms := NewRoomList()
			rooms.rooms[room.ID()] = room
			rooms.allowedPlayers[room.ID()] = map[int]struct{}{1001: {}}
			rooms.usedNum = 1
			requestch := make(chan RoomRequest)
			managerDone := make(chan struct{})
			go RoomMonitor(requestch, rooms, managerDone)
			var wg sync.WaitGroup
			wg.Add(1)
			stop := make(chan struct{})
			connectionDone := make(chan struct{})
			const connID = 74
			started := time.Now()
			go func() {
				defer close(connectionDone)
				responseWs(server, connID, &wg, stop, requestch, 1001, nil)
			}()
			t.Cleanup(func() {
				client.Close()
				server.Close()
				select {
				case <-connectionDone:
				case <-time.After(3 * time.Second):
					t.Error("responseWs did not exit")
					return
				}
				close(requestch)
				select {
				case <-managerDone:
				case <-time.After(3 * time.Second):
					t.Error("manager did not exit")
				}
			})
			writeRequest := func(request string) {
				t.Helper()
				if err := client.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
					t.Fatal(err)
				}
			}
			readReply := func(want protocol.ResponseJson) {
				t.Helper()
				typ, data, err := client.ReadMessage()
				if err != nil {
					t.Fatalf("read %s: %v", want.Type, err)
				}
				var reply protocol.ResponseJson
				if err := json.Unmarshal(data, &reply); err != nil {
					t.Fatal(err)
				}
				if typ != websocket.TextMessage || reply.Type != want.Type || reply.Code != want.Code {
					t.Fatalf("reply type=%d payload=%+v, want TextMessage and %+v", typ, reply, want)
				}
				if reply.RoomID != want.RoomID {
					// 字段差异也报告失败，但继续观察其余计时行为。
					t.Errorf("%s reply room_id=%q, want %q: %s", want.Type, reply.RoomID, want.RoomID, data)
				}
				if !reflect.DeepEqual(reply.State, want.State) {
					t.Errorf("%s reply state=%+v, want %+v", want.Type, reply.State, want.State)
				}
			}
			checkElapsed := func(label string, start time.Time, want time.Duration) {
				t.Helper()
				elapsed := time.Since(start)
				if elapsed < want-time.Second || elapsed > want+2*time.Second {
					t.Errorf("%s after %s, want approximately %s", label, elapsed, want)
				}
				t.Logf("%s after %s", label, elapsed.Round(time.Millisecond))
			}
			readClosed := func() {
				t.Helper()
				if _, data, err := client.ReadMessage(); err == nil {
					t.Fatalf("expected connection close, received %q", data)
				} else {
					var netErr net.Error
					if errors.As(err, &netErr) && netErr.Timeout() {
						t.Fatalf("test read deadline expired before server closed connection: %v", err)
					}
				}
			}

			if tc.unbound {
				readClosed()
				checkElapsed("unbound close", started, 10*time.Second)
			} else {
				writeRequest(`{"type":"join","token":"test-token","room_id":"room_1"}`)
				readReply(protocol.ResponseJson{Type: "joined", RoomID: "room_1", PlayerID: 1001, State: &protocol.PlayerSnapShot{}})
				lastActivity := time.Now()
				if tc.normalText {
					// 空闲期中途发正文，下一次 PING 应从这条正文重新计时。
					time.Sleep(6 * time.Second)
					lastActivity = time.Now()
					writeRequest(`{"type":"text","data":"normal activity"}`)
				}
				readReply(protocol.ResponseJson{Type: "ping"})
				checkElapsed("idle PING", lastActivity, 10*time.Second)
				probeStarted := time.Now()
				if !tc.normalText {
					if tc.probeReply == "" {
						readReply(protocol.ResponseJson{Type: "error", Code: "heartbeat timeout"})
						checkElapsed("probe timeout", probeStarted, 15*time.Second)
						readClosed()
					} else {
						activitySent := time.Now()
						writeRequest(tc.probeReply)
						if tc.latePong {
							// 正文已结束探测；4 秒后才到达的 PONG 不得再次续期。
							time.Sleep(4 * time.Second)
							writeRequest(`{"type":"pong"}`)
						}
						readReply(protocol.ResponseJson{Type: "ping"})
						checkElapsed("next PING after activity", activitySent, 10*time.Second)
					}
				}
				client.Close()
			}
			select {
			case <-connectionDone:
			case <-time.After(3 * time.Second):
				t.Fatal("responseWs did not finish")
			}
			var want []roomCall
			if !tc.unbound {
				want = append(want, roomCall{kind: callJoin, connID: connID, playerID: 1001})
				for _, body := range tc.wantTexts {
					want = append(want, roomCall{kind: callText, data: body, connID: connID, playerID: 1001})
				}
				want = append(want, roomCall{kind: callDisconnect, connID: connID, playerID: 1001})
			}
			assertCalls(t, takeCalls(room), want)
		})
	}
}

// 仅用于停服测试：在完整帧的字节已读到内存后，等待 Close 再交还给 WS 解码器。
type shutdownReadGateConn struct {
	net.Conn
	armed            bool
	before           int
	hold             int
	staged           chan struct{}
	closed           chan struct{}
	closeOnce        sync.Once
	writeMu          sync.Mutex
	writesAfterClose int
}

func (c *shutdownReadGateConn) Read(p []byte) (int, error) {
	if !c.armed {
		return c.Conn.Read(p)
	}
	if c.before > 0 {
		n, err := io.ReadFull(c.Conn, p[:min(len(p), c.before)])
		c.before -= n
		return n, err
	}
	if c.hold > 0 {
		n, err := io.ReadFull(c.Conn, p[:min(len(p), c.hold)])
		c.hold -= n
		if c.hold == 0 && err == nil {
			close(c.staged)
			<-c.closed
		}
		return n, err
	}
	return c.Conn.Read(p)
}

func (c *shutdownReadGateConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	select {
	case <-c.closed:
		c.writesAfterClose++
	default:
	}
	c.writeMu.Unlock()
	return c.Conn.Write(p)
}

func (c *shutdownReadGateConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(func() { close(c.closed) })
	return err
}

type shutdownReadGateListener struct {
	net.Listener
	accepted chan *shutdownReadGateConn
}

func (l *shutdownReadGateListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	wrapped := &shutdownReadGateConn{
		Conn: conn, staged: make(chan struct{}), closed: make(chan struct{}),
	}
	l.accepted <- wrapped
	return wrapped, nil
}

func TestResponseWsShutdown(t *testing.T) {
	const join = `{"type":"join","token":"test-token","room_id":"r"}`
	cases := []struct {
		name       string
		bind       bool
		probe      bool
		staged     []string
		stagedBind bool
		wantTexts  []string
	}{
		{name: "unbound_idle"},
		{name: "read_forbidden_join", staged: []string{`{"type":"join","token":"other-token","room_id":"r"}`}},
		{name: "read_join_without_token", stagedBind: true, staged: []string{`{"type":"join","room_id":"r"}`}},
		{name: "read_create_with_ignored_token", staged: []string{`{"type":"create","token":"invalid"}`}},
		{name: "bound_idle", bind: true},
		{name: "probing", bind: true, probe: true},
		{name: "read_text", bind: true, staged: []string{`{"type":"text","data":"a"}`}, wantTexts: []string{"a"}},
		{name: "read_join_and_text", staged: []string{join, `{"type":"text","data":"b"}`}, stagedBind: true, wantTexts: []string{"b"}},
		{name: "read_invalid_json", bind: true, staged: []string{`{"type":`}},
		{name: "read_empty_text", bind: true, staged: []string{`{"type":"text","data":""}`}},
		{name: "read_repeat_join", bind: true, staged: []string{join}},
		{name: "read_unknown_type", bind: true, staged: []string{`{"type":"other"}`}},
		{name: "read_invalid_initial_join", staged: []string{`{"type":"join","token":"test-token"}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			accepted := make(chan *shutdownReadGateConn, 1)
			server, client := newWebSocketTestPair(t, func(listener net.Listener) net.Listener {
				return &shutdownReadGateListener{Listener: listener, accepted: accepted}
			})
			gate := <-accepted
			// 本组每条 JSON 都不超过辅助客户端的 64 字节写缓冲，形成一个短掩码帧。
			// 6 字节是该短客户端帧的 2 字节头与 4 字节掩码，不在测试中实现 WS 解码。
			for _, request := range tc.staged {
				if len(request) > 64 {
					t.Fatal("staged test request must fit in one short client frame")
				}
				gate.hold += 6 + len(request)
			}
			gate.armed = len(tc.staged) > 0
			if gate.armed && tc.bind {
				gate.before = 6 + len(join)
			}
			if err := server.SetReadDeadline(time.Time{}); err != nil {
				t.Fatal(err)
			}
			if err := client.SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := client.SetWriteDeadline(time.Now().Add(15 * time.Second)); err != nil {
				t.Fatal(err)
			}
			room := newAutoJoinRoom("r")
			rooms := NewRoomList()
			rooms.rooms[room.ID()] = room
			rooms.allowedPlayers[room.ID()] = map[int]struct{}{1001: {}}
			requestch := make(chan RoomRequest)
			managerDone := make(chan struct{})
			go RoomMonitor(requestch, rooms, managerDone)
			const connID = 75
			var wg sync.WaitGroup
			wg.Add(1)
			stop := make(chan struct{})
			connectionDone := make(chan struct{})
			playerID := 1001
			if tc.name == "read_forbidden_join" {
				playerID = 1002
			}
			go func() {
				defer close(connectionDone)
				responseWs(server, connID, &wg, stop, requestch, playerID, nil)
			}()
			groupDone := make(chan struct{})
			go func() {
				wg.Wait()
				close(groupDone)
			}()
			t.Cleanup(func() {
				client.Close()
				server.Close()
				select {
				case <-connectionDone:
				case <-time.After(3 * time.Second):
					t.Error("responseWs did not exit")
					return
				}
				close(requestch)
				select {
				case <-managerDone:
				case <-time.After(3 * time.Second):
					t.Error("manager did not exit")
				}
			})
			writeRequest := func(request string) {
				t.Helper()
				if err := client.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
					t.Fatal(err)
				}
			}
			readReply := func(want protocol.ResponseJson) {
				t.Helper()
				typ, data, err := client.ReadMessage()
				if err != nil {
					t.Fatal(err)
				}
				var reply protocol.ResponseJson
				if err := json.Unmarshal(data, &reply); err != nil {
					t.Fatal(err)
				}
				if typ != websocket.TextMessage || !reflect.DeepEqual(reply, want) {
					t.Fatalf("reply type=%d payload=%+v, want TextMessage and %+v", typ, reply, want)
				}
			}
			if tc.bind {
				writeRequest(join)
				readReply(protocol.ResponseJson{Type: "joined", RoomID: "r", PlayerID: 1001, State: &protocol.PlayerSnapShot{}})
			}
			if tc.probe {
				readReply(protocol.ResponseJson{Type: "ping"})
			}
			for _, request := range tc.staged {
				writeRequest(request)
			}
			if gate.armed {
				select {
				case <-gate.staged:
				case <-time.After(3 * time.Second):
					t.Fatal("complete WS frame bytes were not staged before stop")
				}
			}
			stoppedAt := time.Now()
			close(stop)
			select {
			case <-connectionDone:
			case <-time.After(2 * time.Second):
				t.Fatal("stop did not promptly end responseWs")
			}
			select {
			case <-groupDone:
			case <-time.After(time.Second):
				t.Fatal("connection WaitGroup did not finish")
			}
			t.Logf("connection and WaitGroup finished %s after stop", time.Since(stoppedAt).Round(time.Millisecond))
			if _, data, err := client.ReadMessage(); err == nil {
				t.Fatalf("unexpected reply after stop: %q", data)
			} else {
				var netErr net.Error
				if errors.As(err, &netErr) && netErr.Timeout() {
					t.Fatalf("client timed out instead of observing server close: %v", err)
				}
			}
			gate.writeMu.Lock()
			writes := gate.writesAfterClose
			gate.writeMu.Unlock()
			if writes != 0 {
				t.Errorf("server attempted %d writes after closing the connection", writes)
			}
			var want []roomCall
			if tc.bind || tc.stagedBind {
				want = append(want, roomCall{kind: callJoin, connID: connID, playerID: 1001})
				for _, body := range tc.wantTexts {
					want = append(want, roomCall{kind: callText, data: body, connID: connID, playerID: 1001})
				}
				want = append(want, roomCall{kind: callDisconnect, connID: connID, playerID: 1001})
			}
			assertCalls(t, takeCalls(room), want)
		})
	}
}

// 连接 G 创建容量 32 的下行队列随接入消息交给房间，并把房间放进队列的消息写到网络。
// 测试 G 扮演房间：在确认 joined 之前就往队列里放一条推送，客户端仍必须先收到 joined。
func TestResponseWsDeliversRoomPushes(t *testing.T) {
	server, client := newWebSocketTestPair(t)
	room := newFakeRoom("push", 16)
	rooms := NewRoomList()
	rooms.rooms[room.ID()] = room
	rooms.allowedPlayers[room.ID()] = map[int]struct{}{1001: {}}
	requests := make(chan RoomRequest)
	managerDone := make(chan struct{})
	go RoomMonitor(requests, rooms, managerDone)
	var group sync.WaitGroup
	group.Add(1)
	connectionDone := make(chan struct{})
	go func() {
		defer close(connectionDone)
		responseWs(server, 58, &group, make(chan struct{}), requests, 1001, nil)
	}()
	t.Cleanup(func() {
		client.Close()
		server.Close()
		select {
		case <-connectionDone:
		case <-time.After(2 * time.Second):
			t.Error("connection failed to exit during cleanup")
			return
		}
		close(requests)
		<-managerDone
	})
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))

	if err := client.WriteJSON(protocol.RequestJson{Type: "join", Token: "test-token", RoomID: room.ID()}); err != nil {
		t.Fatal(err)
	}
	join := waitCall(t, room)
	// 断言提前失败时也要回复确认，否则连接 G 停在等待 joined 的循环里，清理无法结束。
	confirmed := false
	defer func() {
		if !confirmed && join.joined != nil {
			join.joined <- raid.JoinResult{Err: InternalError}
		}
	}()
	if join.kind != callJoin || join.send == nil {
		t.Fatalf("join call kind=%s send=%v, want a join carrying a send queue", join.kind, join.send)
	}
	if cap(join.send) != 32 {
		t.Fatalf("send queue capacity=%d, want 32", cap(join.send))
	}

	early := protocol.ResponseJson{Type: "text", RoomID: room.ID(), Code: "early"}
	join.send <- early
	join.joined <- raid.JoinResult{SnapShot: protocol.PlayerSnapShot{Handled: 3}}
	confirmed = true

	var first, second protocol.ResponseJson
	if err := client.ReadJSON(&first); err != nil || first.Type != "joined" {
		t.Fatalf("first frame=%+v err=%v, want joined before any room push", first, err)
	}
	if err := client.ReadJSON(&second); err != nil || !reflect.DeepEqual(second, early) {
		t.Fatalf("second frame=%+v err=%v, want the queued push %+v", second, err, early)
	}

	late := protocol.ResponseJson{Type: "text", RoomID: room.ID(), Code: "late"}
	join.send <- late
	var third protocol.ResponseJson
	if err := client.ReadJSON(&third); err != nil || !reflect.DeepEqual(third, late) {
		t.Fatalf("third frame=%+v err=%v, want %+v", third, err, late)
	}
}

// 房间踢出连接时，连接 G 退出前尽力发送带关闭码的 Close 帧，
// 让客户端区分"被接替"（4001，不应自动重连）与"太慢"（4002，退避后重连）。
// 测试 G 扮演房间，直接向接入消息里的 kicked 发送原因。
func TestResponseWsKickSendsCloseFrame(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		reason     raid.KickReason
		beforeJoin bool // 在确认 joined 之前就被踢
		wantCode   int
	}{
		{name: "replaced_after_join", reason: raid.KickReplaced, wantCode: 4001},
		{name: "too_slow_after_join", reason: raid.KickTooSlow, wantCode: 4002},
		{name: "replaced_while_waiting_join", reason: raid.KickReplaced, beforeJoin: true, wantCode: 4001},
		{name: "left_after_claim", reason: raid.KickLeft, wantCode: websocket.CloseNormalClosure},
		{name: "run_over", reason: raid.KickRunOver, wantCode: 4004},
		{name: "logged_in_elsewhere", reason: raid.KickLoggedInElsewhere, wantCode: 4005},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			server, client := newWebSocketTestPair(t)
			room := newFakeRoom("kick", 16)
			rooms := NewRoomList()
			rooms.rooms[room.ID()] = room
			rooms.allowedPlayers[room.ID()] = map[int]struct{}{1001: {}}
			requests := make(chan RoomRequest)
			managerDone := make(chan struct{})
			go RoomMonitor(requests, rooms, managerDone)
			var group sync.WaitGroup
			group.Add(1)
			connectionDone := make(chan struct{})
			go func() {
				defer close(connectionDone)
				responseWs(server, 58, &group, make(chan struct{}), requests, 1001, nil)
			}()
			t.Cleanup(func() {
				client.Close()
				server.Close()
				select {
				case <-connectionDone:
				case <-time.After(2 * time.Second):
					t.Error("connection failed to exit during cleanup")
					return
				}
				close(requests)
				<-managerDone
			})
			_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))

			if err := client.WriteJSON(protocol.RequestJson{Type: "join", Token: "test-token", RoomID: room.ID()}); err != nil {
				t.Fatal(err)
			}
			join := waitCall(t, room)
			if join.kicked == nil || cap(join.kicked) != 1 {
				t.Fatalf("join must carry a kick channel with capacity 1, got cap=%d", cap(join.kicked))
			}
			if !scenario.beforeJoin {
				join.joined <- raid.JoinResult{}
				var joined protocol.ResponseJson
				if err := client.ReadJSON(&joined); err != nil || joined.Type != "joined" {
					t.Fatalf("joined=%+v err=%v", joined, err)
				}
			}

			join.kicked <- scenario.reason

			_, data, err := client.ReadMessage()
			var closeErr *websocket.CloseError
			if !errors.As(err, &closeErr) {
				t.Fatalf("after kick: data=%q err=%v, want a Close frame", data, err)
			}
			// 客户端只按关闭码决定是否重连；原因文字给人和日志看，只要求非空、不超过控制帧上限。
			if closeErr.Code != scenario.wantCode {
				t.Errorf("close frame code=%d text=%q, want code %d", closeErr.Code, closeErr.Text, scenario.wantCode)
			}
			if closeErr.Text == "" || len(closeErr.Text) > 123 {
				t.Errorf("close frame text=%q, want a short non-empty reason", closeErr.Text)
			}
			select {
			case <-connectionDone:
			case <-time.After(2 * time.Second):
				t.Fatal("connection did not exit after being kicked")
			}
			group.Wait()
		})
	}
}
