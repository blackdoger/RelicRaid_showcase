package main

import (
	"sync"
	"testing"
	"time"

	"relicraid/internal/match"
	"relicraid/internal/protocol"
)

// 端到端：真实的匹配 G、管理 G、房间 G 与两条 responseWs。两名玩家各发一次 match，
// 应被配进同一房间并各收到 joined；一方发 text，双方都收到广播。
// 收尾按 main 的停服顺序：连接 G 全退 → matcher.Close() → <-matcher.Done() → close(requestCh) → <-managerDone，
// 最后检查 pendingJoins 被两条连接的 PendingEnd 清空。
func TestMatchEndToEnd(t *testing.T) {

	rooms := NewRoomList()
	requestCh := make(chan RoomRequest)
	managerDone := make(chan struct{})
	stop := make(chan struct{})
	go RoomMonitor(requestCh, rooms, managerDone)
	matcher := match.New(buildMatchRoom(requestCh), rooms.occupied)
	go matcher.Run()

	var wg sync.WaitGroup
	serverA, clientA := newWebSocketTestPair(t)
	serverB, clientB := newWebSocketTestPair(t)
	wg.Add(2)
	go responseWs(serverA, 41, &wg, stop, requestCh, 1001, matcher)
	go responseWs(serverB, 58, &wg, stop, requestCh, 1002, matcher)

	var roomID string
	t.Cleanup(func() {
		clientA.Close()
		clientB.Close()
		connsDone := make(chan struct{})
		go func() { wg.Wait(); close(connsDone) }()
		waitDone(t, connsDone, "connection goroutines did not exit")
		matcher.Close()
		waitDone(t, matcher.Done(), "matcher did not stop")
		close(requestCh)
		waitDone(t, managerDone, "manager did not stop")
		if roomID != "" && len(rooms.pendingJoins[roomID]) != 0 {
			t.Errorf("pendingJoins[%s]=%v, want empty after both connections ended", roomID, rooms.pendingJoins[roomID])
		}
		for _, room := range rooms.rooms {
			room.Close()
			waitDone(t, room.Done(), "room did not stop")
		}
	})

	for _, c := range []struct {
		name   string
		client interface{ WriteJSON(any) error }
		token  string
	}{{"A", clientA, "token-a"}, {"B", clientB, "token-b"}} {
		if err := c.client.WriteJSON(protocol.RequestJson{Type: "match", Token: c.token}); err != nil {
			t.Fatalf("client %s write match: %v", c.name, err)
		}
	}

	read := func(name string, want string) protocol.ResponseJson {
		t.Helper()
		client := clientA
		if name == "B" {
			client = clientB
		}
		client.SetReadDeadline(time.Now().Add(2 * time.Second))
		var resp protocol.ResponseJson
		if err := readNonPresence(client, &resp); err != nil {
			t.Fatalf("client %s waiting for %s: %v", name, want, err)
		}
		if resp.Type != want {
			t.Fatalf("client %s got %+v, want type %s", name, resp, want)
		}
		return resp
	}

	joinedA := read("A", "joined")
	joinedB := read("B", "joined")
	if joinedA.RoomID == "" || joinedA.RoomID != joinedB.RoomID {
		t.Fatalf("matched into rooms %q and %q, want the same non-empty room", joinedA.RoomID, joinedB.RoomID)
	}
	roomID = joinedA.RoomID

	if err := clientA.WriteJSON(protocol.RequestJson{Type: "text", Data: "hello"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"A", "B"} {
		msg := read(name, "text")
		if msg.PlayerID != 1001 || msg.Data != "hello" || msg.RoomID != roomID {
			t.Errorf("client %s broadcast=%+v, want player 1001 saying hello in %s", name, msg, roomID)
		}
	}
}
