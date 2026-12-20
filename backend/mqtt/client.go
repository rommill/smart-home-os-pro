package mqtt

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"smart-home/api"
	"smart-home/metrics"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

// TelemetryPayload represents incoming sensor metrics from devices
// RU: TelemetryPayload представляет входящие метрики с датчиков устройств
type TelemetryPayload struct {
	DeviceID   string                 `json:"device_id" bson:"device_id"`
	SensorType string                 `json:"sensor_type" bson:"sensor_type"`
	Value      float64                `json:"value" bson:"value"`
	Unit       string                 `json:"unit" bson:"unit"`
	Timestamp  int64                  `json:"timestamp" bson:"timestamp"`
	Metadata   map[string]interface{} `json:"metadata,omitempty" bson:"metadata,omitempty"`
}

type deviceOwnership struct {
	RoomID   int64
	UserID   int64
	RoomName string
}

var (
	mongoCollection *mongo.Collection
	postgresDB      *sql.DB
	wsHub           *api.Hub // RU: Ссылка на WebSocket Hub для адресной доставки данных владельцу
	mqttClient      mqtt.Client
	mqttSubscribed  atomic.Bool
)

func resolveDeviceOwnership(ctx context.Context, db *sql.DB, deviceID string) (deviceOwnership, error) {
	var own deviceOwnership
	err := db.QueryRowContext(
		ctx,
		`SELECT d.room_id, d.user_id, r.name
		 FROM devices d
		 JOIN rooms r ON r.id = d.room_id
		 WHERE d.device_id = $1`,
		deviceID,
	).Scan(&own.RoomID, &own.UserID, &own.RoomName)
	return own, err
}

func extractTopicRoomName(topic string) string {
	parts := strings.Split(topic, "/")
	if len(parts) >= 2 && parts[1] != "" && parts[1] != "+" {
		return parts[1]
	}
	return ""
}

func insertTelemetryMongo(ctx context.Context, coll *mongo.Collection, payload TelemetryPayload, roomID int64) error {
	doc := bson.M{
		"device_id":   payload.DeviceID,
		"sensor_type": payload.SensorType,
		"value":       payload.Value,
		"unit":        payload.Unit,
		"timestamp":   primitive.NewDateTimeFromTime(time.Unix(payload.Timestamp, 0)),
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

func updateRoomTemperaturePG(ctx context.Context, db *sql.DB, own deviceOwnership, value float64) error {
	tempStr := fmt.Sprintf("%.1f", value)
	query := `
		UPDATE rooms
		SET temperature = $1, last_update = NOW()
		WHERE id = $2 AND user_id = $3
	`
	res, err := db.ExecContext(ctx, query, tempStr, own.RoomID, own.UserID)
	if err != nil {
		return err
	}

	if rows, err := res.RowsAffected(); err == nil && rows > 0 {
		log.Printf("🔄 [Postgres] Updated room id=%d (%s) temperature to %s°C for user_id=%d",
			own.RoomID, own.RoomName, tempStr, own.UserID)
	}
	return nil
}

var messagePubHandler mqtt.MessageHandler = func(client mqtt.Client, msg mqtt.Message) {
	var payload TelemetryPayload
	if err := json.Unmarshal(msg.Payload(), &payload); err != nil {
		log.Printf("⚠️ [MQTT Error] Failed to parse payload from topic %s: %v", msg.Topic(), err)
		return
	}

	if strings.TrimSpace(payload.DeviceID) == "" {
		log.Printf("⚠️ [MQTT Dropped] Missing device_id in topic %s", msg.Topic())
		return
	}

	if payload.Timestamp == 0 {
		payload.Timestamp = time.Now().Unix()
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

	metricRoomLabel := topicRoomName
	if hasOwner && own.RoomName != "" {
		metricRoomLabel = own.RoomName
	}
	if metricRoomLabel == "" {
		metricRoomLabel = "Unknown"
	}

	// 0. Обновление Prometheus-метрики для Grafana
	metrics.ProcessedTelemetryTotal.Inc()

	if payload.SensorType == "temperature" {
		metrics.RoomTemperature.WithLabelValues(metricRoomLabel).Set(payload.Value)
	} else if payload.SensorType == "humidity" {
		metrics.RoomHumidity.WithLabelValues(metricRoomLabel).Set(payload.Value)
	}

	// 1. Сохранение сырой телеметрии в MongoDB в едином формате (DateTime)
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

	// 2. Обновление текущего состояния комнаты строго по room_id + user_id
	if postgresDB != nil && hasOwner && payload.SensorType == "temperature" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := updateRoomTemperaturePG(ctx, postgresDB, own, payload.Value)
		cancel()

		if err != nil {
			log.Printf("❌ [Postgres Error] Failed to update room id=%d: %v", own.RoomID, err)
		}
	}

	// 3. Адресная отправка телеметрии только владельцу устройства/комнаты по WebSocket
	if wsHub != nil {
		if hasOwner && own.UserID > 0 {
			wsHub.SendToUser(fmt.Sprintf("%d", own.UserID), payload)
			log.Printf("🔒 [WebSocket Targeted] Sent live metric for device %s to user_id=%d", payload.DeviceID, own.UserID)
		} else {
			log.Printf("⛔ [WebSocket Skipped] Dropped live metric for device %s (no verified owner)", payload.DeviceID)
		}
	}
}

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

var connectLostHandler mqtt.ConnectionLostHandler = func(client mqtt.Client, err error) {
	mqttSubscribed.Store(false)
	log.Printf("⚠️ [MQTT Warning] Connection lost: %v", err)
}

// IsConnected returns whether the MQTT client is currently connected to the broker.
func IsConnected() bool {
	return mqttClient != nil && mqttClient.IsConnected()
}

// IsSubscribed returns whether the telemetry topic subscription is currently active.
func IsSubscribed() bool {
	return mqttSubscribed.Load()
}

// IsReady returns true only when connected to the broker and subscribed to telemetry.
func IsReady() bool {
	return IsConnected() && IsSubscribed()
}

// InitMQTT принимает параметры для Mongo, Postgres и WebSocket Hub
func InitMQTT(coll *mongo.Collection, db *sql.DB, hub *api.Hub) mqtt.Client {
	mongoCollection = coll
	postgresDB = db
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