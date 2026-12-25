package raid

import (
	"sync"
	"testing"
	"time"
)

func TestRoomRecycleCandidateNotification(t *testing.T) {
	for _, scenario := range []struct {
		name            string
		autoRecycle     bool
		disconnectedAgo time.Duration
		oldConnection   bool
		wantCandidate   bool
	}{
		{name: "fixed_empty"},
		{name: "dynamic_empty", autoRecycle: true, wantCandidate: true},
		{name: "retained_player", autoRecycle: true, disconnectedAgo: time.Minute},
		{name: "expired_player", autoRecycle: true, disconnectedAgo: 4 * time.Minute, wantCandidate: true},
		{name: "old_connection", autoRecycle: true, oldConnection: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			room := New(t.Name(), Config{})
			candidates := make(chan *Room)
			if scenario.autoRecycle { // 自动回收 = 有回收通道
				room.recycleCh = candidates
			}
			if scenario.disconnectedAgo != 0 {
				room.players[1001] = &playerState{handled: 7, disconnectTimeAt: time.Now().Add(-scenario.disconnectedAgo)}
			}
			if scenario.oldConnection {
				room.connSet[41] = struct{}{}
			}
			go room.Run()
			t.Cleanup(func() {
				close(room.inbox)
				select {
				case <-room.done:
				case <-time.After(2 * time.Second):
					t.Error("room did not stop after candidate check")
				}
			})
			wait := 1500 * time.Millisecond
			if scenario.wantCandidate {
				wait = 3 * time.Second
			}
			select {
			case candidate := <-candidates:
				if !scenario.wantCandidate || candidate != room {
					t.Fatalf("candidate=%p, wantCandidate=%t room=%p", candidate, scenario.wantCandidate, room)
				}
			case <-time.After(wait):
				if scenario.wantCandidate {
					t.Fatal("eligible room did not report a recycle candidate")
				}
			}
			reply := make(chan bool, 1)
			room.inbox <- roomMsg{kind: roomMsgRecycleCheck, recycleReply: reply}
			select {
			case got := <-reply:
				if got != scenario.wantCandidate {
					t.Errorf("recheck=%t, want %t", got, scenario.wantCandidate)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("room stopped processing its mailbox after candidate check")
			}
		})
	}
}

func TestRoomRecycleRetriesWithoutBlocking(t *testing.T) {
	room := New(t.Name(), Config{})
	candidates := make(chan *Room)
	room.recycleCh = candidates
	room.players[1001] = &playerState{handled: 7, disconnectTimeAt: time.Now().Add(-4 * time.Minute)}
	go room.Run()
	t.Cleanup(func() {
		close(room.inbox)
		select {
		case <-room.done:
		case <-time.After(2 * time.Second):
			t.Error("room did not stop while candidate receiver was absent")
		}
	})
	<-time.After(1500 * time.Millisecond)
	reply := make(chan bool, 1)
	room.inbox <- roomMsg{kind: roomMsgRecycleCheck, recycleReply: reply}
	select {
	case empty := <-reply:
		if !empty {
			t.Fatal("periodic cleanup did not run before recheck")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unavailable candidate receiver blocked room recheck")
	}
	select {
	case candidate := <-candidates:
		if candidate != room {
			t.Fatal("retry reported another room")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("room did not retry after receiver became available")
	}
}

func TestRoomRecycleRecheck(t *testing.T) {
	for _, scenario := range []struct {
		name                 string
		autoRecycle          bool
		retainedPlayer       bool
		registeredConnection bool
		online               bool
		want                 bool
	}{
		{name: "fixed_empty_room"},
		{name: "dynamic_empty_room", autoRecycle: true, want: true},
		{name: "retained_offline_player", autoRecycle: true, retainedPlayer: true},
		{name: "old_connection_awaiting_cleanup", autoRecycle: true, registeredConnection: true},
		{name: "online_player", autoRecycle: true, retainedPlayer: true, registeredConnection: true, online: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			room := New(t.Name(), Config{})
			if scenario.autoRecycle {
				room.recycleCh = make(chan *Room, 1)
			}
			original := playerState{handled: 7, disconnectTimeAt: time.Now().Add(-time.Minute)}
			if scenario.online {
				original.disconnectTimeAt = time.Time{}
				room.playerConn[1001] = 41
			}
			if scenario.retainedPlayer {
				state := original
				room.players[1001] = &state
			}
			if scenario.registeredConnection {
				room.connSet[41] = struct{}{}
			}
			firstReply := make(chan bool, 1)
			secondReply := make(chan bool, 1)
			room.inbox <- roomMsg{kind: roomMsgRecycleCheck}
			room.inbox <- roomMsg{kind: roomMsgRecycleCheck, recycleReply: firstReply}
			room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1002, connID: 58}
			room.inbox <- roomMsg{kind: roomMsgText, playerID: 1002, connID: 58, data: "after recheck"}
			room.inbox <- roomMsg{kind: roomMsgRecycleCheck, recycleReply: secondReply}
			close(room.inbox)
			go room.Run()
			select {
			case <-room.done:
			case <-time.After(2 * time.Second):
				t.Fatal("room blocked while processing recheck messages")
			}
			for _, expected := range []struct {
				reply <-chan bool
				want  bool
			}{{firstReply, scenario.want}, {secondReply, false}} {
				if len(expected.reply) != 1 {
					t.Fatal("recheck must produce exactly one reply")
				}
				if got, open := <-expected.reply; !open || got != expected.want {
					t.Errorf("recheck=%t open=%t, want %t", got, open, expected.want)
				}
				select {
				case <-expected.reply:
					t.Error("recheck closed its reply channel or sent another reply")
				default:
				}
			}
			if state := room.players[1002]; state == nil || state.handled != 1 || room.handled != 1 || room.playerConn[1002] != 58 {
				t.Error("room did not continue processing join and text after recheck")
			}
			if scenario.retainedPlayer {
				if state := room.players[1001]; state == nil || *state != original {
					t.Error("recheck changed the existing player state")
				}
			}
			if _, exists := room.connSet[41]; exists != scenario.registeredConnection {
				t.Error("recheck changed the old connection registration")
			}
			if (room.recycleCh != nil) != scenario.autoRecycle {
				t.Error("recheck changed the room's recycling policy")
			}
		})
	}
}

func TestRoomEmptyAfterRetentionAndConnectionCleanup(t *testing.T) {
	room := New(t.Name(), Config{})
	if !isEmpty(room) {
		t.Fatal("new room with initialized maps should be empty")
	}
	now := time.Date(2026, time.October, 13, 12, 0, 0, 0, time.UTC)
	state := &playerState{handled: 7, disconnectTimeAt: now.Add(-time.Minute)}
	room.players[1001] = state
	if isEmpty(room) {
		t.Fatal("offline player within retention must keep the room nonempty")
	}
	room.cleanExpiredPlayers(now)
	if isEmpty(room) || room.players[1001] != state || state.handled != 7 {
		t.Fatal("retained player state was lost")
	}
	state.disconnectTimeAt = now.Add(-playerRententime)
	if isEmpty(room) || room.players[1001] != state {
		t.Fatal("emptiness check must not remove expired player state itself")
	}
	room.connSet[41] = struct{}{}
	room.cleanExpiredPlayers(now)
	if len(room.players) != 0 {
		t.Fatal("expired player was not cleaned up")
	}
	if isEmpty(room) {
		t.Fatal("old connection awaiting disconnect processing must keep the room nonempty")
	}
	if _, exists := room.connSet[41]; !exists {
		t.Fatal("emptiness check removed the old connection")
	}
	delete(room.connSet, 41)
	if !isEmpty(room) {
		t.Fatal("room should be empty after player retention and connection cleanup finish")
	}
}

func TestPlayerStateExpired(t *testing.T) {
	disconnected := time.Date(2026, time.October, 12, 10, 0, 0, 0, time.UTC)
	retention := 3 * time.Minute
	cases := []struct {
		name           string
		disconnectedAt time.Time
		now            time.Time
		wantExpired    bool
	}{
		{name: "online", now: disconnected.Add(24 * time.Hour)},
		{name: "just_disconnected", disconnectedAt: disconnected, now: disconnected},
		{name: "before_deadline", disconnectedAt: disconnected, now: disconnected.Add(retention - time.Nanosecond)},
		{name: "at_deadline", disconnectedAt: disconnected, now: disconnected.Add(retention), wantExpired: true},
		{name: "after_deadline", disconnectedAt: disconnected, now: disconnected.Add(retention + time.Nanosecond), wantExpired: true},
		{name: "before_disconnect_time", disconnectedAt: disconnected, now: disconnected.Add(-time.Second)},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			state := playerState{handled: 7, disconnectTimeAt: testCase.disconnectedAt}
			original := state
			if expired := state.expired(testCase.now, retention); expired != testCase.wantExpired {
				t.Errorf("expired=%t, want %t", expired, testCase.wantExpired)
			}
			if state != original {
				t.Error("expiration check modified player state")
			}
		})
	}
}

func TestRoomCleanExpiredPlayers(t *testing.T) {
	now := time.Date(2026, time.October, 12, 12, 0, 0, 0, time.UTC)
	room := New(t.Name(), Config{})
	states := map[int]playerState{
		1001: {handled: 1},
		1002: {handled: 2, disconnectTimeAt: now.Add(-time.Minute)},
		1003: {handled: 3, disconnectTimeAt: now.Add(-4 * time.Minute)},
		1004: {handled: 4, disconnectTimeAt: now.Add(-3 * time.Minute)},
		1005: {handled: 5, disconnectTimeAt: now.Add(-4 * time.Minute)},
		1006: {handled: 6},
	}
	originals := make(map[int]*playerState)
	for playerID, state := range states {
		stateCopy := state
		room.players[playerID] = &stateCopy
		originals[playerID] = &stateCopy
	}
	room.playerConn[1001] = 41
	room.playerConn[1005] = 0
	room.connSet[41] = struct{}{}
	room.connSet[99] = struct{}{}
	notification := make(chan KickReason, 1)
	room.connKick[99] = notification
	room.handled = 21
	for attempt := 1; attempt <= 2; attempt++ {
		room.cleanExpiredPlayers(now)
		if len(room.players) != 4 {
			t.Errorf("cleanup %d: player count=%d, want 4", attempt, len(room.players))
		}
		for playerID, original := range originals {
			state, exists := room.players[playerID]
			if playerID == 1003 || playerID == 1004 {
				if exists {
					t.Errorf("cleanup %d: expired offline player %d remains", attempt, playerID)
				}
				continue
			}
			if !exists || state != original || *state != states[playerID] {
				t.Errorf("cleanup %d: retained player %d state was removed or changed", attempt, playerID)
			}
		}
		zeroConnID, zeroExists := room.playerConn[1005]
		if len(room.playerConn) != 2 || room.playerConn[1001] != 41 || !zeroExists || zeroConnID != 0 {
			t.Errorf("cleanup %d: changed active bindings: %v", attempt, room.playerConn)
		}
		_, currentExists := room.connSet[41]
		_, oldExists := room.connSet[99]
		if len(room.connSet) != 2 || !currentExists || !oldExists || len(room.connKick) != 1 || room.connKick[99] != notification || room.handled != 21 {
			t.Errorf("cleanup %d: changed connection bookkeeping or room total", attempt)
		}
		select {
		case <-notification:
			t.Error("cleanup unexpectedly notified a connection to exit")
		default:
		}
	}
}

func TestRoomPeriodicCleanupWithoutMessages(t *testing.T) {
	room := New(t.Name(), Config{})
	now := time.Now()
	online := &playerState{handled: 7}
	recentlyDisconnected := &playerState{handled: 3, disconnectTimeAt: now.Add(-time.Minute)}
	room.players[1001] = online
	room.playerConn[1001] = 41
	room.connSet[41] = struct{}{}
	room.players[1002] = recentlyDisconnected
	room.players[1003] = &playerState{handled: 5, disconnectTimeAt: now.Add(-4 * time.Minute)}
	room.handled = 15
	go room.Run()
	var finishOnce sync.Once
	finishRoom := func() {
		finishOnce.Do(func() { close(room.inbox) })
		select {
		case <-room.done:
		case <-time.After(2 * time.Second):
			t.Fatal("room did not stop after closing its inbox")
		}
	}
	t.Cleanup(finishRoom)
	select {
	case <-room.done:
		t.Fatal("room stopped before its inbox was closed")
	case <-time.After(1500 * time.Millisecond):
	}
	finishRoom()
	if _, exists := room.players[1003]; exists {
		t.Error("expired offline player was not removed while the mailbox was idle")
	}
	if len(room.players) != 2 || room.players[1001] != online || room.players[1002] != recentlyDisconnected {
		t.Fatal("periodic cleanup removed or replaced a retained player")
	}
	if online.handled != 7 || !online.disconnectTimeAt.IsZero() || recentlyDisconnected.handled != 3 || !recentlyDisconnected.disconnectTimeAt.Equal(now.Add(-time.Minute)) {
		t.Error("periodic cleanup changed retained player data")
	}
	_, connected := room.connSet[41]
	if len(room.playerConn) != 1 || room.playerConn[1001] != 41 || len(room.connSet) != 1 || !connected || room.handled != 15 {
		t.Error("periodic cleanup changed the online binding or room total")
	}
}
