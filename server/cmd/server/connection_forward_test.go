package main

import (
	"encoding/json"
	"relicraid/internal/protocol"
	"relicraid/internal/raid"
	"sync"
	"testing"
	"time"
)

// 连接 G 把四种动作原样转给房间，不自行判断阶段；房间推回的 wrong_phase 写给客户端，连接保持。
func TestResponseWsForwardsActionsAndRelaysWrongPhase(t *testing.T) {
	server, client := newWebSocketTestPair(t)
	room := raid.New("room_1", raid.Config{Roster: []int{1001}})
	rooms := NewRoomList()
	rooms.rooms[room.ID()] = room
	rooms.allowedPlayers[room.ID()] = map[int]struct{}{1001: {}}
	requestch := make(chan RoomRequest)
	managerDone := make(chan struct{})
	go room.Run()
	go RoomMonitor(requestch, rooms, managerDone)
	connectionDone := make(chan struct{})
	stop := make(chan struct{})
	go func() {
		defer close(connectionDone)
		var wg sync.WaitGroup
		wg.Add(1)
		responseWs(server, 71, &wg, stop, requestch, 1001, nil)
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
		<-managerDone
		room.Close()
		<-room.Done()
	})

	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := client.WriteJSON(protocol.RequestJson{Type: "join", RoomID: "room_1", Token: "test-token"}); err != nil {
		t.Fatal(err)
	}
	var joined protocol.ResponseJson
	if err := client.ReadJSON(&joined); err != nil || joined.Type != "joined" {
		t.Fatalf("joined=%+v err=%v", joined, err)
	}
	// 房间在 waiting：attack 不被接受。连接 G 不应自己拦下或断开，而是转给房间，再把房间的回复写出来。
	if err := client.WriteJSON(protocol.RequestJson{Type: "attack"}); err != nil {
		t.Fatal(err)
	}
	var reply protocol.ResponseJson
	if err := readNonPresence(client, &reply); err != nil {
		t.Fatalf("read wrong_phase: %v", err)
	}
	if reply.Type != "error" || reply.Code != "wrong_phase" {
		t.Fatalf("reply=%+v, want error wrong_phase", reply)
	}
	// 连接仍然可用：text 照常广播回来。
	if err := client.WriteJSON(protocol.RequestJson{Type: "text", Data: "still here"}); err != nil {
		t.Fatal(err)
	}
	var echo protocol.ResponseJson
	if err := client.ReadJSON(&echo); err != nil || echo.Type != "text" || echo.Data != "still here" {
		t.Fatalf("echo=%+v err=%v, want the text broadcast after wrong_phase", echo, err)
	}
}

// 连接 G 把 move 原样转给房间（带上摇杆的 x、y），不自己判断阶段。
func TestResponseWsForwardsMove(t *testing.T) {
	var req protocol.RequestJson
	if err := json.Unmarshal([]byte(`{"type":"move","x":0.6,"y":-0.8}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.Type != "move" || req.X != 0.6 || req.Y != -0.8 {
		t.Fatalf("decoded %+v, want move with x 0.6, y -0.8", req)
	}
	room := newFakeRoom("room_1", 1)
	timer := newStoppedTimer()
	_, quit := handlingText(false, req, false, nil, 41, 1001, room, timer)
	if quit {
		t.Fatal("move ended the connection")
	}
	assertRoomCall(t, 0, <-room.calls, roomCall{kind: callMove, connID: 41, playerID: 1001, x: 0.6, y: -0.8})
}

// 连接 G 把 roll 原样转给房间，不自己判断阶段。
func TestHandlingTextForwardsRoll(t *testing.T) {
	var req protocol.RequestJson
	if err := json.Unmarshal([]byte(`{"type":"roll"}`), &req); err != nil {
		t.Fatal(err)
	}
	room := newFakeRoom("room_1", 1)
	_, quit := handlingText(false, req, false, nil, 41, 1001, room, newStoppedTimer())
	if quit {
		t.Fatal("roll ended the connection")
	}
	assertRoomCall(t, 0, <-room.calls, roomCall{kind: callAct, connID: 41, playerID: 1001, act: raid.ActRoll})
}

// 连接 G 把 retry 原样转给房间，不自己判断阶段。
func TestHandlingTextForwardsRetry(t *testing.T) {
	var req protocol.RequestJson
	if err := json.Unmarshal([]byte(`{"type":"retry"}`), &req); err != nil {
		t.Fatal(err)
	}
	room := newFakeRoom("room_1", 1)
	_, quit := handlingText(false, req, false, nil, 41, 1001, room, newStoppedTimer())
	if quit {
		t.Fatal("retry ended the connection")
	}
	assertRoomCall(t, 0, <-room.calls, roomCall{kind: callAct, connID: 41, playerID: 1001, act: raid.ActRetry})
}
