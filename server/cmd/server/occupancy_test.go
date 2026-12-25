package main

import (
	"testing"
	"time"

	"relicraid/internal/match"
	"relicraid/internal/protocol"
	"relicraid/internal/raid"
)

func TestCreateAndMatchShareOccupation(t *testing.T) {
	rooms := NewRoomList()
	requests := make(chan RoomRequest)
	done := make(chan struct{})
	go RoomMonitor(requests, rooms, done)
	m := match.New(buildMatchRoom(requests), rooms.occupied)
	go m.Run()
	t.Cleanup(func() {
		m.Close()
		waitDone(t, m.Done(), "matcher shutdown")
		close(requests)
		waitDone(t, done, "manager shutdown")
		for _, r := range rooms.rooms {
			r.Close()
			waitDone(t, r.Done(), "room shutdown")
		}
	})
	create := func(id int) (raidRoom, error) {
		first := true
		return Join(&first, protocol.RequestJson{Type: "create"}, id, id, requests)
	}
	enqueue := func(id int) chan match.Result[raidRoom] {
		reply := make(chan match.Result[raidRoom], 1)
		m.Enqueue(match.Entry[raidRoom]{PlayerID: id, ConnID: id + 100, Reply: reply})
		return reply
	}
	receive := func(ch chan match.Result[raidRoom]) match.Result[raidRoom] {
		select {
		case r := <-ch:
			return r
		case <-time.After(2 * time.Second):
			t.Fatal("missing match reply")
			return match.Result[raidRoom]{}
		}
	}
	r, err := create(1)
	if err != nil {
		t.Fatal(err)
	}
	joined := make(chan raid.JoinResult, 1)
	r.Join(1, 1, joined, make(chan raid.KickReason, 1), make(chan protocol.ResponseJson, 8))
	if result := <-joined; result.Err != nil {
		t.Fatal(result.Err)
	}
	requests <- RoomRequest{kind: mgrReqKindPendingEnd, request: r.ID(), connID: 1}
	r.Disconnect(1, 1)
	roomsBarrier := r.(*raid.Room)
	roomsBarrier.CanRecycle() // 等房间处理断线
	if _, err := create(1); err != match.ErrAlreadyQueued {
		t.Fatalf("create after disconnect: %v", err)
	}
	if result := receive(enqueue(1)); result.Err != match.ErrAlreadyQueued {
		t.Fatalf("match after disconnect: %+v", result)
	}
	a, b := enqueue(2), enqueue(3)
	for _, q := range []chan match.Result[raidRoom]{a, b} {
		if result := receive(q); result.Err != nil {
			t.Fatal(result.Err)
		}
	}
	if _, err := create(2); err != match.ErrAlreadyQueued {
		t.Fatalf("create after match: %v", err)
	}
}

func TestCreateFailureReleasesOccupation(t *testing.T) {
	rooms := NewRoomList()
	rooms.newRoom = func(string, raid.Config) *raid.Room { return nil }
	requests := make(chan RoomRequest)
	done := make(chan struct{})
	go RoomMonitor(requests, rooms, done)
	first := true
	_, err := Join(&first, protocol.RequestJson{Type: "create"}, 1, 1, requests)
	close(requests)
	waitDone(t, done, "manager shutdown")
	if err != InternalError || len(rooms.allowedPlayers) != 0 {
		t.Fatalf("failed create: %v", err)
	}
	if _, ok := rooms.occupied.Acquire(1); !ok {
		t.Fatal("failed create retained player")
	}
}
