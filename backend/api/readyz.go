package api

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/mongo"
)

// Readyz returns a readiness handler checking PostgreSQL, MongoDB, and MQTT connectivity.
// RU: Readyz возвращает хендлер готовности, проверяющий PostgreSQL, MongoDB и MQTT.
func Readyz(pgDB *sql.DB, mongoClient *mongo.Client, mqttConnected func() bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()

		if pgDB == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"status": "DOWN",
				"error":  "PostgreSQL client is not initialized",
			})
			return
		}

		if err := pgDB.PingContext(ctx); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"status": "DOWN",
				"error":  "PostgreSQL unavailable: " + err.Error(),
			})
			return
		}

		if mongoClient == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"status": "DOWN",
				"error":  "MongoDB client is not initialized",
			})
			return
		}

		if err := mongoClient.Ping(ctx, nil); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"status": "DOWN",
				"error":  "MongoDB unavailable: " + err.Error(),
			})
			return
		}

		if mqttConnected == nil || !mqttConnected() {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"status": "DOWN",
				"error":  "MQTT broker unavailable",
			})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"status":   "READY",
			"postgres": "connected",
			"mongodb":  "connected",
			"mqtt":     "connected",
		})
	}
}