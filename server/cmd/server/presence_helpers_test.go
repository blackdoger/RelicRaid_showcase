package main

import (
	"github.com/gorilla/websocket"

	"relicraid/internal/protocol"
)

// 进房后会收到 player_join（自己的也会收到），有人离开会收到 player_leave。
// 这里的测试测的是连接 G、管理 G、匹配 G，不看这两种事件（由 raid 包 room_presence_test.go 检查）。

// readNonPresence 读下一条不是 player_join / player_leave 的消息。
func readNonPresence(conn *websocket.Conn, v *protocol.ResponseJson) error {
	for {
		*v = protocol.ResponseJson{} // ReadJSON 解码进非零值会和旧字段混在一起
		if err := conn.ReadJSON(v); err != nil {
			return err
		}
		if v.Type != "player_join" && v.Type != "player_leave" {
			return nil
		}
	}
}

// withoutPresence 去掉快照里的 tick 与 players：真实房间的 tick 由真实 ticker 推进，值不固定。
// 这里只比较进房流程，其他快照字段由 room_snapshot_more_test.go 检查。
func withoutPresence(r protocol.ResponseJson) protocol.ResponseJson {
	if r.State != nil {
		s := *r.State
		s.Tick, s.Players = 0, nil
		s.Boss, s.Votes, s.Total, s.Voted, s.Claim = nil, 0, 0, false, ""
		r.State = &s
	}
	return r
}
