package main

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"relicraid/internal/protocol"
	"relicraid/internal/raid"
)

// startBoundConn 起一条已经进房（收到 joined）的连接，房间是只记录调用的假房间。
// calls 容量给大，洪水期间连接 G 不会卡在房间调用上。
func startBoundConn(t *testing.T) (*websocket.Conn, *fakeRoom, <-chan struct{}) {
	t.Helper()
	server, client := newWebSocketTestPair(t)
	room := newFakeRoom("limit", 4096)
	room.autoJoin = true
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
		responseWs(server, 91, &group, make(chan struct{}), requests, 1001, nil)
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
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))

	if err := client.WriteJSON(protocol.RequestJson{Type: "join", Token: "test-token", RoomID: room.ID()}); err != nil {
		t.Fatal(err)
	}
	if call := waitCall(t, room); call.kind != callJoin {
		t.Fatalf("first room call = %s, want join", call.kind)
	}
	var joined protocol.ResponseJson
	if err := client.ReadJSON(&joined); err != nil || joined.Type != "joined" {
		t.Fatalf("joined=%+v err=%v", joined, err)
	}
	return client, room, connectionDone
}

// collectCalls 收房间调用，直到 quiet 这么久没有新调用。
func collectCalls(room *fakeRoom, quiet time.Duration) []roomCall {
	var got []roomCall
	for {
		select {
		case call := <-room.calls:
			got = append(got, call)
		case <-time.After(quiet):
			return got
		}
	}
}

// 一口气发 150 条 move，最后一条是 (0,0) 停下，之后不再发任何消息。
// move 桶 N=80：房间收到的远少于 150 条（合并了）；最后收到的必须是 (0,0)——
// 它被存下后没有新消息来带它，只能靠存货计时器发出。
func TestResponseWsRateLimitMergesMoveFloodAndFlushesLast(t *testing.T) {
	client, room, _ := startBoundConn(t)
	for i := 0; i < 149; i++ {
		if err := client.WriteJSON(protocol.RequestJson{Type: "move", X: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.WriteJSON(protocol.RequestJson{Type: "move"}); err != nil {
		t.Fatal(err)
	}

	calls := collectCalls(room, 300*time.Millisecond)
	if len(calls) == 0 {
		t.Fatal("房间一条 move 都没收到")
	}
	for _, c := range calls {
		if c.kind != callMove {
			t.Fatalf("房间收到 %s，期望只有 move", c.kind)
		}
	}
	if len(calls) > 100 {
		t.Fatalf("150 条 move 房间收到 %d 条，期望约 80（move 桶 N=80），限流没接上？", len(calls))
	}
	if len(calls) < 80 {
		t.Fatalf("150 条 move 房间只收到 %d 条，期望至少 80（满桶的突发应全部放行）", len(calls))
	}
	if last := calls[len(calls)-1]; last.x != 0 || last.y != 0 {
		t.Fatalf("最后收到的 move = (%v,%v)，期望 (0,0)：存下的停下没有被计时器发出", last.x, last.y)
	}

	// 第二轮：桶只补回了十几个，再来 50 条，最后一条 (0,1)。上一轮的计时器已经响过，
	// 这次的存货要靠新开的计时器发出——响过的计时器要清掉，下次才会重新开。
	for i := 0; i < 49; i++ {
		if err := client.WriteJSON(protocol.RequestJson{Type: "move", X: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.WriteJSON(protocol.RequestJson{Type: "move", Y: 1}); err != nil {
		t.Fatal(err)
	}
	calls = collectCalls(room, 300*time.Millisecond)
	if len(calls) == 0 || len(calls) >= 50 {
		t.Fatalf("第二轮 50 条 move 房间收到 %d 条，期望少于 50 条（桶没补满）", len(calls))
	}
	if last := calls[len(calls)-1]; last.x != 0 || last.y != 1 {
		t.Fatalf("第二轮最后收到的 move = (%v,%v)，期望 (0,1)：第二次存下的没有被发出（计时器响过后没有重新开？）", last.x, last.y)
	}
}

// 积压的 move 之后紧跟一次攻击：攻击照常进房间（事件桶独立），
// 而且它前面那条 move 必须是最后发的 move(99,0)——存货排在攻击前面。
func TestResponseWsRateLimitEventCarriesPendingMoveFirst(t *testing.T) {
	client, room, _ := startBoundConn(t)
	for i := 0; i < 100; i++ {
		if err := client.WriteJSON(protocol.RequestJson{Type: "move", X: float64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.WriteJSON(protocol.RequestJson{Type: "attack"}); err != nil {
		t.Fatal(err)
	}

	calls := collectCalls(room, 300*time.Millisecond)
	actAt := -1
	for i, c := range calls {
		if c.kind == callAct {
			actAt = i
		}
	}
	if actAt < 0 {
		t.Fatalf("攻击没有进房间（共收到 %d 次调用）：事件不该被积压的 move 挤掉", len(calls))
	}
	if calls[actAt].act != raid.ActAttack {
		t.Fatalf("房间收到的动作 = %v，期望 attack", calls[actAt].act)
	}
	if actAt == 0 || calls[actAt-1].kind != callMove || calls[actAt-1].x != 99 {
		t.Fatalf("攻击前一次调用 = %+v，期望 move(99,0)：存货要排在攻击前面", calls[max(actAt-1, 0)])
	}
	for _, c := range calls[actAt+1:] {
		if c.kind == callMove {
			t.Fatalf("攻击之后还收到 move(%v,%v)：存货已被攻击带走，不该再发", c.x, c.y)
		}
	}
}

// 攻击洪水：违规桶扣空后连接被踢，关闭码 4006，连接 G 退出。
// 客户端洪水期间不读（恶意客户端不会回应关闭帧）：连接 G 必须写完关闭帧就自己退出，
// 不能等客户端回关闭帧、也不能继续转发后面的消息。退出以后客户端再读，缓冲里应有 4006。
func TestResponseWsRateLimitKicksFlood(t *testing.T) {
	client, room, connectionDone := startBoundConn(t)
	go func() {
		for i := 0; i < 2000; i++ {
			if client.WriteJSON(protocol.RequestJson{Type: "attack"}) != nil {
				return // 服务器已经关了连接
			}
		}
	}()

	select {
	case <-connectionDone:
	case <-time.After(2 * time.Second):
		t.Fatal("违规桶扣空后连接 G 没有退出：写完 4006 关闭帧后要 return")
	}

	var closeErr *websocket.CloseError
	for {
		_, data, err := client.ReadMessage()
		if err == nil {
			continue // 假房间不推消息；读到的只可能是 ping 之类，跳过
		}
		if !errors.As(err, &closeErr) {
			t.Fatalf("读到 data=%q err=%v，期望关闭帧 4006", data, err)
		}
		break
	}
	if closeErr.Code != 4006 {
		t.Fatalf("关闭码 = %d text=%q，期望 4006", closeErr.Code, closeErr.Text)
	}
	if closeErr.Text == "" || len(closeErr.Text) > 123 {
		t.Errorf("关闭原因 = %q，期望简短非空", closeErr.Text)
	}
	acts := 0
	for _, c := range takeCalls(room) {
		if c.kind == callAct {
			acts++
		}
	}
	if acts > 40 {
		t.Fatalf("洪水中房间收到 %d 次攻击，期望约 20（事件桶 N=20）", acts)
	}
}
