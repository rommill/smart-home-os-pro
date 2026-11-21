package api

import (
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	writeWait  = 10 * time.Second
	pongWait   = 60 * time.Second
	pingPeriod = (pongWait * 9) / 10
)

type Client struct {
	hub       *Hub
	conn      *websocket.Conn
	send      chan []byte
	closeOnce sync.Once
	UserID    string
	Username  string
	Role      string
}

func (c *Client) closeSend() {
	c.closeOnce.Do(func() {
		close(c.send)
	})
}

func extractWSToken(r *http.Request) (token string, selectedProtocol string) {
	// 1. Заголовок Authorization: Bearer <token>
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		parts := strings.SplitN(auth, " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			return strings.TrimSpace(parts[1]), ""
		}
	}

	// 2. Заголовок Sec-WebSocket-Protocol: bearer, <token>
	if protoHeader := r.Header.Get("Sec-WebSocket-Protocol"); protoHeader != "" {
		protocols := strings.Split(protoHeader, ",")
		if len(protocols) >= 2 && strings.EqualFold(strings.TrimSpace(protocols[0]), "bearer") {
			return strings.TrimSpace(protocols[1]), "bearer"
		}
	}

	// 3. Query-параметр ?token=<token> (для стандартного браузерного WebSocket)
	return strings.TrimSpace(r.URL.Query().Get("token")), ""
}

func ServeWS(hub *Hub, w http.ResponseWriter, r *http.Request) {
	tokenString, selectedProtocol := extractWSToken(r)
	claims, err := ValidateJWT(tokenString)
	if err != nil {
		log.Printf("[WS] Отклонено неавторизованное подключение с %s: %v", r.RemoteAddr, err)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var responseHeader http.Header
	if selectedProtocol != "" {
		responseHeader = http.Header{"Sec-WebSocket-Protocol": []string{selectedProtocol}}
	}

	conn, err := upgrader.Upgrade(w, r, responseHeader)
	if err != nil {
		log.Printf("[WS] Ошибка Upgrade соединения для user_id=%s: %v", claims.UserID, err)
		return
	}

	client := &Client{
		hub:      hub,
		conn:     conn,
		send:     make(chan []byte, 256),
		UserID:   claims.UserID,
		Username: claims.Username,
		Role:     claims.Role,
	}
	client.hub.register <- client

	go client.writePump()
	go client.readPump()
}

func (c *Client) readPump() {
	defer func() {
		c.hub.unregister <- c
		_ = c.conn.Close()
	}()

	c.conn.SetReadLimit(512)
	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		_, _, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				log.Printf("[WS] Read error (user_id=%s): %v", c.UserID, err)
			}
			break
		}
	}
}

func (c *Client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		_ = c.conn.Close()
	}()

	for {
		select {
		case message, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}

			w, err := c.conn.NextWriter(websocket.TextMessage)
			if err != nil {
				return
			}
			_, _ = w.Write(message)

			if err := w.Close(); err != nil {
				return
			}

		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}