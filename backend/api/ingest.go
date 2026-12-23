package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"smart-home/db"
	"smart-home/metrics"
	"smart-home/models"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

// RU: Формирует детерминированный ключ идемпотентности для BLE-телеметрии
// EN: Builds a deterministic idempotency key for BLE telemetry payloads
func buildBLEIngestDedupKey(input models.BLETelemetryInput) string {
	deviceID := strings.TrimSpace(input.DeviceID)
	raw := fmt.Sprintf("ble_ingest|%s|%d|%.4f|%.4f|%d",
		deviceID, input.Timestamp, input.Temperature, input.Humidity, input.Battery)
	sum := sha256.Sum256([]byte(raw))
	return "ble_ingest:" + deviceID + ":" + hex.EncodeToString(sum[:12])
}

// RU: ReceiveTelemetry принимает телеметрию от BLE-моста и сохраняет её в MongoDB с защитой от дублей
// EN: ReceiveTelemetry receives telemetry payloads from the BLE bridge and stores them in MongoDB with deduplication
func ReceiveTelemetry(mongoColl *mongo.Collection) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input models.BLETelemetryInput

		if err := c.ShouldBindJSON(&input); err != nil {
			log.Printf("❌ [BLE INGEST ERROR] Invalid JSON payload: %v", err)
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid payload format"})
			return
		}

		log.Printf("🌡️ [BLE INGEST] Device=%s | Temp=%.2f°C | Hum=%.2f%% | Batt=%d%%",
			input.DeviceID, input.Temperature, input.Humidity, input.Battery)

		if mongoColl != nil {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
			defer cancel()

			// RU: Атомарно резервируем событие до записи в основную коллекцию
			// EN: Atomically claim the event before inserting into the main collection
			dedupKey := buildBLEIngestDedupKey(input)
			claimed, err := db.ClaimTelemetryEvent(ctx, mongoColl.Database(), dedupKey, "ble_ingest", 24*time.Hour)
			if err != nil {
				log.Printf("❌ [BLE DEDUP ERROR] Failed to claim event: %v", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to verify telemetry idempotency"})
				return
			}
			if !claimed {
				c.JSON(http.StatusOK, gin.H{"status": "duplicate_ignored"})
				return
			}

			doc := bson.M{
				"device_id":   strings.TrimSpace(input.DeviceID),
				"value":       input.Temperature,
				"humidity":    input.Humidity,
				"battery":     input.Battery,
				"sensor_type": input.SensorType,
				"rssi":        input.RSSI,
				"timestamp":   primitive.NewDateTimeFromTime(time.Unix(input.Timestamp, 0).UTC()),
			}

			if _, err := mongoColl.InsertOne(ctx, doc); err != nil {
				log.Printf("❌ [MONGO INGEST ERROR] Failed to insert document: %v", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to record telemetry data"})
				return
			}

			metrics.ProcessedTelemetryTotal.Inc()
		}

		c.JSON(http.StatusOK, gin.H{"status": "success"})
	}
}