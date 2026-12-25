package main

import (
	"encoding/json"
	"strings"
	"testing"

	"relicraid/internal/protocol"
)

// 线上格式：claimed 带 "relics":[{"quality":..,"part":..}, ...]；其他消息没有 relics 字段。
func TestRelicsWireFormat(t *testing.T) {
	b, err := json.Marshal(protocol.ResponseJson{Type: "claimed", RoomID: "room_1", PlayerID: 1001,
		Relics: []protocol.RelicJson{{Quality: "gold", Part: "flower"}, {Quality: "white", Part: "circlet"}}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"claimed","room_id":"room_1","player_id":1001,"relics":[{"quality":"gold","part":"flower"},{"quality":"white","part":"circlet"}]}`
	if string(b) != want {
		t.Errorf("claimed JSON = %s\nwant          %s", b, want)
	}
	b, _ = json.Marshal(protocol.ResponseJson{Type: "error", Code: "already_claimed"})
	if strings.Contains(string(b), "relics") {
		t.Errorf("error JSON = %s, want no relics field (omitempty)", b)
	}
}
