package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"relicraid/internal/protocol"
)

// 测试只通过upgradeWs 建立连接；不实现房间或心跳逻辑。
func newWebSocketTestPair(t *testing.T, wrapListener ...func(net.Listener) net.Listener) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	type upgradeResult struct {
		conn *websocket.Conn
		err  error
	}
	upgraded := make(chan upgradeResult, 1)
	release := make(chan struct{})
	handlerDone := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		conn, err := upgradeWs(w, r)
		if conn != nil {
			defer conn.Close()
		}
		upgraded <- upgradeResult{conn: conn, err: err}
		if err == nil {
			<-release
		}
	}))
	for _, wrap := range wrapListener {
		server.Listener = wrap(server.Listener)
	}
	server.Start()
	var client, accepted *websocket.Conn
	t.Cleanup(func() {
		if client != nil {
			client.Close()
		}
		if accepted != nil {
			accepted.Close()
		}
		close(release)
		server.Close()
		if accepted != nil {
			select {
			case <-handlerDone:
			case <-time.After(3 * time.Second):
				t.Error("WebSocket test handler did not exit")
			}
		}
	})
	// 客户端小写缓冲使较长 JSON 跨多个 WebSocket 帧发送。
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second, WriteBufferSize: 32}
	if len(wrapListener) > 0 {
		dialer.WriteBufferSize = 64
	}
	var err error
	var response *http.Response
	client, response, err = dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws", nil)
	if err != nil {
		if response != nil && response.Body != nil {
			response.Body.Close()
		}
		t.Fatalf("WebSocket handshake: %v", err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake status=%d, want 101", response.StatusCode)
	}
	select {
	case result := <-upgraded:
		if result.err != nil || result.conn == nil {
			t.Fatalf("upgradeWs returned conn=%v err=%v", result.conn, result.err)
		}
		accepted = result.conn
	case <-time.After(3 * time.Second):
		t.Fatal("upgradeWs did not return its connection")
	}
	deadline := time.Now().Add(3 * time.Second)
	if err := accepted.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := client.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := client.SetWriteDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	return accepted, client
}

func TestWebSocketRequests(t *testing.T) {
	prefix, suffix := `{"type":"text","data":"`, `"}`
	bodyAtLimit := strings.Repeat("a", 1024-len(prefix)-len(suffix))
	fragmentedBody := strings.Repeat("界", 80)
	cases := []struct {
		name    string
		typ     int
		input   []string
		want    []protocol.RequestJson
		wantErr error
	}{
		{
			name: "join_without_lf", typ: websocket.TextMessage,
			input: []string{`{"type":"join","room_id":"room_1"}`},
			want:  []protocol.RequestJson{{Type: "join", RoomID: "room_1"}},
		},
		{
			name: "separate_messages_do_not_inherit_fields", typ: websocket.TextMessage,
			input: []string{`{"type":"join","room_id":"room_1"}`, `{"type":"text","data":"hello"}`, `{"type":"pong"}`},
			want:  []protocol.RequestJson{{Type: "join", RoomID: "room_1"}, {Type: "text", Data: "hello"}, {Type: "pong"}},
		},
		{
			name: "fragmented_unicode_json", typ: websocket.TextMessage,
			input: []string{prefix + fragmentedBody + suffix},
			want:  []protocol.RequestJson{{Type: "text", Data: fragmentedBody}},
		},
		{
			name: "exactly_1024_bytes_across_frames", typ: websocket.TextMessage,
			input: []string{prefix + bodyAtLimit + suffix},
			want:  []protocol.RequestJson{{Type: "text", Data: bodyAtLimit}},
		},
		{
			name: "1025_bytes_across_frames", typ: websocket.TextMessage,
			input: []string{prefix + bodyAtLimit + "a" + suffix}, wantErr: websocket.ErrReadLimit,
		},
		{
			name: "binary_with_valid_json", typ: websocket.BinaryMessage,
			input: []string{`{"type":"pong"}`}, wantErr: ErrBadRequest,
		},
		{
			name: "invalid_utf8", typ: websocket.TextMessage,
			input: []string{prefix + "\xff" + suffix}, wantErr: ErrBadRequest,
		},
		{
			name: "invalid_json", typ: websocket.TextMessage,
			input: []string{`{"type":`}, wantErr: ErrBadRequest,
		},
		{
			name: "empty_message", typ: websocket.TextMessage,
			input: []string{""}, wantErr: ErrBadRequest,
		},
		{
			name: "missing_type", typ: websocket.TextMessage,
			input: []string{`{"data":"hello"}`}, wantErr: ErrBadRequest,
		},
		{
			name: "null_json", typ: websocket.TextMessage,
			input: []string{`null`}, wantErr: ErrBadRequest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, client := newWebSocketTestPair(t)
			for i, message := range tc.input {
				if err := client.WriteMessage(tc.typ, []byte(message)); err != nil {
					t.Fatalf("send message %d: %v", i, err)
				}
				request, err := readWsJson(server)
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("read error=%v, want %v", err, tc.wantErr)
					}
					if request != (protocol.RequestJson{}) {
						t.Fatalf("failed read returned request=%+v", request)
					}
					return
				}
				if err != nil || request != tc.want[i] {
					t.Fatalf("message %d: request=%+v err=%v, want %+v", i, request, err, tc.want[i])
				}
			}
		})
	}
}

func TestWebSocketDisconnectPreservesReadError(t *testing.T) {
	server, client := newWebSocketTestPair(t)
	client.Close()
	request, err := readWsJson(server)
	if !websocket.IsCloseError(err, websocket.CloseAbnormalClosure) {
		t.Fatalf("disconnect error=%v, want original abnormal closure error", err)
	}
	if errors.Is(err, ErrBadRequest) || request != (protocol.RequestJson{}) {
		t.Fatalf("disconnect was treated as a request: request=%+v err=%v", request, err)
	}
}

func TestWebSocketReplies(t *testing.T) {
	server, client := newWebSocketTestPair(t)
	replies := []protocol.ResponseJson{
		{Type: "joined", RoomID: "room_1", State: &protocol.PlayerSnapShot{}},
		{Type: "joined", RoomID: "room_1", State: &protocol.PlayerSnapShot{Handled: 7}},
		{Type: "ping"},
		{Type: "error", Code: "bad_request"},
	}
	for _, reply := range replies {
		if err := writeWsJson(server, reply); err != nil {
			t.Fatalf("write reply: %v", err)
		}
		typ, data, err := client.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if typ != websocket.TextMessage || strings.HasSuffix(string(data), "\n") {
			t.Fatalf("reply type=%d data=%q, want one Text message without trailing LF", typ, data)
		}
		var got protocol.ResponseJson
		if err := json.Unmarshal(data, &got); err != nil || !reflect.DeepEqual(got, reply) {
			t.Fatalf("reply=%+v err=%v, want %+v", got, err, reply)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		stateJSON, hasState := fields["state"]
		if hasState != (reply.State != nil) {
			t.Fatalf("state presence=%t in %s, want %t", hasState, data, reply.State != nil)
		}
		if reply.State != nil {
			var stateFields map[string]json.RawMessage
			if err := json.Unmarshal(stateJSON, &stateFields); err != nil {
				t.Fatal(err)
			}
			if _, exists := stateFields["handled"]; !exists {
				t.Fatalf("snapshot must explicitly include handled, including zero: %s", stateJSON)
			}
		}
	}
	server.Close()
	if err := writeWsJson(server, protocol.ResponseJson{Type: "ping"}); err == nil {
		t.Fatal("writeWsJson hid the error from a closed connection")
	}
}

func TestWebSocketUpgradeRejectsPlainHTTP(t *testing.T) {
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "http://example.test/ws", nil)
	conn, err := upgradeWs(response, request)
	if conn != nil {
		conn.Close()
		t.Fatal("ordinary HTTP request unexpectedly obtained a WebSocket connection")
	}
	if err == nil || response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d err=%v, want HTTP 400 and upgrade error", response.Code, err)
	}
}

func TestWebSocketReadLoopResults(t *testing.T) {
	server, client := newWebSocketTestPair(t)
	out := make(chan WsReadResult)
	readStop := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		readWsLoop(server, out, readStop)
	}()
	t.Cleanup(func() {
		close(readStop)
		server.Close()
		select {
		case <-readerDone:
		case <-time.After(3 * time.Second):
			t.Error("reader goroutine did not exit")
		}
	})
	messages := []string{
		`{"type":"join","room_id":"room_1"}`,
		`{"type":"text","data":"hello"}`,
		`{"type":"pong"}`,
		`{"type":`,
	}
	want := []WsReadResult{
		{Request: protocol.RequestJson{Type: "join", RoomID: "room_1"}},
		{Request: protocol.RequestJson{Type: "text", Data: "hello"}},
		{Request: protocol.RequestJson{Type: "pong"}},
		{Err: ErrBadRequest},
	}
	// 先写入多条消息，再开始消费 out，检查读取结果的顺序和错误后的结束。
	for _, message := range messages {
		if err := client.WriteMessage(websocket.TextMessage, []byte(message)); err != nil {
			t.Fatal(err)
		}
	}
	for i, expected := range want {
		select {
		case got, ok := <-out:
			if !ok {
				t.Fatalf("out closed before result %d", i)
			}
			if got.Request != expected.Request || !errors.Is(got.Err, expected.Err) {
				t.Fatalf("result %d=%+v, want %+v", i, got, expected)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("result %d was not delivered", i)
		}
	}
	select {
	case result, ok := <-out:
		if ok {
			t.Fatalf("unexpected result after terminal error: %+v", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("out did not close after reporting a read error")
	}
}

func TestWebSocketReadLoopCancellation(t *testing.T) {
	for _, sendMessage := range []bool{false, true} {
		name := "idle_connection"
		if sendMessage {
			name = "unconsumed_message"
		}
		t.Run(name, func(t *testing.T) {
			server, client := newWebSocketTestPair(t)
			out := make(chan WsReadResult)
			readStop := make(chan struct{})
			readerDone := make(chan struct{})
			go func() {
				defer close(readerDone)
				readWsLoop(server, out, readStop)
			}()
			var cancelOnce sync.Once
			cancel := func() {
				cancelOnce.Do(func() {
					close(readStop)
					server.Close()
				})
			}
			t.Cleanup(func() {
				cancel()
				select {
				case <-readerDone:
				case <-time.After(3 * time.Second):
					t.Error("cancelled reader goroutine did not exit")
				}
			})
			if sendMessage {
				if err := client.WriteMessage(websocket.TextMessage, []byte(`{"type":"pong"}`)); err != nil {
					t.Fatal(err)
				}
			}
			cancel()
			// 不消费 out，读取 G 也必须能通过取消分支结束。
			select {
			case <-readerDone:
			case <-time.After(3 * time.Second):
				t.Fatal("reader required an out receiver to exit")
			}
			if result, ok := <-out; ok {
				t.Fatalf("out still open after reader exit: %+v", result)
			}
		})
	}
}
