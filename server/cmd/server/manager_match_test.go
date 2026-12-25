package main

import (
	"reflect"
	"relicraid/internal/match"
	"testing"
	"time"
)

// 按名单建房。管理 G 处理完所有请求后才检查房间表，避免与管理 G 并发访问。
func TestRoomMonitorCreatesRoomForMatch(t *testing.T) {
	rooms := NewRoomList()
	builds := recordRoomBuilds(rooms)
	requests := make(chan RoomRequest, 4)
	matchReply := make(chan BindResult, 1)
	emptyReply := make(chan BindResult, 1)
	nilReply := make(chan BindResult, 1)
	members := leasedPair(t, rooms, 1001, 1002)
	requests <- RoomRequest{kind: mgrReqKindCreateForMatch, members: members, reply: matchReply}
	requests <- RoomRequest{kind: mgrReqKindCreateForMatch, members: []match.Entry[raidRoom]{}, reply: emptyReply}
	requests <- RoomRequest{kind: mgrReqKindCreateForMatch, reply: nilReply}
	close(requests)
	finished := make(chan struct{})
	go RoomMonitor(requests, rooms, finished)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("manager did not finish; an empty-member request may have been answered twice and blocked")
	}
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

	result := <-matchReply
	if !result.ok || result.err != nil || result.room == nil {
		t.Fatalf("match room result=%+v, want success with a room", result)
	}
	roomID := result.room.ID()
	if rooms.rooms[roomID] != result.room {
		t.Fatalf("room %s not registered in the room table", roomID)
	}
	if build := <-builds; build.cfg.RecycleCh == nil {
		t.Error("match room must be a dynamic room (RecycleCh set) so it is reclaimed after use")
	}
	wantAllowed := map[int]struct{}{1001: {}, 1002: {}}
	if !reflect.DeepEqual(rooms.allowedPlayers[roomID], wantAllowed) {
		t.Errorf("allowed players=%v, want both members %v", rooms.allowedPlayers[roomID], wantAllowed)
	}
	// 两名成员都已拿到房间指针、尚未被房间登记：pending 必须同时包含两条连接，房间才不会在他们到达前被回收。
	wantPending := map[int]struct{}{41: {}, 58: {}}
	if !reflect.DeepEqual(rooms.pendingJoins[roomID], wantPending) {
		t.Errorf("pending joins=%v, want both member connections %v", rooms.pendingJoins[roomID], wantPending)
	}

	for name, ch := range map[string]chan BindResult{"empty": emptyReply, "nil": nilReply} {
		select {
		case r := <-ch:
			if r.ok || r.err == nil || r.room != nil {
				t.Errorf("%s member list result=%+v, want an error without a room", name, r)
			}
		default:
			t.Errorf("%s member list received no reply", name)
		}
	}
	if len(rooms.rooms) != 1 || rooms.usedNum != 1 {
		t.Errorf("rooms=%d usedNum=%d, want exactly one room created", len(rooms.rooms), rooms.usedNum)
	}
}

// 名单成员到达前，空房间的回收候选必须被 pending 拦下；一人完成接入后仍有另一人在途，同样不能回收。
func TestRoomMonitorKeepsMatchRoomUntilMembersArrive(t *testing.T) {
	rooms := NewRoomList()
	builds := recordRoomBuilds(rooms)
	requests := make(chan RoomRequest)
	finished := make(chan struct{})
	go RoomMonitor(requests, rooms, finished)
	reply := make(chan BindResult, 1)
	requests <- RoomRequest{kind: mgrReqKindCreateForMatch, members: leasedPair(t, rooms, 1001, 1002), reply: reply}
	result := <-reply
	if !result.ok {
		t.Fatalf("create for match failed: %+v", result)
	}
	// 回复里的房间是 raidRoom 接口，没有 Done/Close；从建房记录里拿到真房间。
	room := (<-builds).room
	// 房间每秒提交一次候选；等两次，确认它在 pending 非空期间一直存活。
	time.Sleep(2200 * time.Millisecond)
	requests <- RoomRequest{kind: mgrReqKindPendingEnd, request: room.ID(), connID: 58} // 后登记的一人先到；先登记的 41 仍在途
	time.Sleep(2200 * time.Millisecond)
	select {
	case <-room.Done():
		t.Fatal("match room was recycled while a member was still on the way")
	default:
	}
	close(requests)
	<-finished
	if rooms.rooms[room.ID()] != room {
		t.Fatal("match room removed from the table while a member was still pending")
	}
	room.Close()
	<-room.Done()
}
