package cache

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/redis/go-redis/extra/redisotel/v9"
	"github.com/redis/go-redis/v9"
)

var ErrMiss = errors.New("cache miss")

const opTimeout = 200 * time.Millisecond

type Redis struct {
	rdb *redis.Client
}

func NewRedis(addr string, db int) *Redis {
	rdb := redis.NewClient(&redis.Options{Addr: addr, DB: db})
	// One span per command (and per pipeline), under the request's span. Uses the
	// global tracer provider, so it is a no-op when tracing is off.
	if err := redisotel.InstrumentTracing(rdb); err != nil {
		log.Printf("redis tracing disabled: %v", err)
	}
	return &Redis{rdb: rdb}
}

func (r *Redis) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	return r.rdb.Ping(ctx).Err()
}

func (r *Redis) Get(ctx context.Context, key string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	b, err := r.rdb.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, ErrMiss
	}
	return b, err
}

func (r *Redis) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	return r.rdb.Set(ctx, key, val, ttl).Err()
}

func (r *Redis) Pipelined(ctx context.Context, fn func(redis.Pipeliner) error) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	_, err := r.rdb.TxPipelined(ctx, fn)
	return err
}

func (r *Redis) Close() error {
	return r.rdb.Close()
}
