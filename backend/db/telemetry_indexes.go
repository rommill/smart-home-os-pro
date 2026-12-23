package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const TelemetryDedupCollection = "telemetry_dedup"

// EnsureTelemetryIndexes configures retention TTL on telemetryColl and
// idempotency/TTL indexes on the deduplication collection.
func EnsureTelemetryIndexes(ctx context.Context, mongoDB *mongo.Database, telemetryColl *mongo.Collection, retention time.Duration) error {
	if mongoDB == nil || telemetryColl == nil {
		return errors.New("mongo database and telemetry collection are required")
	}
	if retention <= 0 {
		retention = 30 * 24 * time.Hour
	}

	// 1. Retention TTL on main telemetry collection (field: timestamp).
	ttlSeconds := int32(retention.Seconds())
	_, err := telemetryColl.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "timestamp", Value: 1}},
		Options: options.Index().
			SetName("idx_telemetry_timestamp_ttl").
			SetExpireAfterSeconds(ttlSeconds),
	})
	if err != nil {
		return fmt.Errorf("create telemetry ttl index: %w", err)
	}

	// 2. Deduplication collection: unique dedup_key + TTL cleanup.
	dedupColl := mongoDB.Collection(TelemetryDedupCollection)
	_, err = dedupColl.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "dedup_key", Value: 1}},
			Options: options.Index().
				SetName("idx_telemetry_dedup_key_unique").
				SetUnique(true),
		},
		{
			Keys: bson.D{{Key: "expires_at", Value: 1}},
			Options: options.Index().
				SetName("idx_telemetry_dedup_expires_ttl").
				SetExpireAfterSeconds(0),
		},
	})
	if err != nil {
		return fmt.Errorf("create telemetry dedup indexes: %w", err)
	}

	return nil
}

// ClaimTelemetryEvent atomically claims dedupKey for ttl.
// Returns (true, nil) for a new event, (false, nil) for a duplicate/replay.
func ClaimTelemetryEvent(ctx context.Context, mongoDB *mongo.Database, dedupKey string, source string, ttl time.Duration) (bool, error) {
	if mongoDB == nil {
		return false, errors.New("mongo database is required")
	}
	if dedupKey == "" {
		return false, errors.New("dedupKey is required")
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}

	now := time.Now().UTC()
	dedupColl := mongoDB.Collection(TelemetryDedupCollection)

	_, err := dedupColl.InsertOne(ctx, bson.M{
		"dedup_key":  dedupKey,
		"source":     source,
		"created_at": now,
		"expires_at": now.Add(ttl),
	})
	if err == nil {
		return true, nil
	}
	if mongo.IsDuplicateKeyError(err) {
		return false, nil
	}
	return false, fmt.Errorf("claim telemetry event: %w", err)
}