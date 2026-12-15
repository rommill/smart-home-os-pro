package mqtt

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"smart-home/api"
	"smart-home/metrics"

	mqtt "github.com/eclipse/paho.mqtt.golang"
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

var messagePubHandler mqtt.MessageHandler = func(client mqtt.Client, msg mqtt.Message) {
	var payload TelemetryPayload
	err := json.Unmarshal(msg.Payload(), &payload)
	if err != nil {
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

	parts := strings.Split(msg.Topic(), "/")
	topicRoomName := ""
	if len(parts) >= 2 && parts[1] != "" && parts[1] != "+" {
		topicRoomName = parts[1]
	}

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

	// 1. Сохранение сырой телеметрии в MongoDB (история)
	if mongoCollection != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := mongoCollection.InsertOne(ctx, payload)
		cancel()

		if err != nil {
			log.Printf("❌ [MongoDB Error] Failed to insert telemetry: %v", err)
		} else {
			log.Printf("💾 [MongoDB] Ingested telemetry for device: %s", payload.DeviceID)
		}
	}

	// 2. Обновление текущего состояния комнаты строго по room_id + user_id
	if postgresDB != nil && hasOwner && payload.SensorType == "temperature" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		tempStr := fmt.Sprintf("%.1f", payload.Value)
		query := `
			UPDATE rooms
			SET temperature = $1, last_update = NOW()
			WHERE id = $2 AND user_id = $3
		`
		res, err := postgresDB.ExecContext(ctx, query, tempStr, own.RoomID, own.UserID)
		cancel()

		if err != nil {
			log.Printf("❌ [Postgres Error] Failed to update room id=%d: %v", own.RoomID, err)
		} else {
			rows, _ := res.RowsAffected()
			if rows > 0 {
				log.Printf("🔄 [Postgres] Updated room id=%d (%s) temperature to %s°C for user_id=%d",
					own.RoomID, own.RoomName, tempStr, own.UserID)
			}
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
		log.Printf("❌ [MQTT Error] Failed to subscribe to topic %s: %v", topic, token.Error())
	} else {
		log.Printf("🎧 [MQTT] Subscribed to topic pattern: %s", topic)
	}
}

var connectLostHandler mqtt.ConnectionLostHandler = func(client mqtt.Client, err error) {
	log.Printf("⚠️ [MQTT Warning] Connection lost: %v", err)
}

// IsConnected returns whether the MQTT client is currently connected to the broker
func IsConnected() bool {
	return mqttClient != nil && mqttClient.IsConnected()
}

// InitMQTT принимает параметры для Mongo, Postgres и WebSocket Hub
func InitMQTT(coll *mongo.Collection, db *sql.DB, hub *api.Hub) mqtt.Client {
	mongoCollection = coll
	postgresDB = db
	wsHub = hub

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
		log.Printf("❌ [MQTT Error] Failed to connect: %v", token.Error())
	}

	return client
}