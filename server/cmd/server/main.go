package main

import (
	"context"
	"database/sql"
	"errors"
	"expvar"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"relicraid/internal/auth"
	"relicraid/internal/match"
	"relicraid/internal/store"
	"strconv"

	_ "net/http/pprof"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
)

// 返回0代表当前Boss血量的环境变量没设置
func parseBossHP(raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	bossHP, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("RELICRAID_BOSS_HP=%q: %w", raw, err)
	}
	if bossHP <= 0 {
		return 0, fmt.Errorf("boss hp too low：RELICRAID_BOSS_HP=%q", raw)
	}
	return bossHP, nil
}

func parseMaxConnections(raw string) (int, error) {
	if raw == "" {
		return 10000, nil // 临时默认值，按部署环境的压测结果调整。
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("RELICRAID_MAX_CONNECTIONS must be a positive integer, got %q", raw)
	}
	return n, nil
}

func main() {
	maxConnections, err := parseMaxConnections(os.Getenv("RELICRAID_MAX_CONNECTIONS"))
	if err != nil {
		log.Fatal(err)
	}
	dsn := os.Getenv("RELICRAID_DSN")
	if dsn == "" {
		log.Fatalf("$RELICRAID_DSN environment variable not set")
	}
	cfg, errConfig := store.DBConfig(dsn)
	if errConfig != nil {
		log.Fatalf("config set error:%v", errConfig)
	}
	connector, errConn := mysql.NewConnector(cfg)
	if errConn != nil {
		log.Fatalf("Error creating connector: %v", errConn)
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)

	defer cancel()
	errPing := db.PingContext(ctx)
	if errPing != nil {
		log.Fatalf("ping fail：%v", errPing)
	}
	connID := 1
	// 压测账号与开发账号可能有相同的 player_id，必须隔离 Redis token。
	addr, debugAddr := ":9000", "127.0.0.1:6060"
	redisAddr, redisDB := "localhost:6379", 0
	loadtest := strings.HasSuffix(cfg.DBName, "_loadtest")
	if loadtest {
		addr, debugAddr = "127.0.0.1:19000", "127.0.0.1:16060"
		redisDB = 1
		if v := os.Getenv("RELICRAID_LOADTEST_REDIS_ADDR"); v != "" {
			redisAddr = v
		}
		log.Printf("本机压测模式 %s，Redis DB %d", addr, redisDB)
	}
	rdb := redis.NewClient(&redis.Options{
		Addr: redisAddr, DB: redisDB,
		ContextTimeoutEnabled: true,
	})
	defer rdb.Close()
	ctxRdb, cancelRdb := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelRdb()
	errPingRdb := rdb.Ping(ctxRdb).Err()
	if errPingRdb != nil {
		log.Fatalf("ping fail:%v", errPingRdb)
	}
	var wg sync.WaitGroup
	var entryMu sync.Mutex
	var connCount int // entryMu 保护：正在升级 + 已升级但尚未退出的连接。
	serveErr := make(chan error, 1)
	accepting := true
	var stop = make(chan struct{})
	roomList := NewRoomList()
	rawBossHP := os.Getenv("RELICRAID_BOSS_HP")
	bossHP, err := parseBossHP(rawBossHP)
	if err != nil {
		log.Fatalf("Error parsing boss hp: %v", err)
	}
	if bossHP > 0 {
		log.Printf("开发者模式下,boss hp = %d", bossHP)
	}
	roomList.bossHP = bossHP
	stopctx, stopAll := context.WithCancel(context.Background())
	defer stopAll()
	roomList.settle = store.DBSettle(stopctx, db)
	requestCh := make(chan RoomRequest)
	managerDone := make(chan struct{})
	matcher := match.New(buildMatchRoom(requestCh), roomList.occupied)
	mux := http.NewServeMux()
	if loadtest {
		mux.HandleFunc("GET /loadtest/ready", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	}
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		// 满员时跳过 Redis；这里不预占名额。
		entryMu.Lock()
		full := connCount >= maxConnections
		entryMu.Unlock()
		if full {
			http.Error(w, "too many connections", http.StatusServiceUnavailable)
			return
		}
		playerID, token, errParse := auth.ParseCredentials(r)
		if errParse != nil {
			log.Printf("Error parsing token: %v", errParse)
			http.Error(w, "invalid_token", http.StatusUnauthorized)
			return
		}
		errVerify := auth.VerifyToken(r.Context(), token, rdb, playerID)
		if errVerify != nil {
			log.Printf("Error verifying token: %v", errVerify)
			if errors.Is(errVerify, auth.ErrInvalidToken) {
				http.Error(w, "invalid_token", http.StatusUnauthorized)
			} else {
				http.Error(w, "internal_error", http.StatusInternalServerError)
			}
			return
		}
		entryMu.Lock()
		if !accepting {
			entryMu.Unlock()
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
		// 鉴权期间可能已满，必须在同一临界区内复查并预占。
		if connCount >= maxConnections {
			entryMu.Unlock()
			http.Error(w, "too many connections", http.StatusServiceUnavailable)
			return
		}
		id := connID
		connID++
		connCount++
		wg.Add(1)
		entryMu.Unlock()
		// responseWs 同步运行：升级失败和连接退出都只归还一次。
		defer func() {
			entryMu.Lock()
			connCount--
			entryMu.Unlock()
		}()
		conn, errUp := upgradeWs(w, r)
		if errUp != nil {
			log.Printf("conn:%d upgrade websocket error: %v", id, errUp)
			wg.Done()
			return
		}
		responseWs(conn, id, &wg, stop, requestCh, int(playerID), matcher)
	})
	mux.Handle("POST /register", auth.RegisterHandler(db))
	mux.Handle("POST /login", auth.LoginHandler(db, rdb))
	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	expvar.Publish("send_backlog_max", expvar.Func(func() interface{} {
		return sendBacklogMax.Load()
	}))
	serverDebug := &http.Server{
		Addr:    debugAddr,
		Handler: nil,
	}
	go func() {
		errSer := serverDebug.ListenAndServe()
		if errSer != nil {
			log.Printf("server http serve error: %v", errSer)
			return
		}
	}()

	go matcher.Run()
	go RoomMonitor(requestCh, roomList, managerDone)
	defer func() {
		entryMu.Lock()
		accepting = false
		entryMu.Unlock()
		close(stop)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if errShut := server.Shutdown(ctx); errShut != nil {
			log.Printf("shutdown error: %v", errShut)
			if errClose := server.Close(); errClose != nil {
				log.Printf("server close error: %v", errClose)
			}
		}

		wg.Wait()
		matcher.Close()
		<-matcher.Done()
		close(requestCh)
		<-managerDone
		stopAll()
		for _, room := range roomList.rooms {
			room.Close()
		}
		for _, room := range roomList.rooms {
			<-room.Done()
		}
	}()
	signCh := make(chan os.Signal, 1)
	signal.Notify(signCh, os.Interrupt)
	go func() {
		errLAS := server.ListenAndServe()
		if errLAS != nil {
			serveErr <- errLAS
		}
	}()
	defer func() {
		signal.Stop(signCh)
	}()
	select {
	case <-signCh:
		return
	case errSer := <-serveErr:
		if !errors.Is(errSer, http.ErrServerClosed) {
			log.Printf("listen and server error:%v", errSer)
		}
		return
	}
}
