package mqtt

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"smart-home/api"
	"smart-home/db"
	"smart-home/metrics"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

// RU: TelemetryPayload представляет входящие метрики от датчиков устройств
// EN: TelemetryPayload represents incoming sensor metrics from devices
type TelemetryPayload struct {
	DeviceID   string                 `json:"device_id" bson:"device_id"`
	SensorType string                 `json:"sensor_type" bson:"sensor_type"`
	Value      float64                `json:"value" bson:"value"`
	Unit       string                 `json:"unit" bson:"unit"`
	Timestamp  int64                  `json:"timestamp" bson:"timestamp"`
	Metadata   map[string]interface{} `json:"metadata,omitempty" bson:"metadata,omitempty"`
}

// RU: deviceOwnership хранит привязку устройства к комнате и владельцу
// EN: deviceOwnership stores room and owner bindings for a device
type deviceOwnership struct {
	RoomID   int64
	UserID   int64
	RoomName string
}

var (
	mongoCollection *mongo.Collection
	postgresDB      *sql.DB
	wsHub           *api.Hub // RU: Ссылка на WebSocket Hub для адресной доставки данных владельцу / EN: WebSocket Hub for targeted delivery
	mqttClient      mqtt.Client
	mqttSubscribed  atomic.Bool
)

// RU: Проверяет принадлежность устройства комнате и пользователю в PostgreSQL
// EN: Resolves device ownership (room, owner, room name) from PostgreSQL
func resolveDeviceOwnership(ctx context.Context, pg *sql.DB, deviceID string) (deviceOwnership, error) {
	var own deviceOwnership
	err := pg.QueryRowContext(
		ctx,
		`SELECT d.room_id, d.user_id, r.name
		 FROM devices d
		 JOIN rooms r ON r.id = d.room_id
		 WHERE d.device_id = $1`,
		deviceID,
	).Scan(&own.RoomID, &own.UserID, &own.RoomName)
	return own, err
}

// RU: Извлекает имя комнаты из MQTT-топика формата home/<room>/telemetry
// EN: Extracts the room name from an MQTT topic matching home/<room>/telemetry
func extractTopicRoomName(topic string) string {
	parts := strings.Split(topic, "/")
	if len(parts) >= 2 && parts[1] != "" && parts[1] != "+" {
		return parts[1]
	}
	return ""
}

// RU: Формирует детерминированный ключ идемпотентности для MQTT-сообщения
// EN: Builds a deterministic idempotency key for an MQTT telemetry payload
func buildMQTTDedupKey(topic string, payload TelemetryPayload) string {
	deviceID := strings.TrimSpace(payload.DeviceID)
	raw := fmt.Sprintf("mqtt|%s|%s|%s|%.4f|%s|%d",
		topic, deviceID, payload.SensorType, payload.Value, payload.Unit, payload.Timestamp)
	sum := sha256.Sum256([]byte(raw))
	return "mqtt:" + deviceID + ":" + hex.EncodeToString(sum[:12])
}

// RU: Вставляет сырую телеметрию в MongoDB в едином UTC-формате
// EN: Inserts raw telemetry into MongoDB with a normalized UTC timestamp
func insertTelemetryMongo(ctx context.Context, coll *mongo.Collection, payload TelemetryPayload, roomID int64) error {
	doc := bson.M{
		"device_id":   payload.DeviceID,
		"sensor_type": payload.SensorType,
		"value":       payload.Value,
		"unit":        payload.Unit,
		"timestamp":   primitive.NewDateTimeFromTime(time.Unix(payload.Timestamp, 0).UTC()),
	}
	if roomID > 0 {
		doc["room_id"] = roomID
	}
	if len(payload.Metadata) > 0 {
		doc["metadata"] = payload.Metadata
	}

	_, err := coll.InsertOne(ctx, doc)
	return err
}

// RU: Обновляет температуру комнаты в PostgreSQL с проверкой user_id
// EN: Updates the room temperature in PostgreSQL scoped by room_id and user_id
func updateRoomTemperaturePG(ctx context.Context, pg *sql.DB, own deviceOwnership, value float64) error {
	tempStr := fmt.Sprintf("%.1f", value)
	query := `
		UPDATE rooms
		SET temperature = $1, last_update = NOW()
		WHERE id = $2 AND user_id = $3
	`
	res, err := pg.ExecContext(ctx, query, tempStr, own.RoomID, own.UserID)
	if err != nil {
		return err
	}

	if rows, err := res.RowsAffected(); err == nil && rows > 0 {
		log.Printf("🔄 [Postgres] Updated room id=%d (%s) temperature to %s°C for user_id=%d",
			own.RoomID, own.RoomName, tempStr, own.UserID)
	}
	return nil
}

// RU: Обработчик входящих MQTT-сообщений с проверкой владения, дедупликацией и рассылкой
// EN: MQTT message handler enforcing ownership checks, deduplication, persistence, and WS fan-out
var messagePubHandler mqtt.MessageHandler = func(client mqtt.Client, msg mqtt.Message) {
	var payload TelemetryPayload
	if err := json.Unmarshal(msg.Payload(), &payload); err != nil {
		log.Printf("⚠️ [MQTT Error] Failed to parse payload from topic %s: %v", msg.Topic(), err)
		return
	}

	payload.DeviceID = strings.TrimSpace(payload.DeviceID)
	if payload.DeviceID == "" {
		log.Printf("⚠️ [MQTT Dropped] Missing device_id in topic %s", msg.Topic())
		return
	}

	if payload.Timestamp == 0 {
		payload.Timestamp = time.Now().UTC().Unix()
	}

	log.Printf("📡 [MQTT Received] Topic: %s | Device: %s | %s: %.2f %s",
		msg.Topic(), payload.DeviceID, payload.SensorType, payload.Value, payload.Unit)

	topicRoomName := extractTopicRoomName(msg.Topic())

	var (
		own      deviceOwnership
		hasOwner bool
	)

	if postgresDB != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		resolved, err := resolveDeviceOwnership(ctx, postgresDB, payload.DeviceID)
		cancel()

		if err != nil {
			log.Printf("⛔ [MQTT Ownership Denied] Unknown or unbound device_id=%s (topic=%s): %v",
				payload.DeviceID, msg.Topic(), err)
			return
		}

		if topicRoomName != "" && !strings.EqualFold(topicRoomName, resolved.RoomName) {
			log.Printf("⛔ [MQTT Topic Mismatch] device_id=%s belongs to room=%q (id=%d), got topic room=%q",
				payload.DeviceID, resolved.RoomName, resolved.RoomID, topicRoomName)
			return
		}

		own = resolved
		hasOwner = true
	}

	// RU: Отсекаем дубли/replay до записи в MongoDB, обновления Postgres и отправки в WebSocket
	// EN: Drop duplicates/replays before Mongo insert, Postgres update, and WebSocket broadcast
	if mongoCollection != nil {
		dedupCtx, dedupCancel := context.WithTimeout(context.Background(), 3*time.Second)
		dedupKey := buildMQTTDedupKey(msg.Topic(), payload)
		claimed, err := db.ClaimTelemetryEvent(dedupCtx, mongoCollection.Database(), dedupKey, "mqtt", 24*time.Hour)
		dedupCancel()
		if err != nil {
			log.Printf("❌ [MQTT Dedup Error] Failed to claim event for device=%s: %v", payload.DeviceID, err)
			return
		}
		if !claimed {
			log.Printf("♻️ [MQTT Duplicate Ignored] device=%s topic=%s ts=%d",
				payload.DeviceID, msg.Topic(), payload.Timestamp)
			return
		}
	}

	metricRoomLabel := topicRoomName
	if hasOwner && own.RoomName != "" {
		metricRoomLabel = own.RoomName
	}
	if metricRoomLabel == "" {
		metricRoomLabel = "Unknown"
	}

	// RU: 0. Обновление Prometheus-метрик для Grafana
	// EN: 0. Update Prometheus metrics for Grafana
	metrics.ProcessedTelemetryTotal.Inc()

	if payload.SensorType == "temperature" {
		metrics.RoomTemperature.WithLabelValues(metricRoomLabel).Set(payload.Value)
	} else if payload.SensorType == "humidity" {
		metrics.RoomHumidity.WithLabelValues(metricRoomLabel).Set(payload.Value)
	}

	// RU: 1. Сохранение сырой телеметрии в MongoDB в едином формате (DateTime)
	// EN: 1. Persist raw telemetry in MongoDB using a unified UTC DateTime format
	if mongoCollection != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := insertTelemetryMongo(ctx, mongoCollection, payload, own.RoomID)
		cancel()

		if err != nil {
			log.Printf("❌ [MongoDB Error] Failed to insert telemetry: %v", err)
		} else {
			log.Printf("💾 [MongoDB] Ingested telemetry for device: %s (room_id=%d)", payload.DeviceID, own.RoomID)
		}
	}

	// RU: 2. Обновление текущего состояния комнаты строго по room_id + user_id
	// EN: 2. Update current room temperature strictly by room_id and user_id
	if postgresDB != nil && hasOwner && payload.SensorType == "temperature" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := updateRoomTemperaturePG(ctx, postgresDB, own, payload.Value)
		cancel()

		if err != nil {
			log.Printf("❌ [Postgres Error] Failed to update room id=%d: %v", own.RoomID, err)
		}
	}

	// RU: 3. Адресная отправка телеметрии только владельцу устройства/комнаты по WebSocket
	// EN: 3. Targeted WebSocket delivery exclusively to the verified device/room owner
	if wsHub != nil {
		if hasOwner && own.UserID > 0 {
			wsHub.SendToUser(fmt.Sprintf("%d", own.UserID), payload)
			log.Printf("🔒 [WebSocket Targeted] Sent live metric for device %s to user_id=%d", payload.DeviceID, own.UserID)
		} else {
			log.Printf("⛔ [WebSocket Skipped] Dropped live metric for device %s (no verified owner)", payload.DeviceID)
		}
	}
}

// RU: Обработчик успешного подключения к MQTT-брокеру и подписки на топик телеметрии
// EN: Callback on MQTT broker connection that subscribes to the telemetry topic pattern
var connectHandler mqtt.OnConnectHandler = func(client mqtt.Client) {
	log.Println("✅ [MQTT] Successfully connected to broker!")

	topic := "home/+/telemetry"
	token := client.Subscribe(topic, 1, messagePubHandler)
	token.Wait()
	if token.Error() != nil {
		mqttSubscribed.Store(false)
		log.Printf("❌ [MQTT Error] Failed to subscribe to topic %s: %v", topic, token.Error())
	} else {
		mqttSubscribed.Store(true)
		log.Printf("🎧 [MQTT] Subscribed to topic pattern: %s", topic)
	}
}

// RU: Обработчик потери соединения с MQTT-брокером
// EN: Callback triggered when connection to the MQTT broker is lost
var connectLostHandler mqtt.ConnectionLostHandler = func(client mqtt.Client, err error) {
	mqttSubscribed.Store(false)
	log.Printf("⚠️ [MQTT Warning] Connection lost: %v", err)
}

// RU: IsConnected возвращает true, если MQTT-клиент подключён к брокеру
// EN: IsConnected returns whether the MQTT client is currently connected to the broker
func IsConnected() bool {
	return mqttClient != nil && mqttClient.IsConnected()
}

// RU: IsSubscribed возвращает true, если активна подписка на топик телеметрии
// EN: IsSubscribed returns whether the telemetry topic subscription is currently active
func IsSubscribed() bool {
	return mqttSubscribed.Load()
}

// RU: IsReady возвращает true только при подключении и активной подписке
// EN: IsReady returns true only when connected to the broker and subscribed to telemetry
func IsReady() bool {
	return IsConnected() && IsSubscribed()
}

// RU: InitMQTT инициализирует MQTT-клиент с подключениями к MongoDB, PostgreSQL и WebSocket Hub
// EN: InitMQTT initializes the MQTT client wired to MongoDB, PostgreSQL, and the WebSocket Hub
func InitMQTT(coll *mongo.Collection, pg *sql.DB, hub *api.Hub) mqtt.Client {
	mongoCollection = coll
	postgresDB = pg
	wsHub = hub
	mqttSubscribed.Store(false)

	brokerURL := os.Getenv("MQTT_BROKER")
	if brokerURL == "" {
		brokerURL = os.Getenv("MQTT_BROKER_URL")
	}
	if brokerURL == "" {
		brokerURL = "tcp://broker:1883"
	}

	opts := mqtt.NewClientOptions()
	opts.AddBroker(brokerURL)

	clientID := fmt.Sprintf("smart_home_go_engine_%d", time.Now().UnixNano())
	opts.SetClientID(clientID)

	if user := os.Getenv("MQTT_USER"); user != "" {
		opts.SetUsername(user)
	}
	if pass := os.Getenv("MQTT_PASSWORD"); pass != "" {
		opts.SetPassword(pass)
	}

	opts.SetOnConnectHandler(connectHandler)
	opts.SetConnectionLostHandler(connectLostHandler)
	opts.SetKeepAlive(60 * time.Second)
	opts.SetPingTimeout(10 * time.Second)
	opts.SetAutoReconnect(true)

	client := mqtt.NewClient(opts)
	mqttClient = client
	if token := client.Connect(); token.Wait() && token.Error() != nil {
		mqttSubscribed.Store(false)
		log.Printf("❌ [MQTT Error] Failed to connect: %v", token.Error())
	}

	return client
}