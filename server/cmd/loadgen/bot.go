package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"relicraid/internal/protocol"
	"strconv"
	"time"

	"github.com/gorilla/websocket"
)

// tickInterval 是主 G 的固定节拍：每拍问一次状态机"现在该发什么"。
const tickInterval = 100 * time.Millisecond

// inbound 是读 G 交给主 G 的一条服务器消息。收到时刻在读 G 里记：主 G 忙时消息会在通道里排队，
// 用主 G 取出的时刻会把这段排队算进服务器延迟。
type inbound struct {
	msg protocol.ResponseJson
	at  time.Time
}

// 主 G 是唯一写者。读 G 记录到达时刻，避免把等待主 G 的时间计入结果。
func runBot(ctx context.Context, addr string, b *bot, token string, r *result, fights *activity) error {
	headers := http.Header{}
	headers.Set("X-Player-ID", strconv.Itoa(b.playerID))
	headers.Set("Authorization", "Bearer "+token)
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	at := time.Now()
	conn, resp, err := dialer.DialContext(ctx, addr, headers)
	r.handshake.record(at, err == nil)
	if err != nil {
		if resp != nil {
			resp.Body.Close()
			return fmt.Errorf("ws HTTP %d", resp.StatusCode)
		}
		return fmt.Errorf("ws dial: %w", err)
	}
	defer conn.Close()
	defer func() {
		if b.phase == "fighting" {
			fights.change(-1)
		}
	}()
	r.match.start = time.Now()
	if err := writeRequest(conn, protocol.RequestJson{Type: "match"}); err != nil {
		return fmt.Errorf("send match: %w", err)
	}
	msgs := make(chan inbound)
	readErr := make(chan error, 1)
	done := make(chan struct{})
	defer close(done) // 先于 conn.Close 执行：读 G 若正卡在发送 msgs 上，靠它退出
	go func() {
		for {
			_, data, errRead := conn.ReadMessage()
			if errRead != nil {
				readErr <- errRead
				return
			}
			at := time.Now()
			var msg protocol.ResponseJson
			if errJson := json.Unmarshal(data, &msg); errJson != nil {
				readErr <- fmt.Errorf("bad json: %w", errJson)
				return
			}
			select {
			case msgs <- inbound{msg, at}:
			case <-done:
				return
			}
		}
	}()

	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	for {
		var out []protocol.RequestJson
		select {
		case in := <-msgs:
			msg := in.msg
			switch msg.Type {
			case "joined":
				if msg.State == nil || msg.PlayerID != b.playerID {
					return fmt.Errorf("invalid joined")
				}
				r.match.end, r.match.ok = in.at, true
			case "claimed":
				if r.claim.start.IsZero() || msg.PlayerID != b.playerID || len(msg.Relics) != 3 {
					return fmt.Errorf("invalid claimed")
				}
				r.claim.end, r.claim.ok = in.at, true
				return leaveRoom(ctx, conn, msgs, readErr)
			case "error":
				if msg.Code != "wrong_phase" && msg.Code != "not_all_present" {
					return fmt.Errorf("game: %s", msg.Code)
				}
			}
			wasFighting := b.phase == "fighting"
			out = b.onMessage(msg, in.at)
			if !wasFighting && b.phase == "fighting" {
				fights.change(1)
			}
			if wasFighting && b.phase != "fighting" {
				fights.change(-1)
			}
		case <-ticker.C:
			// 用 time.Now() 而不是 ticker 送来的时刻：主 G 晚到时，后者早于实际发出时刻
			out = b.onTick(time.Now())
		case errRead := <-readErr:
			return fmt.Errorf("ws read: %w", errRead)
		case <-ctx.Done():
			// 到点时已发出、还没等到结果的动作不记样本：它们既没成功也不能算超时
			_ = conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, "loadgen done"), time.Now().Add(time.Second))
			return nil
		}
		for _, req := range out {
			if req.Type == "claim" {
				r.claim.start = time.Now()
			}
			if errWrite := writeRequest(conn, req); errWrite != nil {
				return fmt.Errorf("bot %d write %s: %w", b.playerID, req.Type, errWrite)
			}
		}
	}
}

// leave 是下一帧才执行的动作。提前断开会令房间清掉 playerConn，
// 导致排队中的 leave 被忽略，整个房间继续占用匹配名单。
func leaveRoom(ctx context.Context, conn *websocket.Conn, msgs <-chan inbound, readErr <-chan error) error {
	if err := writeRequest(conn, protocol.RequestJson{Type: "leave"}); err != nil {
		return fmt.Errorf("leave: %w", err)
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case err := <-readErr:
			if websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				return nil
			}
			return fmt.Errorf("leave: %w", err)
		case in := <-msgs:
			// 在途的队友事件也要消费，否则读协程读不到关闭帧。
			if in.msg.Type == "error" {
				return fmt.Errorf("leave: %s", in.msg.Code)
			}
		case <-timer.C:
			return fmt.Errorf("leave: missing close frame")
		case <-ctx.Done():
			return fmt.Errorf("leave: %w", ctx.Err())
		}
	}
}

// writeRequest 与服务器 writeWsJson 相同：2 秒写超时，整条 JSON 一次写出。
func writeRequest(conn *websocket.Conn, req protocol.RequestJson) error {
	if errSet := conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); errSet != nil {
		return errSet
	}
	data, errMarshal := json.Marshal(req)
	if errMarshal != nil {
		return errMarshal
	}
	return conn.WriteMessage(websocket.TextMessage, data)
}
