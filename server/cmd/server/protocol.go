package main

import (
	"encoding/json"
	"errors"
	"log"
	"relicraid/internal/protocol"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

var ErrMissingRoomID = errors.New("missing room")
var ErrRoomNotFound = errors.New("room not found")
var ErrBadRequest = errors.New("bad request")

var InternalError = errors.New("internal error")

var ErrRoomForbidden = errors.New("room forbidden")

func writeWsJson(conn *websocket.Conn, resp protocol.ResponseJson) error {
	errSet := conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if errSet != nil {
		log.Println("writeWsJson deadline setting error:", errSet)
		return errSet
	}
	res, errMarshal := json.Marshal(resp)
	if errMarshal != nil {
		log.Println("writeWsJson marshal error:", errMarshal)
		return errMarshal
	}
	errWrite := conn.WriteMessage(websocket.TextMessage, res)
	if errWrite != nil {
		log.Println("writeWsJson write error:", errWrite)
		return errWrite
	}
	return nil
}

func readWsJson(conn *websocket.Conn) (protocol.RequestJson, error) {
	typ, data, errRead := conn.ReadMessage()
	if errRead != nil {
		log.Println("readWsJson read error:", errRead)
		return protocol.RequestJson{}, errRead
	}
	if typ != websocket.TextMessage {
		return protocol.RequestJson{}, ErrBadRequest
	}
	if !utf8.Valid(data) {
		log.Println("readWsJson invalid utf8")
		return protocol.RequestJson{}, ErrBadRequest
	}

	var resp protocol.RequestJson
	errUnmarshal := json.Unmarshal(data, &resp)
	if errUnmarshal != nil {
		log.Println("readWsJson unmarshal error:", errUnmarshal)
		return protocol.RequestJson{}, ErrBadRequest
	}
	if resp.Type == "" {
		log.Println("readWsJson unknown type:", resp.Type)
		return protocol.RequestJson{}, ErrBadRequest
	}
	return resp, nil
}
