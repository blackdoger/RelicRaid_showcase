package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"

	"relicraid/internal/protocol"
)

func checkFullResponse(t *testing.T, resp *http.Response) {
	t.Helper()
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusServiceUnavailable || strings.TrimSpace(string(body)) != "too many connections" {
		t.Errorf("full server: status=%d body=%q err=%v", resp.StatusCode, body, err)
	}
}

func TestParseMaxConnections(t *testing.T) {
	for raw, want := range map[string]int{"": 10000, "1": 1, "3500": 3500, "0": 0, "-1": 0, "oops": 0, "9999999999999999999999": 0} {
		got, err := parseMaxConnections(raw)
		if got != want || (err != nil) != (want == 0) {
			t.Errorf("parseMaxConnections(%q) = (%d, %v), want %d (zero means invalid)", raw, got, err, want)
		}
	}
}

// 在新进程中调用正式 main，避免 SIGINT 终止测试进程；不复制生产 Handler。
// main 当前固定监听 :9000，因此本测试不能与其他占用该端口的程序同时运行。
func TestMainHTTPEntry(t *testing.T) {
	if os.Getenv("RELICRAID_TEST_MAIN_PROCESS") == "1" {
		main()
		fmt.Println("relicraid main returned")
		return
	}
	// main 启动时必须连上数据库；子进程用测试库，不碰开发库。
	testDSN := os.Getenv("RELICRAID_TEST_DSN")
	if testDSN == "" {
		t.Skip("RELICRAID_TEST_DSN 未设置，跳过（需要 MySQL 测试库）")
	}
	probe, err := net.Listen("tcp", ":9000")
	if err != nil {
		t.Fatalf("main entry test requires an unused port 9000: %v", err)
	}
	probe.Close()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	const clientCount, lateCount = 24, 12
	for _, occupied := range []bool{true, false} {
		name := "connections_and_shutdown"
		if occupied {
			name = "listen_failure_still_cleans_up"
		}
		t.Run(name, func(t *testing.T) {
			if occupied {
				listener, err := net.Listen("tcp", ":9000")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
			}
			logPath := filepath.Join(t.TempDir(), "main.log")
			logFile, err := os.Create(logPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { logFile.Close() })
			cmd := exec.Command(executable, "-test.run=^TestMainHTTPEntry$", "-test.timeout=20s")
			cmd.Env = append(os.Environ(), "RELICRAID_TEST_MAIN_PROCESS=1", "RELICRAID_DSN="+testDSN,
				"RELICRAID_MAX_CONNECTIONS="+strconv.Itoa(clientCount+1))
			cmd.Stdout, cmd.Stderr = logFile, logFile
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			finished := false
			readLog := func() string {
				t.Helper()
				data, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			t.Cleanup(func() {
				if !finished {
					cmd.Process.Kill()
					<-exited
				}
				if t.Failed() {
					t.Logf("main process output:\n%s", readLog())
				}
			})
			waitForMain := func() {
				t.Helper()
				select {
				case err := <-exited:
					finished = true
					if err != nil {
						t.Fatalf("main process failed: %v", err)
					}
				case <-time.After(7 * time.Second):
					t.Fatal("main did not finish its shutdown")
				}
				output := readLog()
				for _, marker := range []string{"RoomMonitor channel closed", "relicraid main returned"} {
					if !strings.Contains(output, marker) {
						t.Errorf("shutdown did not reach %q", marker)
					}
				}
			}
			if occupied {
				waitForMain()
				if !strings.Contains(readLog(), "listen and server error:") {
					t.Fatal("listen failure was not reported")
				}
				return
			}

			httpClient := &http.Client{
				Timeout:   time.Second,
				Transport: &http.Transport{DisableKeepAlives: true},
			}
			readyBy := time.Now().Add(5 * time.Second)
			for {
				// 未携带凭证时，先拒绝鉴权。
				resp, err := httpClient.Get("http://127.0.0.1:9000/ws")
				if err == nil {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					if resp.StatusCode != http.StatusUnauthorized {
						t.Fatalf("missing credentials status=%d, want 401", resp.StatusCode)
					}
					break
				}
				select {
				case err := <-exited:
					finished = true
					t.Fatalf("main exited before listening: %v", err)
				default:
				}
				if time.Now().After(readyBy) {
					t.Fatalf("HTTP entry did not become ready: %v", err)
				}
				time.Sleep(20 * time.Millisecond)
			}

			// main 固定使用本机 Redis。用随机高位 ID、短 TTL 和 SET NX，避免覆盖已有凭证。
			rdb := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
			defer rdb.Close()
			base, err := rand.Int(rand.Reader, big.NewInt(1<<29))
			if err != nil {
				t.Fatal(err)
			}
			firstID := 1<<30 + int(base.Int64())
			headers := make([]http.Header, clientCount+lateCount)
			for i := range headers {
				id := strconv.Itoa(firstID + i)
				var raw [32]byte
				rand.Read(raw[:])
				token := hex.EncodeToString(raw[:])
				digest := sha256.Sum256([]byte(token))
				ok, err := rdb.SetNX(t.Context(), "auth:token:"+id, hex.EncodeToString(digest[:]), time.Minute).Result()
				if err != nil || !ok {
					t.Fatalf("seed temporary credential: ok=%v err=%v", ok, err)
				}
				headers[i] = http.Header{}
				headers[i].Set("X-Player-ID", id)
				headers[i].Set("Authorization", "Bearer "+token)
			}
			// 格式正确但凭证属于另一个玩家：401。鉴权成功但缺少升级头：400，并验证 wg.Done。
			for _, tc := range []struct{ idIndex, status int }{{1, http.StatusUnauthorized}, {0, http.StatusBadRequest}} {
				req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:9000/ws", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header = headers[0].Clone()
				req.Header.Set("X-Player-ID", headers[tc.idIndex].Get("X-Player-ID"))
				resp, err := httpClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != tc.status {
					t.Fatalf("plain HTTP status=%d, want %d", resp.StatusCode, tc.status)
				}
			}
			type clientResult struct {
				conn   *websocket.Conn
				err    error
				index  int
				roomID string
			}
			results := make(chan clientResult, clientCount)
			clients := make([]*websocket.Conn, 0, clientCount)
			t.Cleanup(func() {
				for _, client := range clients {
					client.Close()
				}
			})
			for i := 0; i < clientCount; i++ {
				go func(i int) {
					dialer := websocket.Dialer{HandshakeTimeout: 2 * time.Second}
					client, resp, err := dialer.Dial("ws://127.0.0.1:9000/ws", headers[i])
					if err != nil {
						if resp != nil && resp.Body != nil {
							resp.Body.Close()
						}
						results <- clientResult{err: err}
						return
					}
					var boundRoomID string
					err = func() error {
						if err := client.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
							return err
						}
						if err := client.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
							return err
						}
						// 没有开服预建房间：每个客户端各自建房。
						// 每个客户端用自己的账号：同账号单设备登录，共用账号会互相顶号（4005）。
						request := protocol.RequestJson{Type: "create"}
						if err := client.WriteJSON(request); err != nil {
							return err
						}
						var reply protocol.ResponseJson
						if err := client.ReadJSON(&reply); err != nil {
							return err
						}
						if reply.Type != "joined" || reply.Code != "" || reply.State == nil || reply.State.Handled != 0 {
							return fmt.Errorf("client %d joined reply=%+v", i, reply)
						}
						number, parseErr := strconv.Atoi(strings.TrimPrefix(reply.RoomID, "room_"))
						if parseErr != nil || reply.RoomID != fmt.Sprintf("room_%d", number) || number < 1 || number > clientCount {
							return fmt.Errorf("unexpected created room %q", reply.RoomID)
						}
						boundRoomID = reply.RoomID
						// 正文里的 room_id 不能修改已绑定的路由。
						body := fmt.Sprintf("entry-%d", i)
						if err := client.WriteJSON(protocol.RequestJson{Type: "text", RoomID: "room_999", Data: body}); err != nil {
							return err
						}
						// 广播回发送者自己：room_id 必须是已绑定的房间，而不是正文里填写的 room_999。
						var echo protocol.ResponseJson
						if err := readNonPresence(client, &echo); err != nil {
							return fmt.Errorf("read text echo: %w", err)
						}
						if echo.Type != "text" || echo.RoomID != boundRoomID || echo.Data != body || echo.PlayerID != firstID+i {
							return fmt.Errorf("text echo=%+v, want text in %s with data %q from an authenticated player", echo, boundRoomID, body)
						}
						return nil
					}()
					results <- clientResult{conn: client, err: err, index: i, roomID: boundRoomID}
				}(i)
			}
			expectedRooms := make(map[int]string)
			seenRooms := make(map[string]bool)
			for i := 0; i < clientCount; i++ {
				result := <-results
				if result.conn != nil {
					clients = append(clients, result.conn)
				}
				if result.err != nil {
					t.Errorf("client setup: %v", result.err)
				} else {
					if seenRooms[result.roomID] {
						t.Errorf("clients unexpectedly share room %s", result.roomID)
					}
					seenRooms[result.roomID] = true
					expectedRooms[result.index] = result.roomID
				}
			}
			if t.Failed() {
				t.FailNow()
			}
			bodyPattern := regexp.MustCompile(`room = (room_\d+);message = "entry-(\d+)";connect ID = (\d+)`)
			bodyBy := time.Now().Add(2 * time.Second)
			var messages [][]string
			for {
				messages = bodyPattern.FindAllStringSubmatch(readLog(), -1)
				if len(messages) >= clientCount {
					break
				}
				if time.Now().After(bodyBy) {
					t.Fatalf("rooms handled %d bodies, want %d", len(messages), clientCount)
				}
				time.Sleep(10 * time.Millisecond)
			}
			seenIDs, seenBodies := make(map[string]bool), make(map[int]bool)
			for _, message := range messages {
				i, _ := strconv.Atoi(message[2])
				wantRoom := expectedRooms[i]
				if i < 0 || i >= clientCount || seenBodies[i] || seenIDs[message[3]] || message[1] != wantRoom {
					t.Fatalf("duplicate connection/body or incorrect room: %v", message)
				}
				seenIDs[message[3]], seenBodies[i] = true, true
			}

			// 24 条连接保持在线，12 个不同账号同时竞争最后一个名额。
			// 之前的 400 升级失败如果泄漏名额，这里就不会有赢家。
			start := make(chan struct{})
			winners := make(chan *websocket.Conn, lateCount)
			for i := 0; i < lateCount; i++ {
				go func() {
					<-start
					d := websocket.Dialer{HandshakeTimeout: 2 * time.Second}
					c, resp, err := d.Dial("ws://127.0.0.1:9000/ws", headers[clientCount+i])
					if err != nil {
						if resp == nil {
							t.Errorf("last slot handshake: %v", err)
						} else {
							checkFullResponse(t, resp)
						}
					}
					winners <- c
				}()
			}
			close(start)
			var admitted []*websocket.Conn
			for i := 0; i < lateCount; i++ {
				if c := <-winners; c != nil {
					admitted = append(admitted, c)
					defer c.Close()
				}
			}
			if len(admitted) != 1 {
				t.Fatalf("last slot admitted %d connections, want 1", len(admitted))
			}
			// 无凭证也应先收到满员响应，而非进入鉴权返回 401。
			resp, err := httpClient.Get("http://127.0.0.1:9000/ws")
			if err != nil {
				t.Fatal(err)
			}
			checkFullResponse(t, resp)
			admitted[0].Close()
			// 等服务端观察到断线；空位恢复后才继续测停服与新握手并发。
			deadline := time.Now().Add(2 * time.Second)
			for {
				resp, err := httpClient.Get("http://127.0.0.1:9000/ws")
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode == http.StatusUnauthorized {
					break
				}
				if resp.StatusCode != http.StatusServiceUnavailable || time.Now().After(deadline) {
					t.Fatalf("after disconnect: status=%d, want 401 once slot is free", resp.StatusCode)
				}
				time.Sleep(10 * time.Millisecond)
			}

			// 与 SIGINT 同时发起新握手；允许接入或拒绝，但所有尝试必须结束。

			startLate := make(chan struct{})
			lateReady := make(chan struct{}, lateCount)
			lateDone := make(chan struct{}, lateCount)
			for i := 0; i < lateCount; i++ {
				go func() {
					lateReady <- struct{}{}
					<-startLate
					dialer := websocket.Dialer{HandshakeTimeout: 2 * time.Second}
					conn, resp, _ := dialer.Dial("ws://127.0.0.1:9000/ws", headers[clientCount+i])
					if conn != nil {
						conn.Close()
					} else if resp != nil && resp.Body != nil {
						resp.Body.Close()
					}
					lateDone <- struct{}{}
				}()
			}
			for i := 0; i < lateCount; i++ {
				<-lateReady
			}
			close(startLate)
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			closedBy := time.Now().Add(2 * time.Second)
			for _, client := range clients {
				if err := client.SetReadDeadline(closedBy); err != nil {
					t.Fatal(err)
				}
				_, data, err := client.ReadMessage()
				var netErr net.Error
				if err == nil || (errors.As(err, &netErr) && netErr.Timeout()) {
					t.Errorf("WS connection did not close on stop: data=%q err=%v", data, err)
				}
			}
			for i := 0; i < lateCount; i++ {
				<-lateDone
			}
			waitForMain()
			if strings.Contains(readLog(), "listen and server error:") {
				t.Error("normal shutdown was logged as a listen failure")
			}
			t.Logf("%d distinct connections routed correctly; WS closed on SIGINT; %d concurrent handshakes finished", clientCount, lateCount)
		})
	}
}

// 连不上数据库就不开服（fail-closed）：DSN 为空、格式错误、密码错误、库连不上，main 都要以非零退出码退出，
// 而且不能走到正常返回（"relicraid main returned"）。复用 TestMainHTTPEntry 的子进程入口。
func TestMainRefusesToStartWithoutDB(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, dsn string }{
		{"empty_dsn", ""},
		{"malformed_dsn", "abc"},
		{"wrong_password", "fixture_user:EXAMPLE_ONLY_NOT_A_PASSWORD@tcp(127.0.0.1:3306)/relicraid_test?parseTime=true"}, // Open 成功，Ping 报 1045
		// 端口 1 没有服务。WSL mirrored 网络下连这种端口不会被立即拒绝，而是一直没有回应，
		// 所以 Ping 必须自己限时（建议几秒），不能无限等。
		{"unreachable_db", "fixture_user:EXAMPLE_ONLY_NOT_A_PASSWORD@tcp(127.0.0.1:1)/relicraid_test?parseTime=true"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command(executable, "-test.run=^TestMainHTTPEntry$", "-test.timeout=20s")
			cmd.Env = append(os.Environ(), "RELICRAID_TEST_MAIN_PROCESS=1", "RELICRAID_DSN="+c.dsn)
			var buf bytes.Buffer
			cmd.Stdout, cmd.Stderr = &buf, &buf
			// Start 在本 G 里调用：cmd.Process 由它写入，之后超时分支的 Kill 才能安全读取。
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			var runErr error
			select {
			case runErr = <-exited:
			case <-time.After(10 * time.Second):
				cmd.Process.Kill()
				<-exited
				t.Fatalf("DSN 有问题时 main 10 秒内没有退出（照常开服了，或者 Ping 没有限时）；输出：\n%s", buf.String())
			}
			output := buf.Bytes()
			var exitErr *exec.ExitError
			if !errors.As(runErr, &exitErr) || exitErr.ExitCode() == 0 {
				t.Errorf("退出码应非零（err=%v）；输出：\n%s", runErr, output)
			}
			if strings.Contains(string(output), "relicraid main returned") {
				t.Errorf("main 正常返回了，应直接退出；输出：\n%s", output)
			}
		})
	}
}
