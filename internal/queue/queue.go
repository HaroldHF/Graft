package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/HaroldHF/Graft/internal/config"
	"github.com/redis/go-redis/v9"
)

const (
	// DefaultStream is the Redis Stream key for Graft job dispatch (RFC-001 / FR-01).
	DefaultStream = "graft:jobs"
	// DefaultConsumerGroup is the Redis consumer group shared by Graft workers (FR-02).
	DefaultConsumerGroup = "graft-workers"

	defaultDialTimeout  = 5 * time.Second
	defaultReadTimeout  = 5 * time.Second
	defaultWriteTimeout = 5 * time.Second
	defaultMaxRetries   = 1
)

type redisStreamClient interface {
	Ping(ctx context.Context) *redis.StatusCmd
	XAdd(ctx context.Context, a *redis.XAddArgs) *redis.StringCmd
	XGroupCreateMkStream(ctx context.Context, stream, group, start string) *redis.StatusCmd
	XReadGroup(ctx context.Context, a *redis.XReadGroupArgs) *redis.XStreamSliceCmd
	XAck(ctx context.Context, stream, group string, ids ...string) *redis.IntCmd
	Close() error
}

// Option customizes a StreamQueue instance.
type Option func(*queueOptions)

type queueOptions struct {
	stream string
	group  string
	maxLen int64
}

// WithStream overrides the default Redis Stream name ("graft:jobs").
func WithStream(stream string) Option {
	return func(o *queueOptions) {
		o.stream = strings.TrimSpace(stream)
	}
}

// WithConsumerGroup overrides the default Redis Stream consumer group ("graft-workers").
func WithConsumerGroup(group string) Option {
	return func(o *queueOptions) {
		o.group = strings.TrimSpace(group)
	}
}

// WithMaxLen configures approximate stream trimming (MAXLEN ~ maxLen) on XADD.
// Passing 0 disables trimming.
func WithMaxLen(maxLen int64) Option {
	return func(o *queueOptions) {
		o.maxLen = maxLen
	}
}

// StreamQueue implements Enqueuer, Consumer, and Pinger over a Redis Stream.
type StreamQueue struct {
	client       redisStreamClient
	addr         string
	stream       string
	group        string
	maxLen       int64
	scrubSecrets []string
}

// Open dials Redis using cfg, verifies connectivity via PING, and returns a StreamQueue.
// Any returned error is scrubbed so REDIS_PASSWORD never leaks (T-03).
func Open(ctx context.Context, cfg config.RedisConfig, opts ...Option) (*StreamQueue, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidInput)
	}
	addr := strings.TrimSpace(cfg.Addr)
	if addr == "" {
		return nil, fmt.Errorf("%w: redis addr is required", ErrInvalidInput)
	}
	if strings.Contains(addr, "://") {
		return nil, fmt.Errorf("%w: redis addr must be host:port without URL scheme", ErrInvalidInput)
	}
	if hasASCIIControlChar(cfg.Addr) {
		return nil, fmt.Errorf("%w: redis addr must not contain control characters", ErrInvalidInput)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || !isValidRedisHost(host) {
		return nil, fmt.Errorf("%w: redis addr must be a valid host:port address", ErrInvalidInput)
	}
	if err := validateTCPPort(port); err != nil {
		return nil, err
	}

	resolved, err := resolveOptions(opts)
	if err != nil {
		return nil, err
	}

	client := redis.NewClient(&redis.Options{
		Addr:                  addr,
		Password:              cfg.Password.Value(),
		DialTimeout:           defaultDialTimeout,
		ReadTimeout:           defaultReadTimeout,
		WriteTimeout:          defaultWriteTimeout,
		ContextTimeoutEnabled: true,
		MaxRetries:            defaultMaxRetries,
	})

	q := &StreamQueue{
		client:       client,
		addr:         safeAddr(addr),
		stream:       resolved.stream,
		group:        resolved.group,
		maxLen:       resolved.maxLen,
		scrubSecrets: collectSecretsToScrub(cfg.Password.Value()),
	}

	if err := q.Ping(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	return q, nil
}

// New wraps an existing *redis.Client in a StreamQueue without issuing a PING.
func New(client *redis.Client, opts ...Option) (*StreamQueue, error) {
	if client == nil {
		return nil, fmt.Errorf("%w: nil redis client", ErrInvalidInput)
	}
	var addr, password string
	if ro := client.Options(); ro != nil {
		addr = ro.Addr
		password = ro.Password
	}
	return newWithClient(client, addr, password, opts...)
}

func newWithClient(client redisStreamClient, addr, password string, opts ...Option) (*StreamQueue, error) {
	if client == nil {
		return nil, fmt.Errorf("%w: nil redis client", ErrInvalidInput)
	}
	resolved, err := resolveOptions(opts)
	if err != nil {
		return nil, err
	}
	return &StreamQueue{
		client:       client,
		addr:         safeAddr(addr),
		stream:       resolved.stream,
		group:        resolved.group,
		maxLen:       resolved.maxLen,
		scrubSecrets: collectSecretsToScrub(password),
	}, nil
}

func resolveOptions(opts []Option) (queueOptions, error) {
	resolved := queueOptions{
		stream: DefaultStream,
		group:  DefaultConsumerGroup,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&resolved)
		}
	}
	if resolved.stream == "" || strings.IndexByte(resolved.stream, 0) >= 0 {
		return queueOptions{}, fmt.Errorf("%w: stream name must be non-empty", ErrInvalidInput)
	}
	if resolved.group == "" || strings.IndexByte(resolved.group, 0) >= 0 {
		return queueOptions{}, fmt.Errorf("%w: consumer group must be non-empty", ErrInvalidInput)
	}
	if resolved.maxLen < 0 {
		return queueOptions{}, fmt.Errorf("%w: maxLen must be >= 0", ErrInvalidInput)
	}
	return resolved, nil
}

// Stream returns the configured Redis Stream key.
func (q *StreamQueue) Stream() string {
	if q == nil {
		return ""
	}
	return q.stream
}

// ConsumerGroup returns the configured Redis Stream consumer group name.
func (q *StreamQueue) ConsumerGroup() string {
	if q == nil {
		return ""
	}
	return q.group
}

// LogValue implements slog.LogValuer without exposing credentials.
func (q *StreamQueue) LogValue() slog.Value {
	if q == nil {
		return slog.StringValue("<nil>")
	}
	return slog.GroupValue(
		slog.String("addr", safeAddr(q.addr)),
		slog.String("stream", q.stream),
		slog.String("group", q.group),
	)
}

// String implements fmt.Stringer without exposing credentials.
func (q *StreamQueue) String() string {
	if q == nil {
		return "<nil>"
	}
	return fmt.Sprintf("StreamQueue{addr:%s stream:%s group:%s}", safeAddr(q.addr), q.stream, q.group)
}

// GoString implements fmt.GoStringer so %#v formatting never leaks scrubbed secrets (T-03).
func (q *StreamQueue) GoString() string {
	return q.String()
}

// MarshalText implements encoding.TextMarshaler without exposing credentials (T-03).
func (q *StreamQueue) MarshalText() ([]byte, error) {
	return []byte(q.String()), nil
}

// Close releases the underlying Redis client connections.
func (q *StreamQueue) Close() error {
	if q == nil || q.client == nil {
		return nil
	}
	if err := q.client.Close(); err != nil {
		return fmt.Errorf("close redis queue: %w", q.sanitizeErr(err))
	}
	return nil
}

// Ping verifies Redis connectivity.
func (q *StreamQueue) Ping(ctx context.Context) error {
	if err := q.validateReady(ctx); err != nil {
		return err
	}
	if err := q.client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("ping redis: %w", q.sanitizeErr(err))
	}
	return nil
}

// Enqueue validates msg and appends it to the Redis Stream via XADD, returning the stream entry ID.
func (q *StreamQueue) Enqueue(ctx context.Context, msg JobMessage) (string, error) {
	if err := q.validateReady(ctx); err != nil {
		return "", err
	}
	values, err := EncodeJobMessage(msg)
	if err != nil {
		return "", err
	}

	args := &redis.XAddArgs{
		Stream: q.stream,
		ID:     "*",
		Values: values,
	}
	if q.maxLen > 0 {
		args.MaxLen = q.maxLen
		args.Approx = true
	}

	id, err := q.client.XAdd(ctx, args).Result()
	if err != nil {
		return "", fmt.Errorf("enqueue job to stream %q: %w", q.stream, q.sanitizeErr(err))
	}
	return id, nil
}

// EnsureGroup creates the consumer group and stream via XGROUP CREATE ... 0 MKSTREAM.
// Existing groups (BUSYGROUP) are treated as an idempotent success.
func (q *StreamQueue) EnsureGroup(ctx context.Context) error {
	if err := q.validateReady(ctx); err != nil {
		return err
	}
	err := q.client.XGroupCreateMkStream(ctx, q.stream, q.group, "0").Err()
	if err != nil && !isBusyGroupErr(err) {
		return fmt.Errorf("ensure consumer group %q on stream %q: %w", q.group, q.stream, q.sanitizeErr(err))
	}
	return nil
}

// Consume reads up to count undelivered jobs for consumer using XREADGROUP.
// Passing block == 0 performs a non-blocking read; block > 0 blocks up to block
// (sub-millisecond positive values are rounded up to 1ms so Redis never receives BLOCK 0).
// Callers should pass bounded block durations (for example, 1-5s) for responsive
// shutdown because go-redis honors context deadlines on pooled connections rather
// than interrupting an in-flight read immediately on bare context cancellation.
//
// If one or more entries in the batch fail validation, Consume still decodes and
// returns all valid deliveries alongside a *BatchDecodeError (wrapping
// ErrInvalidMessage) so callers can process valid jobs and Ack or dead-letter
// poison-pill stream IDs without orphaning valid entries in the PEL.
func (q *StreamQueue) Consume(ctx context.Context, consumer string, count int64, block time.Duration) ([]Delivery, error) {
	if err := q.validateReady(ctx); err != nil {
		return nil, err
	}
	cleanConsumer := strings.TrimSpace(consumer)
	if cleanConsumer == "" || strings.IndexByte(cleanConsumer, 0) >= 0 {
		return nil, fmt.Errorf("%w: consumer name is required", ErrInvalidInput)
	}
	if count <= 0 {
		return nil, fmt.Errorf("%w: count must be > 0", ErrInvalidInput)
	}
	if block < 0 {
		return nil, fmt.Errorf("%w: block duration must be >= 0", ErrInvalidInput)
	}

	redisBlock := time.Duration(-1) // Omit BLOCK for non-blocking poll.
	if block > 0 {
		if block < time.Millisecond {
			redisBlock = time.Millisecond
		} else {
			redisBlock = block
		}
	}

	streams, err := q.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    q.group,
		Consumer: cleanConsumer,
		Streams:  []string{q.stream, ">"},
		Count:    count,
		Block:    redisBlock,
	}).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return []Delivery{}, nil
		}
		return nil, fmt.Errorf("consume from stream %q: %w", q.stream, q.sanitizeErr(err))
	}

	deliveries := make([]Delivery, 0)
	var decodeErrs []DecodeEntryError
	for _, st := range streams {
		for _, entry := range st.Messages {
			streamID := strings.TrimSpace(entry.ID)
			if streamID == "" || strings.IndexByte(streamID, 0) >= 0 {
				decodeErrs = append(decodeErrs, DecodeEntryError{
					StreamID: entry.ID,
					Err:      fmt.Errorf("%w: empty or invalid stream entry ID", ErrInvalidMessage),
				})
				continue
			}
			msg, decodeErr := DecodeJobMessage(entry.Values)
			if decodeErr != nil {
				decodeErrs = append(decodeErrs, DecodeEntryError{
					StreamID: streamID,
					Err:      decodeErr,
				})
				continue
			}
			deliveries = append(deliveries, Delivery{
				StreamID: streamID,
				Message:  msg,
			})
		}
	}
	if len(decodeErrs) > 0 {
		return deliveries, &BatchDecodeError{Entries: decodeErrs}
	}
	return deliveries, nil
}

// Ack acknowledges one or more processed stream entry IDs via XACK.
// XACK returning 0 (for example, already acknowledged or trimmed entries) is
// intentionally treated as an idempotent success.
func (q *StreamQueue) Ack(ctx context.Context, streamIDs ...string) error {
	if err := q.validateReady(ctx); err != nil {
		return err
	}
	if len(streamIDs) == 0 {
		return fmt.Errorf("%w: at least one stream ID is required", ErrInvalidInput)
	}
	cleanIDs := make([]string, 0, len(streamIDs))
	for _, id := range streamIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" || strings.IndexByte(trimmed, 0) >= 0 {
			return fmt.Errorf("%w: stream ID must be non-empty", ErrInvalidInput)
		}
		cleanIDs = append(cleanIDs, trimmed)
	}

	if err := q.client.XAck(ctx, q.stream, q.group, cleanIDs...).Err(); err != nil {
		return fmt.Errorf("ack stream entries on %q: %w", q.stream, q.sanitizeErr(err))
	}
	return nil
}

func (q *StreamQueue) validateReady(ctx context.Context) error {
	if q == nil || q.client == nil {
		return fmt.Errorf("%w: queue is not initialized", ErrInvalidInput)
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidInput)
	}
	return nil
}

func (q *StreamQueue) sanitizeErr(err error) error {
	return sanitizeRedisErr(err, q.addr, q.scrubSecrets)
}

func isValidRedisHost(host string) bool {
	if host == "" {
		return false
	}
	for i := 0; i < len(host); i++ {
		b := host[i]
		if b < 0x20 || b == 0x7f {
			return false
		}
		switch b {
		case '@', '/', '?', '#', ' ':
			return false
		}
	}
	return true
}

func validateTCPPort(port string) error {
	if port == "" || len(port) > 5 {
		return fmt.Errorf("%w: redis addr port must be an integer between 1 and 65535", ErrInvalidInput)
	}
	var n int
	for i := 0; i < len(port); i++ {
		b := port[i]
		if b < '0' || b > '9' {
			return fmt.Errorf("%w: redis addr port must be an integer between 1 and 65535", ErrInvalidInput)
		}
		n = n*10 + int(b-'0')
	}
	if n < 1 || n > 65535 {
		return fmt.Errorf("%w: redis addr port must be an integer between 1 and 65535", ErrInvalidInput)
	}
	return nil
}
