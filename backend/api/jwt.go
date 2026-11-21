package api

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	jwt "github.com/golang-jwt/jwt/v5"
)

const (
	jwtIssuer   = "smart-home-os-pro"
	jwtAudience = "smart-home-api"
	jwtTTL      = 24 * time.Hour
)

var (
	jwtSecretOnce sync.Once
	cachedJWTKey  []byte
)

// JWTClaims содержит проверенные данные пользователя из JWT.
type JWTClaims struct {
	UserID   string
	Username string
	Role     string
}

// getJWTSecret читает и кэширует секретный ключ из переменных окружения, падая при отсутствии.
func getJWTSecret() []byte {
	jwtSecretOnce.Do(func() {
		secret := os.Getenv("JWT_SECRET")
		if secret == "" {
			log.Fatalf("FATAL: JWT_SECRET environment variable is missing")
		}
		cachedJWTKey = []byte(secret)
	})
	return cachedJWTKey
}

// GenerateJWT создаёт подписанный HS256 JWT с issuer, audience и обязательным user_id.
func GenerateJWT(userID interface{}, username, role string) (string, error) {
	userIDStr := strings.TrimSpace(fmt.Sprintf("%v", userID))
	if userID == nil || userIDStr == "" || userIDStr == "<nil>" {
		return "", errors.New("user_id is required to generate JWT")
	}

	jwtKey := getJWTSecret()
	now := time.Now()

	claims := jwt.MapClaims{
		"user_id":  userIDStr,
		"sub":      userIDStr,
		"username": username,
		"role":     role,
		"iss":      jwtIssuer,
		"aud":      jwt.ClaimStrings{jwtAudience},
		"iat":      now.Unix(),
		"nbf":      now.Unix(),
		"exp":      now.Add(jwtTTL).Unix(),
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString(jwtKey)
}

// ValidateJWT проверяет HS256 JWT-токен, подпись, issuer, audience и обязательный user_id.
func ValidateJWT(tokenString string) (*JWTClaims, error) {
	tokenString = strings.TrimSpace(tokenString)
	if tokenString == "" {
		return nil, errors.New("token is required")
	}

	jwtKey := getJWTSecret()

	token, err := jwt.Parse(
		tokenString,
		func(token *jwt.Token) (interface{}, error) {
			if token.Method == nil || token.Method.Alg() != jwt.SigningMethodHS256.Alg() {
				return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
			}
			return jwtKey, nil
		},
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(jwtIssuer),
		jwt.WithAudience(jwtAudience),
	)

	if err != nil || token == nil || !token.Valid {
		return nil, errors.New("invalid or expired token")
	}

	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, errors.New("invalid token claims")
	}

	var userIDStr string
	if val, exists := claims["user_id"]; exists && val != nil {
		userIDStr = strings.TrimSpace(fmt.Sprintf("%v", val))
	}
	if userIDStr == "" || userIDStr == "<nil>" {
		return nil, errors.New("missing user_id claim")
	}

	username := userIDStr
	if val, exists := claims["username"]; exists && val != nil {
		if u := strings.TrimSpace(fmt.Sprintf("%v", val)); u != "" {
			username = u
		}
	}

	var role string
	if val, exists := claims["role"]; exists && val != nil {
		role = strings.TrimSpace(fmt.Sprintf("%v", val))
	}

	return &JWTClaims{
		UserID:   userIDStr,
		Username: username,
		Role:     role,
	}, nil
}

// AuthMiddleware проверяет Bearer JWT-токен в заголовке Authorization для HTTP-маршрутов.
func AuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := strings.TrimSpace(c.GetHeader("Authorization"))
		if authHeader == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authorization header is required"})
			c.Abort()
			return
		}

		parts := strings.Split(authHeader, " ")
		if len(parts) != 2 || parts[0] != "Bearer" || strings.TrimSpace(parts[1]) == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authorization format must be Bearer {token}"})
			c.Abort()
			return
		}

		validated, err := ValidateJWT(parts[1])
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or expired token"})
			c.Abort()
			return
		}

		c.Set("userID", validated.UserID)
		c.Set("user_id", validated.UserID)
		c.Set("username", validated.Username)
		c.Set("role", validated.Role)

		c.Next()
	}
}