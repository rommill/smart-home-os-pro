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

var (
	mongoCollection *mongo.Collection
	postgresDB      *sql.DB
	wsHub           *api.Hub // RU: Ссылка на WebSocket Hub для адресной доставки данных владельцу
	mqttClient      mqtt.Client
)

var messagePubHandler mqtt.MessageHandler = func(client mqtt.Client, msg mqtt.Message) {
	var payload TelemetryPayload
	err := json.Unmarshal(msg.Payload(), &payload)
	if err != nil {
		log.Printf("⚠️ [MQTT Error] Failed to parse payload from topic %s: %v", msg.Topic(), err)
		return
	}

	if payload.Timestamp == 0 {
		payload.Timestamp = time.Now().Unix()
	}

	log.Printf("📡 [MQTT Received] Topic: %s | Device: %s | %s: %.2f %s",
		msg.Topic(), payload.DeviceID, payload.SensorType, payload.Value, payload.Unit)

	// Извлекаем имя комнаты из топика (например, "home/Bedroom/telemetry" -> "Bedroom")
	// EN: Extract room name from topic "home/Bedroom/telemetry"
	parts := strings.Split(msg.Topic(), "/")
	roomName := "Unknown"
	if len(parts) >= 2 {
		roomName = parts[1]
	}

	// 0. Обновление Prometheus-метрики для Grafana
	// EN: 0. Update Prometheus metrics for Grafana dashboard
	metrics.ProcessedTelemetryTotal.Inc()

	if payload.SensorType == "temperature" {
		metrics.RoomTemperature.WithLabelValues(roomName).Set(payload.Value)
	} else if payload.SensorType == "humidity" {
		metrics.RoomHumidity.WithLabelValues(roomName).Set(payload.Value)
	}

	// 1. Сохранение сырой телеметрии в MongoDB (история)
	// EN: 1. Save raw telemetry to MongoDB (history)
	if mongoCollection != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err := mongoCollection.InsertOne(ctx, payload)
		if err != nil {
			log.Printf("❌ [MongoDB Error] Failed to insert telemetry: %v", err)
		} else {
			log.Printf("💾 [MongoDB] Ingested telemetry for device: %s", payload.DeviceID)
		}
	}

	// 2. Обновление текущего состояния комнаты в PostgreSQL (для фронтенда)
	// EN: 2. Update current room state in PostgreSQL (for frontend)
	if postgresDB != nil && payload.SensorType == "temperature" && roomName != "Unknown" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		tempStr := fmt.Sprintf("%.1f", payload.Value)
		query := `
			UPDATE rooms
			SET temperature = $1, last_update = NOW()
			WHERE name = $2
		`
		res, err := postgresDB.ExecContext(ctx, query, tempStr, roomName)
		if err != nil {
			log.Printf("❌ [Postgres Error] Failed to update room %s: %v", roomName, err)
		} else {
			rows, _ := res.RowsAffected()
			if rows > 0 {
				log.Printf("🔄 [Postgres] Updated %s temperature to %s°C", roomName, tempStr)
			}
		}
	}

	// 3. Адресная отправка телеметрии только владельцу комнаты по WebSocket
	// EN: 3. Deliver telemetry only to the room owner over WebSocket
	if wsHub != nil {
		var ownerID sql.NullInt64
		if postgresDB != nil && roomName != "Unknown" {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			err := postgresDB.QueryRowContext(
				ctx,
				`SELECT user_id FROM rooms WHERE name = $1 LIMIT 1`,
				roomName,
			).Scan(&ownerID)
			if err != nil {
				log.Printf("⚠️ [MQTT] Owner lookup failed for room %s: %v", roomName, err)
			}
		}

		if ownerID.Valid {
			wsHub.SendToUser(fmt.Sprintf("%d", ownerID.Int64), payload)
			log.Printf("🔒 [WebSocket Targeted] Sent live metric for device %s to user_id=%d", payload.DeviceID, ownerID.Int64)
		} else {
			log.Printf("⛔ [WebSocket Skipped] Dropped live metric for device %s (room=%s has no valid owner)", payload.DeviceID, roomName)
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
// RU: IsConnected возвращает актуальное состояние подключения к MQTT-брокеру
func IsConnected() bool {
	return mqttClient != nil && mqttClient.IsConnected()
}

// InitMQTT принимает параметры для Mongo, Postgres и WebSocket Hub
// EN: InitMQTT accepts parameters for Mongo, Postgres, and WebSocket Hub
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
