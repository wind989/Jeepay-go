package ratelimit

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

var increment = redis.NewScript(`
local count = redis.call('INCR', KEYS[1])
local ttl = redis.call('PTTL', KEYS[1])
if count == 1 or ttl < 0 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
  ttl = tonumber(ARGV[1])
end
return {count, ttl}
`)

type Redis struct {
	client *redis.Client
	limit  int64
	window time.Duration
}

func Open(url string, limit int64) (*Redis, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("rate limit must be positive")
	}
	options, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("invalid Redis URL")
	}
	options.DialTimeout = time.Second
	options.ReadTimeout = time.Second
	options.WriteTimeout = time.Second
	options.MaxRetries = -1
	return &Redis{client: redis.NewClient(options), limit: limit, window: time.Minute}, nil
}

func (r *Redis) Ping(ctx context.Context) error { return r.client.Ping(ctx).Err() }
func (r *Redis) Close() error                   { return r.client.Close() }

func (r *Redis) Allow(ctx context.Context, appID string) (bool, time.Duration, error) {
	values, err := increment.Run(ctx, r.client, []string{"ipay:rate:" + appID}, r.window.Milliseconds()).Slice()
	if err != nil {
		return false, 0, err
	}
	if len(values) != 2 {
		return false, 0, fmt.Errorf("unexpected Redis rate limit response")
	}
	count, countOK := values[0].(int64)
	ttl, ttlOK := values[1].(int64)
	if !countOK || !ttlOK || ttl < 0 {
		return false, 0, fmt.Errorf("invalid Redis rate limit response")
	}
	return count <= r.limit, time.Duration(ttl) * time.Millisecond, nil
}
