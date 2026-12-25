// loadgen 只运行本机压测库中预建的 bot 账号。全局时长包括等待登录名额的时间。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"time"
)

func main() {
	bots := flag.Int("bots", 2, "预建账号数，偶数，最多 3500")
	parallel := flag.Int("login-concurrency", 20, "同时进行 HTTP 登录的最大数量")
	duration := flag.Duration("duration", 60*time.Second, "整轮上限，包含登录排队；全部领奖后提前结束")
	flag.Parse()
	password := os.Getenv("RELICRAID_SEED_PASSWORD")
	if *bots < 2 || *bots > 3500 || *bots%2 != 0 || *duration <= 0 || *parallel < 1 || *parallel > 3500 || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if password == "" {
		log.Fatal("请设置 RELICRAID_SEED_PASSWORD")
	}
	if err := run(*bots, min(*parallel, *bots), *duration, password); err != nil {
		log.Fatal(err)
	}
}

func run(n, parallel int, duration time.Duration, password string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: parallel}, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	if err := ready(ctx, client); err != nil {
		return err
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	results := make([]result, n)
	var fights activity
	var wg sync.WaitGroup
	slots := make(chan struct{}, parallel)
	for i := range results {
		wg.Go(func() {
			r := &results[i]
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			if ctx.Err() != nil {
				<-slots
				return
			}
			at := time.Now()
			id, token, err := login(ctx, client, httpBase+"/login", fmt.Sprintf("bot_%04d", i+1), password)
			r.login.record(at, err == nil)
			<-slots // 不把匹配和整场战斗串行化
			if err != nil {
				r.err = err
				return
			}
			b := newBot(int(id))
			r.err = runBot(ctx, wsURL, b, token, r, &fights)
			r.samples = b.samples
			if r.claim.ok {
				r.total = r.claim.end.Sub(start)
			}
		})
	}
	wg.Wait()
	fmt.Printf("机器人=%d 登录并发=%d 实际用时=%v 战斗阶段同时在线峰值=%d\n", n, parallel, time.Since(start), fights.peak)
	return report(results)
}
