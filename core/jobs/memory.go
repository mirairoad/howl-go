package jobs

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Memory is Storage with no Redis behind it: a map, a mutex and the handful of
// commands the engine uses. It is what the tests run on, and it is a real
// backend for an application whose jobs do not need to outlive the process —
// crons, in-process fan-out, a single binary with no infrastructure.
//
// Nothing here is shared between processes and nothing survives a restart.
// Expiry is checked on read, so there is no sweeper to stop.
type Memory struct {
	mu    sync.Mutex
	kv    map[string]kvEntry
	zsets map[string]*zset

	subscribed map[string]bool
	listeners  []func(channel, message string)
}

type kvEntry struct {
	value     string
	expiresAt int64 // epoch ms; 0 = never
}

type zset struct {
	scores map[string]float64
	// sorted is materialised on the first read after a write and thrown away
	// by the next write. Sorting once per read rather than once per ZADD is
	// the difference hound measured between ~7k and ~40k jobs/s.
	sorted []zentry
}

type zentry struct {
	member string
	score  float64
}

// NewMemory returns an empty in-memory Storage.
func NewMemory() *Memory {
	return &Memory{kv: map[string]kvEntry{}, zsets: map[string]*zset{}, subscribed: map[string]bool{}}
}

// ─── Keys ───────────────────────────────────────────────────────────────────

func (m *Memory) Get(_ context.Context, key string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.get(key)
	return v, ok, nil
}

func (m *Memory) get(key string) (string, bool) {
	e, ok := m.kv[key]
	if !ok {
		return "", false
	}
	if e.expiresAt != 0 && nowMs() > e.expiresAt {
		delete(m.kv, key)
		return "", false
	}
	return e.value, true
}

func (m *Memory) Set(_ context.Context, key, value string, args ...any) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.set(key, value, args), nil
}

func (m *Memory) set(key, value string, args []any) bool {
	var ttl int64
	nx := false
	for i := 0; i < len(args); i++ {
		switch strings.ToUpper(fmt.Sprint(args[i])) {
		case "EX":
			if i+1 < len(args) {
				i++
				ttl = toInt(args[i]) * 1000
			}
		case "PX":
			if i+1 < len(args) {
				i++
				ttl = toInt(args[i])
			}
		case "NX":
			nx = true
		}
	}
	if nx {
		if _, exists := m.get(key); exists {
			return false
		}
	}
	e := kvEntry{value: value}
	if ttl > 0 {
		e.expiresAt = nowMs() + ttl
	}
	m.kv[key] = e
	return true
}

func toInt(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	case time.Duration:
		return int64(n)
	}
	n, _ := strconv.ParseInt(fmt.Sprint(v), 10, 64)
	return n
}

func toFloat(v any) float64 {
	switch n := v.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case float64:
		return n
	}
	return parseScore(fmt.Sprint(v))
}

func (m *Memory) Del(_ context.Context, keys ...string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.del(keys), nil
}

func (m *Memory) del(keys []string) int64 {
	var n int64
	for _, k := range keys {
		if _, ok := m.kv[k]; ok {
			delete(m.kv, k)
			n++
		}
		if _, ok := m.zsets[k]; ok {
			delete(m.zsets, k)
			n++
		}
	}
	return n
}

// ─── Sorted sets ────────────────────────────────────────────────────────────

func (m *Memory) z(key string) *zset {
	z := m.zsets[key]
	if z == nil {
		z = &zset{scores: map[string]float64{}}
		m.zsets[key] = z
	}
	return z
}

// view is the score-ordered members. Ties break on the member, as Redis does.
func (z *zset) view() []zentry {
	if z.sorted == nil {
		z.sorted = make([]zentry, 0, len(z.scores))
		for member, score := range z.scores {
			z.sorted = append(z.sorted, zentry{member, score})
		}
		sort.Slice(z.sorted, func(i, j int) bool {
			if z.sorted[i].score != z.sorted[j].score {
				return z.sorted[i].score < z.sorted[j].score
			}
			return z.sorted[i].member < z.sorted[j].member
		})
	}
	return z.sorted
}

func (m *Memory) ZAdd(_ context.Context, key string, score float64, member string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.zadd(key, score, member), nil
}

func (m *Memory) zadd(key string, score float64, member string) int64 {
	z := m.z(key)
	_, existed := z.scores[member]
	z.scores[member] = score
	z.sorted = nil
	if existed {
		return 0
	}
	return 1
}

func parseScore(s string) float64 {
	switch s {
	case negInf:
		return math.Inf(-1)
	case posInf, "inf":
		return math.Inf(1)
	}
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func (m *Memory) ZRangeByScore(_ context.Context, key, min, max string, withScores bool) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	z := m.zsets[key]
	if z == nil {
		return nil, nil
	}
	lo, hi := parseScore(min), parseScore(max)
	var out []string
	for _, e := range z.view() {
		if e.score < lo || e.score > hi {
			continue
		}
		out = append(out, e.member)
		if withScores {
			out = append(out, fmtScore(e.score))
		}
	}
	return out, nil
}

func (m *Memory) ZRem(_ context.Context, key string, members ...string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.zrem(key, members), nil
}

func (m *Memory) zrem(key string, members []string) int64 {
	z := m.zsets[key]
	if z == nil {
		return 0
	}
	var n int64
	for _, member := range members {
		if _, ok := z.scores[member]; ok {
			delete(z.scores, member)
			n++
		}
	}
	if n > 0 {
		z.sorted = nil
	}
	return n
}

func (m *Memory) ZRemRangeByScore(_ context.Context, key, min, max string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	z := m.zsets[key]
	if z == nil {
		return 0, nil
	}
	lo, hi := parseScore(min), parseScore(max)
	var n int64
	for member, score := range z.scores {
		if score >= lo && score <= hi {
			delete(z.scores, member)
			n++
		}
	}
	if n > 0 {
		z.sorted = nil
	}
	return n, nil
}

func (m *Memory) ZCard(_ context.Context, key string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if z := m.zsets[key]; z != nil {
		return int64(len(z.scores)), nil
	}
	return 0, nil
}

func (m *Memory) ZScore(_ context.Context, key, member string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if z := m.zsets[key]; z != nil {
		if score, ok := z.scores[member]; ok {
			return fmtScore(score), true, nil
		}
	}
	return "", false, nil
}

// Eval implements the claim script and nothing else — there is no Lua here.
// The arguments are the script's: KEYS queue and processing, ARGV now, count
// and claimedAt. Under the one mutex it is as atomic as the script is.
func (m *Memory) Eval(_ context.Context, _ string, keys []string, args ...any) (any, error) {
	if len(keys) < 2 || len(args) < 3 {
		return nil, fmt.Errorf("jobs: Memory.Eval implements only the claim script (2 keys, 3 args)")
	}
	now, count, claimedAt := toFloat(args[0]), int(toInt(args[1])), toFloat(args[2])

	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.zsets[keys[0]]
	if q == nil {
		return []string{}, nil
	}
	claimed := []string{}
	for _, e := range q.view() {
		if e.score > now || len(claimed) >= count {
			break
		}
		// The script's range starts at 0; so does this.
		if e.score < 0 {
			continue
		}
		claimed = append(claimed, e.member)
	}
	if len(claimed) == 0 {
		return claimed, nil
	}
	p := m.z(keys[1])
	for _, member := range claimed {
		delete(q.scores, member)
		p.scores[member] = claimedAt
	}
	q.sorted, p.sorted = nil, nil
	return claimed, nil
}

// Scan answers every matching key in one step; the cursor is always "0".
func (m *Memory) Scan(_ context.Context, _ string, pattern string, _ int) (string, []string, error) {
	re := globRegexp(pattern)
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []string
	for k := range m.kv {
		if _, live := m.get(k); live && re.MatchString(k) {
			keys = append(keys, k)
		}
	}
	for k := range m.zsets {
		if _, dup := m.kv[k]; !dup && re.MatchString(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return "0", keys, nil
}

// globRegexp turns a Redis glob (* and ?) into an anchored regexp.
func globRegexp(pattern string) *regexp.Regexp {
	var b strings.Builder
	b.WriteByte('^')
	for _, r := range pattern {
		switch r {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteByte('.')
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteByte('$')
	return regexp.MustCompile(b.String())
}

// ─── Pipeline / Multi ───────────────────────────────────────────────────────

type memOp func(m *Memory) Result

type memPipeline struct {
	m      *Memory
	ops    []memOp
	atomic bool
}

func (m *Memory) Pipeline() Pipeline { return &memPipeline{m: m} }

// Multi runs under the one mutex with nothing able to fail part-way, which is
// all-or-nothing by construction — no snapshot to take or restore.
func (m *Memory) Multi() Pipeline { return &memPipeline{m: m, atomic: true} }

func (p *memPipeline) Get(key string) {
	p.ops = append(p.ops, func(m *Memory) Result {
		v, ok := m.get(key)
		return Result{Value: v, OK: ok}
	})
}

func (p *memPipeline) Set(key, value string, args ...any) {
	p.ops = append(p.ops, func(m *Memory) Result {
		if m.set(key, value, args) {
			return Result{Value: "OK", OK: true}
		}
		return Result{}
	})
}

func (p *memPipeline) Del(keys ...string) {
	p.ops = append(p.ops, func(m *Memory) Result {
		return Result{Value: fmtInt(m.del(keys)), OK: true}
	})
}

func (p *memPipeline) ZAdd(key string, score float64, member string) {
	p.ops = append(p.ops, func(m *Memory) Result {
		return Result{Value: fmtInt(m.zadd(key, score, member)), OK: true}
	})
}

func (p *memPipeline) ZRem(key string, members ...string) {
	p.ops = append(p.ops, func(m *Memory) Result {
		return Result{Value: fmtInt(m.zrem(key, members)), OK: true}
	})
}

func (p *memPipeline) Exec(_ context.Context) ([]Result, error) {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	out := make([]Result, len(p.ops))
	for i, op := range p.ops {
		out[i] = op(p.m)
	}
	p.ops = nil
	return out, nil
}

// ─── Pub/sub, in process ────────────────────────────────────────────────────

// Publish delivers to this Memory's own listeners, on another goroutine —
// asynchronously, as a real transport would, so nothing written against it
// comes to depend on delivery happening inside the Publish call.
func (m *Memory) Publish(_ context.Context, channel, message string) error {
	m.mu.Lock()
	if !m.subscribed[channel] {
		m.mu.Unlock()
		return nil
	}
	listeners := append([]func(string, string){}, m.listeners...)
	m.mu.Unlock()
	go func() {
		for _, fn := range listeners {
			fn(channel, message)
		}
	}()
	return nil
}

func (m *Memory) Subscribe(channels ...string) error {
	m.mu.Lock()
	for _, ch := range channels {
		m.subscribed[ch] = true
	}
	m.mu.Unlock()
	return nil
}

func (m *Memory) Unsubscribe(channels ...string) error {
	m.mu.Lock()
	for _, ch := range channels {
		delete(m.subscribed, ch)
	}
	m.mu.Unlock()
	return nil
}

func (m *Memory) OnMessage(fn func(channel, message string)) {
	m.mu.Lock()
	m.listeners = append(m.listeners, fn)
	m.mu.Unlock()
}

// Duplicate returns the same Memory: publisher and subscriber share one
// in-process registry, so there is no second connection to make.
func (m *Memory) Duplicate() PubSub { return m }

// Close does nothing; there is nothing to close.
func (m *Memory) Close() error { return nil }

// FlushAll empties the store. For tests.
func (m *Memory) FlushAll() {
	m.mu.Lock()
	m.kv, m.zsets = map[string]kvEntry{}, map[string]*zset{}
	m.mu.Unlock()
}
