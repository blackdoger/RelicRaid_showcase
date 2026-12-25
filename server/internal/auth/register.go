package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"

	"golang.org/x/crypto/bcrypt"
)

var ErrInvalidUsername = errors.New("invalid username")
var ErrInvalidPassword = errors.New("invalid password")
var ErrInvalidCredentials = errors.New("invalid credentials")

func Register(ctx context.Context, username, password string, db *sql.DB) (int64, error) {
	if !ValidateUsername(username) {
		return 0, ErrInvalidUsername
	}
	if !ValidatePassword(password) {
		return 0, ErrInvalidPassword
	}
	var hash string
	errHash := passwords.run(ctx, func() error {
		var err error
		hash, err = HashPassword(password)
		return err
	})
	if errHash != nil {
		return 0, errHash
	}
	return CreateAccount(ctx, db, username, hash)
}
func writeJSON(w http.ResponseWriter, data any, status int) {
	encoder := json.NewEncoder(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	errEncode := encoder.Encode(data)
	if errEncode != nil {
		log.Println("writeJson: encode error:", errEncode)
	}
}
func RegisterHandler(db *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		decoder := json.NewDecoder(r.Body)
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		var resp struct {
			PlayerID int64  `json:"player_id,omitempty"`
			Err      string `json:"error,omitempty"`
		}
		err := decoder.Decode(&req)
		if err != nil {
			log.Println(err)
			resp.Err = "invalid_request"
			writeJSON(w, resp, http.StatusBadRequest)
			return
		}
		errDouble := decoder.Decode(&struct{}{})
		if errDouble != io.EOF {
			log.Println("invalid_request")
			resp.Err = "invalid_request"
			writeJSON(w, resp, http.StatusBadRequest)
			return
		}
		playerID, errRegister := Register(r.Context(), req.Username, req.Password, db)
		if errRegister != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(errRegister, ErrBusy):
				status = http.StatusServiceUnavailable
				resp.Err = "server_busy"
			case errors.Is(errRegister, ErrInvalidUsername):
				status = http.StatusBadRequest
				resp.Err = "invalid_username"
			case errors.Is(errRegister, ErrInvalidPassword):
				status = http.StatusBadRequest
				resp.Err = "invalid_password"
			case errors.Is(errRegister, ErrUserNameTaken):
				status = http.StatusConflict
				resp.Err = "username_taken"
			default:
				log.Println(errRegister)
				resp.Err = "internal_error"
			}
			writeJSON(w, resp, status)
			return
		}
		resp.PlayerID = playerID
		writeJSON(w, resp, http.StatusCreated)
	})
}
func FindAccount(ctx context.Context, username string, db *sql.DB) (int64, string, error) {
	var playerID int64
	var passwordHash string
	errQ := db.QueryRowContext(ctx, "SELECT player_id,password_hash FROM accounts WHERE username = ?", username).Scan(&playerID, &passwordHash)
	if errQ != nil {
		log.Printf("database query error:%v", errQ)
		if errors.Is(errQ, sql.ErrNoRows) {
			return 0, "", ErrInvalidCredentials
		}
		return 0, "", fmt.Errorf("find account: %w", errQ)
	}
	return playerID, passwordHash, nil
}
func Authenticate(ctx context.Context, username, password string, db *sql.DB) (int64, error) {
	if !ValidateUsername(username) {
		return 0, ErrInvalidCredentials
	}
	if !ValidatePassword(password) {
		return 0, ErrInvalidCredentials
	}
	playerID, passwordHash, errLogin := FindAccount(ctx, username, db)
	if errLogin != nil {
		return 0, errLogin
	}
	err := passwords.run(ctx, func() error { return VerifyPassword(passwordHash, password) })
	if err != nil {
		if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
			return 0, ErrInvalidCredentials
		}
		return 0, fmt.Errorf("verify password: %w", err)
	}
	return playerID, nil
}
