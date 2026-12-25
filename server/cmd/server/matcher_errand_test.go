package main

import (
	"reflect"
	"relicraid/internal/match"
	"relicraid/internal/raid"
	"testing"
	"time"
)

// buildMatchRoom 将匹配器的异步建房请求转交给管理器。
// 测试 G 扮演管理 G：收下建房请求，按需回复；建房函数把回复转换成 match.Result 交回。
func TestBuildMatchRoomRelaysManagerReply(t *testing.T) {
	members := []match.Entry[raidRoom]{{PlayerID: 1001, ConnID: 41}, {PlayerID: 1002, ConnID: 58}}
	room := raid.New("room_11", raid.Config{})
	for _, scenario := range []struct {
		name     string
		reply    BindResult
		wantRoom raidRoom
		wantErr  error
	}{
		{name: "success", reply: BindResult{room: room, ok: true}, wantRoom: room},
		{name: "failure", reply: BindResult{ok: false, err: ErrBadRequest}, wantErr: ErrBadRequest},
		// ok=false 却没带错误：Result 只靠 Err 区分成败，照抄 err 会被当成成功，连接 G 拿着 nil 房间调用 ID() 会 panic。
		{name: "failure_without_error", reply: BindResult{ok: false}, wantErr: InternalError},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			requestCh := make(chan RoomRequest)
			results := make(chan match.Result[raidRoom], 1)
			build := buildMatchRoom(requestCh)
			go func() { results <- build(members) }()

			var request RoomRequest
			select {
			case request = <-requestCh:
			case <-time.After(time.Second):
				t.Fatal("build did not send a request to the manager")
			}
			if request.kind != mgrReqKindCreateForMatch || !reflect.DeepEqual(request.members, members) {
				t.Fatalf("request kind=%d members=%v, want create-for-match with %v", request.kind, request.members, members)
			}
			// 回复通道必须是本次请求专用、容量 1：管理 G 发送后立刻继续，不等任何人接收。
			if request.reply == nil || cap(request.reply) != 1 {
				t.Fatalf("reply channel cap=%d, want a dedicated channel with capacity 1", cap(request.reply))
			}
			select {
			case request.reply <- scenario.reply:
			default:
				t.Fatal("manager would block sending the reply")
			}

			select {
			case got := <-results:
				if got.Room != scenario.wantRoom || got.Err != scenario.wantErr {
					t.Fatalf("result=%+v, want room %v err %v", got, scenario.wantRoom, scenario.wantErr)
				}
			case <-time.After(time.Second):
				t.Fatal("build did not return the manager's reply")
			}
		})
	}
}

// 每次建房使用各自的回复通道：两个并发的建房请求不会拿到对方的回复。
func TestBuildMatchRoomUsesDedicatedReplyPerRequest(t *testing.T) {
	type built struct {
		members []match.Entry[raidRoom]
		result  match.Result[raidRoom]
	}
	requestCh := make(chan RoomRequest, 2)
	results := make(chan built, 2)
	build := buildMatchRoom(requestCh)
	a := []match.Entry[raidRoom]{{PlayerID: 1001, ConnID: 41}, {PlayerID: 1002, ConnID: 58}}
	b := []match.Entry[raidRoom]{{PlayerID: 1003, ConnID: 63}, {PlayerID: 1004, ConnID: 72}}
	for _, members := range [][]match.Entry[raidRoom]{a, b} {
		go func() { results <- built{members, build(members)} }()
	}
	var reqs [2]RoomRequest
	for i := range reqs {
		select {
		case reqs[i] = <-requestCh:
		case <-time.After(time.Second):
			t.Fatal("build did not send a request")
		}
	}
	if reqs[0].reply == reqs[1].reply {
		t.Fatal("two builds share one reply channel")
	}
	// 按与到达相反的顺序回复，结果仍各归各的配对。
	rooms := map[int]raidRoom{}
	for i := 1; i >= 0; i-- {
		room := raid.New("r", raid.Config{})
		rooms[reqs[i].members[0].PlayerID] = room
		reqs[i].reply <- BindResult{room: room, ok: true}
	}
	for i := 0; i < 2; i++ {
		select {
		case got := <-results:
			if got.result.Room != rooms[got.members[0].PlayerID] {
				t.Errorf("pair led by %d received another pair's room", got.members[0].PlayerID)
			}
		case <-time.After(time.Second):
			t.Fatal("build did not return")
		}
	}
}
