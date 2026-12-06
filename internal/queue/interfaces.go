package queue

import (
	"context"
	"time"
)

// Enqueuer publishes validated zero-secret jobs to the Redis job stream.
type Enqueuer interface {
	Enqueue(ctx context.Context, msg JobMessage) (string, error)
}

// Consumer reads and acknowledges jobs from a Redis Stream consumer group.
type Consumer interface {
	EnsureGroup(ctx context.Context) error
	Consume(ctx context.Context, consumer string, count int64, block time.Duration) ([]Delivery, error)
	Ack(ctx context.Context, streamIDs ...string) error
}

// Pinger checks queue backend connectivity for readiness/health endpoints.
type Pinger interface {
	Ping(ctx context.Context) error
}

var (
	_ Enqueuer = (*StreamQueue)(nil)
	_ Consumer = (*StreamQueue)(nil)
	_ Pinger   = (*StreamQueue)(nil)
)
