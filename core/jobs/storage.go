package jobs

import (
	"context"
	"strconv"
)

// Storage is everything the engine asks of Redis — hound's StorageClient,
// method for method. The engine programs against this and never against a
// driver, which is why the in-memory backend and the RESP client in this
// package are interchangeable, and why a go-redis adapter is some eighty lines
// if an application already has a client it wants to share.
//
// Every method is one round trip. Pipeline and Multi are also one round trip
// each, however many commands they carry — the whole engine is written around
// that count, so an implementation that quietly splits a pipeline into N
// requests is correct and several times slower.
type Storage interface {
	// Get returns ok=false for a key that does not exist or has expired.
	Get(ctx context.Context, key string) (value string, ok bool, err error)
	// Set takes the Redis options verbatim after the value: "EX", seconds,
	// "PX", ms, "NX". ok is false only when NX refused the write.
	Set(ctx context.Context, key, value string, args ...any) (ok bool, err error)
	Del(ctx context.Context, keys ...string) (int64, error)

	ZAdd(ctx context.Context, key string, score float64, member string) (int64, error)
	// ZRangeByScore takes min and max as Redis spells them: a number, "-inf"
	// or "+inf". With withScores it answers a flat member, score, member,
	// score… list, as the wire does.
	ZRangeByScore(ctx context.Context, key, min, max string, withScores bool) ([]string, error)
	ZRem(ctx context.Context, key string, members ...string) (int64, error)
	ZRemRangeByScore(ctx context.Context, key, min, max string) (int64, error)
	ZCard(ctx context.Context, key string) (int64, error)
	ZScore(ctx context.Context, key, member string) (score string, ok bool, err error)

	// Eval runs a Lua script. The engine has exactly one — the atomic claim —
	// and the in-memory backend implements that one rather than Lua.
	Eval(ctx context.Context, script string, keys []string, args ...any) (any, error)
	// Scan is one SCAN step. The cursor is "0" to start and "0" when done.
	Scan(ctx context.Context, cursor, pattern string, count int) (next string, keys []string, err error)

	// Pipeline batches commands into one round trip. A failing command does
	// not stop the ones after it; its error is in its own Result.
	Pipeline() Pipeline
	// Multi is Pipeline inside MULTI/EXEC: all of it lands or none of it does.
	Multi() Pipeline

	Close() error
}

// Pipeline stages commands; nothing is sent until Exec.
type Pipeline interface {
	Get(key string)
	Set(key, value string, args ...any)
	Del(keys ...string)
	ZAdd(key string, score float64, member string)
	ZRem(key string, members ...string)
	// Exec sends everything staged in one round trip and answers one Result
	// per command, in order. The error is the transport's (or, for Multi, a
	// discarded transaction); a command's own failure is Result.Err.
	Exec(ctx context.Context) ([]Result, error)
}

// Result is one command's reply inside a Pipeline. The engine only ever reads
// GET replies, so a value and whether there was one is all it carries.
type Result struct {
	Value string
	OK    bool // false for a nil reply
	Err   error
}

// PubSub is the connection surface the Broker needs — hound's
// BrokerConnection. *Redis and *Memory both satisfy it.
type PubSub interface {
	Publish(ctx context.Context, channel, message string) error
	Subscribe(channels ...string) error
	Unsubscribe(channels ...string) error
	// OnMessage registers the one dispatcher. A connection in subscriber mode
	// cannot run ordinary commands, which is what Duplicate is for.
	OnMessage(func(channel, message string))
}

// Duplicator is the optional half of PubSub: a second connection with the
// same settings, for the subscriber side.
type Duplicator interface {
	Duplicate() PubSub
}

// The two infinities ZRANGEBYSCORE accepts.
const (
	negInf = "-inf"
	posInf = "+inf"
)

// fmtScore renders a score the way ioredis puts a JavaScript number on the
// wire: the shortest decimal that round-trips, never an exponent in the range
// a millisecond timestamp lives in. Redis parses either spelling, but the
// in-memory backend and the tests compare strings.
func fmtScore(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func fmtInt(n int64) string { return strconv.FormatInt(n, 10) }

// maxSafeInteger is JavaScript's Number.MAX_SAFE_INTEGER — the score hound
// parks a paused job at. Kept as the same number so a queue shared with a
// TypeScript worker agrees about what "paused" looks like.
const maxSafeInteger = 9007199254740991
