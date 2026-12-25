package match

import "testing"

func TestMatchQueueAddRejectsSamePlayer(t *testing.T) {
	q := newMatchQueue[*testRoom]()
	if !q.add(Entry[*testRoom]{PlayerID: 1001, ConnID: 41}) {
		t.Fatal("first add rejected")
	}
	// 同一玩家换一台设备（另一条连接）再来排队：按玩家去重，拒绝。
	if q.add(Entry[*testRoom]{PlayerID: 1001, ConnID: 58}) {
		t.Fatal("same player queued twice from another connection")
	}
	if q.len() != 1 {
		t.Fatalf("len=%d, want 1", q.len())
	}
}

func TestMatchQueuePopPairKeepsArrivalOrder(t *testing.T) {
	q := newMatchQueue[*testRoom]()
	for i, p := range []int{1001, 1002, 1003} {
		q.add(Entry[*testRoom]{PlayerID: p, ConnID: 40 + i})
	}
	first, second, ok := q.popPair()
	if !ok || first.PlayerID != 1001 || second.PlayerID != 1002 {
		t.Fatalf("popPair=(%+v, %+v, %t), want 1001 then 1002", first, second, ok)
	}
	if q.len() != 1 || len(q.byPlayer) != 1 {
		t.Fatalf("after pop len=%d index=%d, want 1 and 1", q.len(), len(q.byPlayer))
	}
	if _, _, ok := q.popPair(); ok {
		t.Fatal("popPair succeeded with a single player waiting")
	}
	// 被取出的玩家已不在队中，可以再次排队。
	if !q.add(Entry[*testRoom]{PlayerID: 1001, ConnID: 70}) {
		t.Fatal("popped player could not queue again")
	}
	first, second, ok = q.popPair()
	if !ok || first.PlayerID != 1003 || second.PlayerID != 1001 {
		t.Fatalf("second popPair=(%+v, %+v, %t), want 1003 then 1001", first, second, ok)
	}
}

func TestMatchQueueCancel(t *testing.T) {
	q := newMatchQueue[*testRoom]()
	q.add(Entry[*testRoom]{PlayerID: 1001, ConnID: 41})
	q.add(Entry[*testRoom]{PlayerID: 1002, ConnID: 58})
	q.add(Entry[*testRoom]{PlayerID: 1003, ConnID: 63})

	// 旧连接的迟到取消：玩家在队中，但排队的不是这条连接，不能删。
	if _, ok := q.cancel(1002, 999); ok {
		t.Fatal("cancel from a different connection removed the entry")
	}
	// 不在队中的玩家：不报错，返回 false。
	if _, ok := q.cancel(1004, 70); ok {
		t.Fatal("cancel of an absent player reported success")
	}
	// 从队列中间删除。
	removed, ok := q.cancel(1002, 58)
	if !ok {
		t.Fatal("cancel of the queued connection failed")
	}
	// 交出的必须是当初入队的那条记录：onCancel 要用它的 reply 回复这次排队申请。
	if removed.PlayerID != 1002 || removed.ConnID != 58 {
		t.Fatalf("cancel returned %+v, want the queued entry of 1002/58", removed)
	}
	if q.len() != 2 || len(q.byPlayer) != 2 {
		t.Fatalf("after cancel len=%d index=%d, want 2 and 2", q.len(), len(q.byPlayer))
	}
	// 重复取消是幂等的。
	if _, ok := q.cancel(1002, 58); ok {
		t.Fatal("second cancel reported success")
	}
	first, second, ok := q.popPair()
	if !ok || first.PlayerID != 1001 || second.PlayerID != 1003 {
		t.Fatalf("popPair after cancel=(%+v, %+v, %t), want 1001 then 1003", first, second, ok)
	}
	if !q.add(Entry[*testRoom]{PlayerID: 1002, ConnID: 72}) {
		t.Fatal("cancelled player could not queue again")
	}
}
