package auth

import (
	"context"
	"database/sql"
	"errors"

	"github.com/go-sql-driver/mysql"
	"golang.org/x/crypto/bcrypt"
)

var ErrUserNameTaken = errors.New("username already taken")

func CreateAccount(ctx context.Context, db *sql.DB, username, passwordHash string) (int64, error) {
	result, err := db.ExecContext(ctx, "INSERT INTO accounts (username, password_hash) VALUES (?, ?)", username, passwordHash)
	if err != nil {
		var mysqlErr *mysql.MySQLError
		if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
			return 0, ErrUserNameTaken
		}
		return 0, err
	}
	playerID, errLst := result.LastInsertId()
	if errLst != nil {
		return 0, errLst
	}
	return playerID, nil
}
func HashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}
func VerifyPassword(passwordHash, password string) error {
	return bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(password))
}
