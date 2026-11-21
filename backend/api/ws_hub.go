package api

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/gorilla/websocket"
)

const maxConnectionsPerUser = 5

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin == "" {
			// Не-браузерные клиенты без Origin допускаются, авторизация проверяется по JWT.
			return true
		}

		allowedEnv := os.Getenv("ALLOWED_ORIGIN")
		for _, item := range strings.Split(allowedEnv, ",") {
			if strings.TrimSpace(item) == origin {
				return true
			}
		}

		log.Printf("[WS] Отклонён запрос с запрещённого Origin: %s", origin)
		return false
	},
}

// BroadcastEvent описывает событие, которое при необходимости можно адресовать конкретному пользователю или роли.
type BroadcastEvent struct {
	TargetUserID string      `json:"-"`
	TargetRole   string      `json:"-"`
	Payload      interface{} `json:"payload"`
}

type Hub struct {
	clients    map[*Client]bool
	broadcast  chan []byte
	targeted   chan BroadcastEvent
	register   chan *Client
	unregister chan *Client
	mu         sync.Mutex
}

func NewHub() *Hub {
	return &Hub{
		clients:    make(map[*Client]bool),
		broadcast:  make(chan []byte, 256),
		targeted:   make(chan BroadcastEvent, 256),
		register:   make(chan *Client),
		unregister: make(chan *Client),
	}
}

func (h *Hub) countUserConnectionsLocked(userID string) int {
	count := 0
	for c := range h.clients {
		if c.UserID == userID {
			count++
		}
	}
	return count
}

func (h *Hub) deliverToClientLocked(client *Client, message []byte) {
	select {
	case client.send <- message:
	default:
		client.closeSend()
		delete(h.clients, client)
		_ = client.conn.Close()
		log.Printf("[WS] Клиент user_id=%s отключён из-за переполнения буфера отправки", client.UserID)
	}
}

func (h *Hub) Run() {
	for {
		select {
		case client := <-h.register:
			h.mu.Lock()
			if h.countUserConnectionsLocked(client.UserID) >= maxConnectionsPerUser {
				h.mu.Unlock()
				log.Printf("[WS] Превышен лимит подключений (%d) для user_id=%s", maxConnectionsPerUser, client.UserID)
				client.closeSend()
				_ = client.conn.Close()
				continue
			}
			h.clients[client] = true
			total := len(h.clients)
			h.mu.Unlock()
			log.Printf("[WS] Подключён user_id=%s (role=%s, всего клиентов=%d)", client.UserID, client.Role, total)

		case client := <-h.unregister:
			h.mu.Lock()
			if _, ok := h.clients[client]; ok {
				delete(h.clients, client)
				client.closeSend()
				log.Printf("[WS] Отключён user_id=%s (осталось клиентов=%d)", client.UserID, len(h.clients))
			}
			h.mu.Unlock()

		case message := <-h.broadcast:
			h.mu.Lock()
			for client := range h.clients {
				h.deliverToClientLocked(client, message)
			}
			h.mu.Unlock()

		case event := <-h.targeted:
			raw, err := json.Marshal(event.Payload)
			if err != nil {
				log.Printf("[WS] Ошибка маршалинга адресного события: %v", err)
				continue
			}

			h.mu.Lock()
			for client := range h.clients {
				if event.TargetUserID != "" && client.UserID != event.TargetUserID {
					continue
				}
				if event.TargetRole != "" && client.Role != event.TargetRole && client.Role != "admin" {
					continue
				}
				h.deliverToClientLocked(client, raw)
			}
			h.mu.Unlock()
		}
	}
}

// BroadcastTelemetry отправляет телеметрию подключённым авторизованным клиентам.
func (h *Hub) BroadcastTelemetry(data interface{}) {
	bytes, err := json.Marshal(data)
	if err != nil {
		log.Printf("[WS] Ошибка маршалинга данных: %v", err)
		return
	}
	h.broadcast <- bytes
}

// SendToUser отправляет сообщение только активным соединениям конкретного пользователя.
func (h *Hub) SendToUser(userID string, data interface{}) {
	if strings.TrimSpace(userID) == "" {
		return
	}
	h.targeted <- BroadcastEvent{
		TargetUserID: userID,
		Payload:      data,
	}
}