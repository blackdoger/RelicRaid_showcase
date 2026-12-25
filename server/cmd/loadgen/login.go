package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

const httpBase = "http://127.0.0.1:19000"
const wsURL = "ws://127.0.0.1:19000/ws"

// 只向本机压测实例提交 seed 账号，拒绝重定向。
func ready(ctx context.Context, client *http.Client) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpBase+"/loadtest/ready", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return errors.New("不是压测实例，请检查服务端 RELICRAID_DSN")
	}
	return nil
}

func login(ctx context.Context, client *http.Client, loginURL, username, password string) (int64, string, error) {
	data, err := json.Marshal(map[string]string{"username": username, "password": password})
	if err != nil {
		return 0, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, loginURL, bytes.NewReader(data))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil {
		return 0, "", err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("login HTTP %d", resp.StatusCode)
	}
	var reply struct {
		PlayerID int64  `json:"player_id"`
		Token    string `json:"token"`
	}
	if len(body) > 4096 || json.Unmarshal(body, &reply) != nil || reply.PlayerID <= 0 || reply.Token == "" {
		return 0, "", errors.New("invalid login response")
	}
	return reply.PlayerID, reply.Token, nil
}
