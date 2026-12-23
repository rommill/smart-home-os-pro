package api

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

func parseUserID(raw interface{}) (int64, error) {
	switch v := raw.(type) {
	case int64:
		return v, nil
	case int:
		return int64(v), nil
	case int32:
		return int64(v), nil
	case float64:
		return int64(v), nil
	case string:
		return strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	default:
		return strconv.ParseInt(strings.TrimSpace(fmt.Sprintf("%v", raw)), 10, 64)
	}
}

// UpdateTargetTemperature safely updates room target temperature with explicit ownership and RLS context.
func UpdateTargetTemperature(db *sql.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		if db == nil {
			log.Println("❌ [ROOM UPDATE] Database connection is nil")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Internal server error"})
			return
		}

		rawUserID, exists := getUserIDFromContext(c)
		if !exists || rawUserID == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized: user context missing"})
			return
		}

		userID, err := parseUserID(rawUserID)
		if err != nil || userID <= 0 {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized: invalid user context"})
			return
		}

		roomID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || roomID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid room ID format"})
			return
		}

		var input struct {
			TargetTemperature float64 `json:"target_temperature" binding:"required"`
		}
		if err := c.ShouldBindJSON(&input); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request payload parameters"})
			return
		}

		if math.IsNaN(input.TargetTemperature) || math.IsInf(input.TargetTemperature, 0) ||
			input.TargetTemperature < 5 || input.TargetTemperature > 40 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "target_temperature is out of valid range (5 to 40)"})
			return
		}

		ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
		defer cancel()

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			log.Printf("❌ [ROOM UPDATE TX ERROR] BeginTx failed: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to initialize transaction"})
			return
		}
		defer func() {
			_ = tx.Rollback()
		}()

		// Выставляем app.current_user_id локально на транзакцию для PostgreSQL RLS.
		if _, err := tx.ExecContext(ctx, "SELECT set_config('app.current_user_id', $1, true)", strconv.FormatInt(userID, 10)); err != nil {
			log.Printf("❌ [ROOM UPDATE RLS ERROR] Failed to set app.current_user_id: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to configure session context"})
			return
		}

		query := `
			UPDATE rooms
			SET target_temperature = $1
			WHERE id = $2 AND user_id = $3
		`
		result, err := tx.ExecContext(ctx, query, input.TargetTemperature, roomID, userID)
		if err != nil {
			log.Printf("❌ [ROOM UPDATE DB ERROR] Query failed: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update room parameters"})
			return
		}

		rowsAffected, err := result.RowsAffected()
		if err != nil || rowsAffected == 0 {
			c.JSON(http.StatusNotFound, gin.H{"error": "Room not found or modification unauthorized"})
			return
		}

		if err := tx.Commit(); err != nil {
			log.Printf("❌ [ROOM UPDATE COMMIT ERROR] Transaction commit failed: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to finalize transaction"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"message":            "Target temperature updated successfully",
			"room_id":            roomID,
			"target_temperature": input.TargetTemperature,
		})
	}
}