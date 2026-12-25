package auth

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"

	"github.com/redis/go-redis/v9"
)

// LoginHandler 一次登录的过程：从请求里解析出username和password
// 调用我们自己写的逻辑进行验证
// 给用户返回验证结果，成功返回token和playerID，失败返回错误
func LoginHandler(db *sql.DB, rdb *redis.Client) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		decoder := json.NewDecoder(r.Body)
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		var resp struct {
			Token    string `json:"token,omitempty"`
			PlayerID int64  `json:"player_id,omitempty"`
			Error    string `json:"error,omitempty"`
		}
		errDecode := decoder.Decode(&req)
		if errDecode != nil {
			resp.Error = "invalid_request"
			log.Printf("decode error:%v", errDecode)
			writeJSON(w, resp, http.StatusBadRequest)
			return
		}
		errDouble := decoder.Decode(&struct{}{})
		if errDouble != io.EOF {
			log.Println("invalid_request")
			resp.Error = "invalid_request"
			writeJSON(w, resp, http.StatusBadRequest)
			return
		}
		username := req.Username
		password := req.Password
		playerID, errLogin := Authenticate(r.Context(), username, password, db)
		if errLogin != nil {
			resp.Error = "internal_error"
			status := http.StatusInternalServerError
			if errors.Is(errLogin, ErrBusy) {
				resp.Error = "server_busy"
				status = http.StatusServiceUnavailable
			} else if errors.Is(errLogin, ErrInvalidCredentials) {
				resp.Error = "invalid_credentials"
				status = http.StatusUnauthorized
			}
			if status == http.StatusInternalServerError {
				log.Printf("login error:%v", errLogin)
			}
			writeJSON(w, resp, status)
			return
		}
		token, errToken := IssueToken(r.Context(), playerID, rdb)
		if errToken != nil {
			resp.Error = "internal_error"
			log.Printf("get token error:%v", errToken)
			writeJSON(w, resp, http.StatusInternalServerError)
			return
		}

		resp.Token = token
		resp.PlayerID = playerID
		writeJSON(w, resp, http.StatusOK)
	})
}
