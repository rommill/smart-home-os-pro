package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"smart-home/db"
	"smart-home/models"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

// RU: Безопасно сравнивает API-ключ клиента с эталонным значением (constant-time)
// EN: Compares client and expected API keys in constant time
func isValidAPIKey(clientKey, expectedKey string) bool {
	if expectedKey == "" || clientKey == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(clientKey), []byte(expectedKey)) == 1
}

// RU: Проверяет обязательные поля и физические диапазоны телеметрии
// EN: Validates required fields and physical bounds of incoming telemetry
func validateTelemetryInput(input models.BLETelemetryInput) error {
	deviceID := strings.TrimSpace(input.DeviceID)
	if deviceID == "" {
		return errors.New("device_id is required")
	}

	if math.IsNaN(input.Temperature) || math.IsInf(input.Temperature, 0) {
		return errors.New("temperature must be a finite number")
	}
	if input.Temperature < -50 || input.Temperature > 120 {
		return errors.New("temperature is out of valid range (-50 to 120)")
	}

	if math.IsNaN(input.Humidity) || math.IsInf(input.Humidity, 0) {
		return errors.New("humidity must be a finite number")
	}
	if input.Humidity < 0 || input.Humidity > 100 {
		return errors.New("humidity is out of valid range (0 to 100)")
	}

	if input.Battery < 0 || input.Battery > 100 {
		return errors.New("battery is out of valid range (0 to 100)")
	}

	return nil
}

// RU: Нормализует метку времени из разных форматов в UTC
// EN: Normalizes heterogeneous timestamp representations into UTC
func normalizeTelemetryTimestamp(raw interface{}) time.Time {
	now := time.Now().UTC()
	switch v := raw.(type) {
	case time.Time:
		if v.IsZero() {
			return now
		}
		return v.UTC()
	case *time.Time:
		if v == nil || v.IsZero() {
			return now
		}
		return v.UTC()
	case int64:
		if v == 0 {
			return now
		}
		if v > 1e12 {
			return time.UnixMilli(v).UTC()
		}
		return time.Unix(v, 0).UTC()
	case float64:
		if v == 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return now
		}
		if v > 1e12 {
			return time.UnixMilli(int64(v)).UTC()
		}
		return time.Unix(int64(v), 0).UTC()
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return now
		}
		if parsed, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return parsed.UTC()
		}
		if parsed, err := time.Parse(time.RFC3339, s); err == nil {
			return parsed.UTC()
		}
		return now
	default:
		return now
	}
}

// RU: Строит ключ идемпотентности для HTTP-телеметрии по нормализованному времени и значениям
// EN: Builds an idempotency key for HTTP telemetry from normalized timestamp and readings
func buildHTTPTelemetryDedupKey(deviceID string, ts time.Time, input models.BLETelemetryInput) string {
	raw := fmt.Sprintf("http_telemetry|%s|%d|%.4f|%.4f|%d|%d",
		deviceID, ts.UnixMilli(), input.Temperature, input.Humidity, input.Battery, input.VoltageMV)
	sum := sha256.Sum256([]byte(raw))
	return "http_telemetry:" + deviceID + ":" + hex.EncodeToString(sum[:12])
}

// RU: PostTelemetry принимает телеметрию от эмуляторов и мостов с проверкой X-API-Key и дедупликацией
// EN: PostTelemetry handles incoming telemetry payloads with X-API-Key auth and deduplication
func PostTelemetry(mongoColl *mongo.Collection) gin.HandlerFunc {
	return func(c *gin.Context) {
		expectedAPIKey := os.Getenv("SERVICE_API_KEY")
		if expectedAPIKey == "" {
			log.Println("❌ [SECURITY ERROR] SERVICE_API_KEY is not configured")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Service authentication is not configured"})
			return
		}

		clientKey := c.GetHeader("X-API-Key")
		if !isValidAPIKey(clientKey, expectedAPIKey) {
			log.Printf("⚠️ [SECURITY WARNING] Unauthorized telemetry attempt from IP %s", c.ClientIP())
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized: invalid or missing API key"})
			return
		}

		if mongoColl == nil {
			log.Println("❌ [TELEMETRY ERROR] MongoDB collection is nil")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Database not initialized"})
			return
		}

		var input models.BLETelemetryInput
		if err := c.ShouldBindJSON(&input); err != nil {
			log.Printf("⚠️ [TELEMETRY PARSE ERROR] Invalid request body: %v", err)
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request payload"})
			return
		}

		if err := validateTelemetryInput(input); err != nil {
			log.Printf("⚠️ [TELEMETRY VALIDATION ERROR] device=%s: %v", strings.TrimSpace(input.DeviceID), err)
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
		defer cancel()

		deviceID := strings.TrimSpace(input.DeviceID)
		ts := normalizeTelemetryTimestamp(input.Timestamp)
		now := time.Now().UTC()

		// RU: Проверяем идемпотентность до записи в MongoDB
		// EN: Check idempotency before inserting into MongoDB
		dedupKey := buildHTTPTelemetryDedupKey(deviceID, ts, input)
		claimed, err := db.ClaimTelemetryEvent(ctx, mongoColl.Database(), dedupKey, "http_telemetry", 24*time.Hour)
		if err != nil {
			log.Printf("❌ [TELEMETRY DEDUP ERROR] Failed to claim event: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to verify telemetry idempotency"})
			return
		}
		if !claimed {
			c.JSON(http.StatusOK, gin.H{
				"status":  "duplicate_ignored",
				"message": "Duplicate telemetry payload ignored",
			})
			return
		}

		doc := bson.M{
			"device_id":   deviceID,
			"rssi":        input.RSSI,
			"timestamp":   primitive.NewDateTimeFromTime(ts),
			"sensor_type": input.SensorType,
			"value":       input.Temperature,
			"temperature": input.Temperature,
			"humidity":    input.Humidity,
			"battery":     input.Battery,
			"voltage_mv":  input.VoltageMV,
			"created_at":  primitive.NewDateTimeFromTime(now),
		}

		_, err = mongoColl.InsertOne(ctx, doc)
		if err != nil {
			log.Printf("❌ [TELEMETRY DB ERROR] Failed to insert document: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to store telemetry data"})
			return
		}

		c.JSON(http.StatusCreated, gin.H{
			"status":  "success",
			"message": "Telemetry recorded successfully",
		})
	}
}