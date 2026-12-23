package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"smart-home/api"
	"smart-home/db"
	"smart-home/mqtt"

	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq" // RU: Драйвер PostgreSQL для sql.Open / EN: PostgreSQL driver for sql.Open
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func main() {
	// RU: Проверяем обязательный секрет JWT до запуска сетевых сервисов
	// EN: Validate required JWT secret before starting network services
	jwtSecret := os.Getenv("JWT_SECRET")
	if jwtSecret == "" || jwtSecret == "change_me_in_production" {
		log.Fatal("FATAL: JWT_SECRET is not set or using insecure default value!")
	}

	// RU: Строка подключения к PostgreSQL (с безопасным fallback для локального запуска)
	// EN: PostgreSQL connection string (with safe local fallback)
	postgresURL := os.Getenv("POSTGRES_URL")
	if postgresURL == "" {
		postgresURL = "postgresql://admin:smart_password@db_relational:5432/smart_home_db?sslmode=disable"
	}

	// RU: URI подключения к MongoDB
	// EN: MongoDB connection URI
	mongoURI := os.Getenv("MONGO_URI")
	if mongoURI == "" {
		mongoURI = "mongodb://db_nosql:27017"
	}

	// RU: Надёжное подключение к PostgreSQL с циклом повторных попыток (Retry Loop)
	// EN: Reliable PostgreSQL connection with a retry loop
	var pgDB *sql.DB
	var err error
	log.Println("⏳ Connecting to PostgreSQL...")
	for i := 1; i <= 15; i++ {
		pgDB, err = sql.Open("postgres", postgresURL)
		if err == nil {
			ctxPing, cancelPing := context.WithTimeout(context.Background(), 2*time.Second)
			err = pgDB.PingContext(ctxPing)
			cancelPing()
			if err == nil {
				log.Println("✅ PostgreSQL connected successfully!")
				break
			}
			_ = pgDB.Close()
		}

		log.Printf("⚠️ PostgreSQL is starting up (attempt %d/15): %v. Retrying in 2s...", i, err)
		if i == 15 {
			log.Fatalf("❌ FATAL: Could not connect to PostgreSQL after 15 attempts: %v", err)
		}
		time.Sleep(2 * time.Second)
	}

	// RU: Надёжное подключение к MongoDB с циклом повторных попыток
	// EN: Reliable MongoDB connection with a retry loop
	var mongoClient *mongo.Client
	log.Println("⏳ Connecting to MongoDB...")
	for i := 1; i <= 15; i++ {
		ctxConn, cancelConn := context.WithTimeout(context.Background(), 5*time.Second)
		mongoClient, err = mongo.Connect(ctxConn, options.Client().ApplyURI(mongoURI))
		cancelConn()

		if err == nil {
			ctxPing, cancelPing := context.WithTimeout(context.Background(), 2*time.Second)
			err = mongoClient.Ping(ctxPing, nil)
			cancelPing()
			if err == nil {
				log.Println("✅ MongoDB connected successfully!")
				break
			}
			disconnectCtx, disconnectCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = mongoClient.Disconnect(disconnectCtx)
			disconnectCancel()
		}

		log.Printf("⚠️ MongoDB is starting up (attempt %d/15): %v. Retrying in 2s...", i, err)
		if i == 15 {
			log.Fatalf("❌ FATAL: Could not connect to MongoDB after 15 attempts: %v", err)
		}
		time.Sleep(2 * time.Second)
	}

	// RU: Получаем базу и коллекцию телеметрии, затем гарантируем TTL и индексы дедупликации
	// EN: Resolve telemetry database and collection, then ensure TTL and deduplication indexes
	mongoDB := mongoClient.Database("smart_home")
	mongoColl := mongoDB.Collection("telemetry")

	idxCtx, idxCancel := context.WithTimeout(context.Background(), 15*time.Second)
	if err := db.EnsureTelemetryIndexes(idxCtx, mongoDB, mongoColl, 30*24*time.Hour); err != nil {
		idxCancel()
		log.Fatalf("❌ FATAL: Failed to ensure telemetry indexes: %v", err)
	}
	idxCancel()

	// RU: Создаём и запускаем WebSocket Hub для адресной доставки данных владельцам
	// EN: Create and start the WebSocket Hub for targeted real-time delivery
	wsHub := api.NewHub()
	go wsHub.Run()

	// RU: Инициализируем MQTT-подписчик и передаём wsHub для адресной доставки сообщений
	// EN: Initialize MQTT subscriber and pass wsHub for targeted message delivery
	mqttClient := mqtt.InitMQTT(mongoColl, pgDB, wsHub)

	// RU: Инициализируем Gin-роутер и глобальные middleware (метрики, CORS)
	// EN: Initialize Gin router and global middleware (metrics, CORS)
	r := gin.Default()
	r.Use(api.PrometheusMiddleware())
	r.Use(api.CORSMiddleware())

	// --- Healthcheck & Readiness Probes ---
	// RU: Liveness probe: проверяет, что HTTP-сервер работает
	// EN: Liveness probe: verifies the HTTP server is running
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "UP"})
	})

	// RU: Readiness probe проверяет PostgreSQL, MongoDB и готовность MQTT (подключение + подписку)
	// EN: Readiness probe checks PostgreSQL, MongoDB, and MQTT readiness (connected + subscribed)
	r.GET("/readyz", api.Readyz(pgDB, mongoClient, mqtt.IsReady))

	// --- Prometheus Metrics Endpoint ---
	// RU: Эндпоинт экспорта метрик Prometheus
	// EN: Prometheus metrics scraping endpoint
	r.GET("/metrics", gin.WrapH(promhttp.Handler()))

	// --- WebSocket Endpoint ---
	// RU: Маршрут для подключения фронтенд-клиентов по WebSocket
	// EN: Endpoint for frontend WebSocket connections
	r.GET("/ws", func(c *gin.Context) {
		api.ServeWS(wsHub, c.Writer, c.Request)
	})

	// --- Public Endpoints ---
	// RU: Публичные эндпоинты аутентификации и приёма телеметрии
	// EN: Public authentication and telemetry ingestion endpoints
	r.POST("/login", api.LoginRateLimiter(5, 1*time.Minute), api.Login(pgDB))
	r.POST("/api/v1/telemetry", api.PostTelemetry(mongoColl))

	// --- Service / Emulator Endpoints (Protected by API Key) ---
	// RU: Эндпоинты для фоновых сервисов и эмуляторов, защищённые системным API-ключом
	// EN: Endpoints for background services and emulators, protected by a system API key
	serviceGroup := r.Group("/api/v1/service")
	serviceGroup.Use(api.ServiceAuthMiddleware())
	{
		serviceGroup.GET("/targets", api.GetTelemetry(pgDB, mongoColl))
	}

	// --- Protected Endpoints (Requires JWT Authentication) ---
	// RU: Защищённые эндпоинты пользователя (требуют JWT)
	// EN: User-protected endpoints (require JWT authentication)
	protected := r.Group("/")
	protected.Use(api.AuthMiddleware())
	{
		protected.GET("/telemetry", api.GetTelemetry(pgDB, mongoColl))
		protected.POST("/rooms/:id/target-temp", api.UpdateTargetTemperature(pgDB))
	}

	// RU: Нормализуем порт HTTP-сервера (поддержка формата "8080" и ":8080")
	// EN: Normalize HTTP server port (supports both "8080" and ":8080")
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	port = strings.TrimPrefix(port, ":")

	// RU: Конфигурация HTTP-сервера с таймаутами для продакшена
	// EN: Configure HTTP server with production-ready timeouts
	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      r,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	// RU: Запуск HTTP-сервера в отдельной горутине
	// EN: Start HTTP server in a non-blocking goroutine
	go func() {
		log.Printf("🚀 Server running on http://localhost:%s", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("❌ Server ListenAndServe error: %s\n", err)
		}
	}()

	// RU: Перехват сигналов завершения от операционной системы (SIGINT, SIGTERM)
	// EN: Intercept OS shutdown signals (SIGINT, SIGTERM)
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("⚠️ Shutting down server gracefully...")

	// RU: Таймаут 5 секунд для завершения текущих HTTP-запросов
	// EN: Context timeout for in-flight HTTP request completion (5 seconds)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		log.Fatalf("❌ Server forced to shutdown: %v", err)
	}

	// RU: Безопасное закрытие пулов соединений с базами данных и MQTT
	// EN: Safely close database connection pools and MQTT after HTTP server shutdown
	log.Println("🔌 Closing database and MQTT connections...")
	if pgDB != nil {
		if err := pgDB.Close(); err != nil {
			log.Printf("⚠️ Error closing PostgreSQL: %v", err)
		}
	}

	if mongoClient != nil {
		mongoCtx, mongoCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := mongoClient.Disconnect(mongoCtx); err != nil {
			log.Printf("⚠️ Error disconnecting MongoDB: %v", err)
		}
		mongoCancel()
	}

	if mqttClient != nil && mqttClient.IsConnected() {
		mqttClient.Disconnect(250)
	}

	log.Println("✅ Server exited cleanly")
}