package jobs

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// respServer is enough Redis to run the engine against: RESP2 over TCP, the
// commands this package sends, and a Memory behind them. It is what stands in
// for a real server here — the client's framing, pipelining, transactions and
// pub/sub all cross a real socket — and the live test at the bottom of this
// file is what runs the same things against the real one.
type respServer struct {
	ln   net.Listener
	db   *Memory
	auth string

	mu    sync.Mutex
	subs  map[string]map[*respConn]bool
	conns map[*respConn]bool
}

type respConn struct {
	nc net.Conn
	mu sync.Mutex // writes: replies and pushed messages interleave
}

func (c *respConn) write(b []byte) {
	c.mu.Lock()
	_, _ = c.nc.Write(b)
	c.mu.Unlock()
}

func newRespServer(t *testing.T, password ...string) *respServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &respServer{ln: ln, db: NewMemory(), subs: map[string]map[*respConn]bool{}, conns: map[*respConn]bool{}}
	if len(password) > 0 {
		s.auth = password[0]
	}
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			c := &respConn{nc: nc}
			s.mu.Lock()
			s.conns[c] = true
			s.mu.Unlock()
			go s.serve(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); s.dropConnections() })
	return s
}

func (s *respServer) addr() string { return s.ln.Addr().String() }

// dropConnections closes every client connection, as a restarting server or
// a failing network would.
func (s *respServer) dropConnections() {
	s.mu.Lock()
	for c := range s.conns {
		_ = c.nc.Close()
	}
	s.mu.Unlock()
}

func respBulk(v string) []byte  { return []byte("$" + strconv.Itoa(len(v)) + "\r\n" + v + "\r\n") }
func respInt(n int64) []byte    { return []byte(":" + strconv.FormatInt(n, 10) + "\r\n") }
func respErr(msg string) []byte { return []byte("-" + msg + "\r\n") }
func respArray(items []string) []byte {
	b := []byte("*" + strconv.Itoa(len(items)) + "\r\n")
	for _, it := range items {
		b = append(b, respBulk(it)...)
	}
	return b
}

var (
	respOK  = []byte("+OK\r\n")
	respNil = []byte("$-1\r\n")
)

func (s *respServer) serve(c *respConn) {
	defer func() {
		_ = c.nc.Close()
		s.mu.Lock()
		delete(s.conns, c)
		for _, set := range s.subs {
			delete(set, c)
		}
		s.mu.Unlock()
	}()
	br := bufio.NewReader(c.nc)
	authed := s.auth == ""
	var queued [][]string
	inMulti := false
	for {
		v, err := readReply(br)
		if err != nil {
			return
		}
		args := toStrings(v)
		if len(args) == 0 {
			continue
		}
		cmd := strings.ToUpper(args[0])
		switch {
		case cmd == "AUTH":
			if args[len(args)-1] != s.auth {
				c.write(respErr("WRONGPASS invalid username-password pair"))
				continue
			}
			authed = true
			c.write(respOK)
		case !authed:
			c.write(respErr("NOAUTH Authentication required."))
		case cmd == "MULTI":
			inMulti, queued = true, nil
			c.write(respOK)
		case cmd == "EXEC":
			out := []byte("*" + strconv.Itoa(len(queued)) + "\r\n")
			for _, q := range queued {
				out = append(out, s.run(c, q)...)
			}
			inMulti, queued = false, nil
			c.write(out)
		case inMulti:
			queued = append(queued, args)
			c.write([]byte("+QUEUED\r\n"))
		default:
			c.write(s.run(c, args))
		}
	}
}

func (s *respServer) run(c *respConn, args []string) []byte {
	ctx := context.Background()
	cmd := strings.ToUpper(args[0])
	need := func(n int) bool { return len(args) >= n }
	switch cmd {
	case "PING":
		return []byte("+PONG\r\n")
	case "SELECT":
		return respOK
	case "GET":
		if v, ok, _ := s.db.Get(ctx, args[1]); ok {
			return respBulk(v)
		}
		return respNil
	case "SET":
		if !need(3) {
			break
		}
		extra := make([]any, 0, len(args)-3)
		for _, a := range args[3:] {
			extra = append(extra, a)
		}
		if ok, _ := s.db.Set(ctx, args[1], args[2], extra...); ok {
			return respOK
		}
		return respNil
	case "DEL":
		n, _ := s.db.Del(ctx, args[1:]...)
		return respInt(n)
	case "ZADD":
		if !need(4) {
			break
		}
		score, err := strconv.ParseFloat(args[2], 64)
		if err != nil {
			return respErr("ERR value is not a valid float")
		}
		n, _ := s.db.ZAdd(ctx, args[1], score, args[3])
		return respInt(n)
	case "ZREM":
		n, _ := s.db.ZRem(ctx, args[1], args[2:]...)
		return respInt(n)
	case "ZCARD":
		n, _ := s.db.ZCard(ctx, args[1])
		return respInt(n)
	case "ZSCORE":
		if v, ok, _ := s.db.ZScore(ctx, args[1], args[2]); ok {
			return respBulk(v)
		}
		return respNil
	case "ZRANGEBYSCORE":
		if !need(4) {
			break
		}
		with := len(args) > 4 && strings.EqualFold(args[4], "WITHSCORES")
		out, _ := s.db.ZRangeByScore(ctx, args[1], args[2], args[3], with)
		return respArray(out)
	case "ZREMRANGEBYSCORE":
		n, _ := s.db.ZRemRangeByScore(ctx, args[1], args[2], args[3])
		return respInt(n)
	case "EVAL":
		// EVAL script numkeys key… arg…
		if !need(3) {
			break
		}
		nkeys, _ := strconv.Atoi(args[2])
		if len(args) < 3+nkeys {
			break
		}
		rest := make([]any, 0, len(args))
		for _, a := range args[3+nkeys:] {
			rest = append(rest, a)
		}
		res, err := s.db.Eval(ctx, args[1], args[3:3+nkeys], rest...)
		if err != nil {
			return respErr("ERR " + err.Error())
		}
		ids, _ := res.([]string)
		return respArray(ids)
	case "SCAN":
		pattern := "*"
		for i := 2; i+1 < len(args); i += 2 {
			if strings.EqualFold(args[i], "MATCH") {
				pattern = args[i+1]
			}
		}
		_, keys, _ := s.db.Scan(ctx, args[1], pattern, 100)
		return append([]byte("*2\r\n"), append(respBulk("0"), respArray(keys)...)...)
	case "PUBLISH":
		s.mu.Lock()
		var to []*respConn
		for sub := range s.subs[args[1]] {
			to = append(to, sub)
		}
		s.mu.Unlock()
		for _, sub := range to {
			sub.write(respArray([]string{"message", args[1], args[2]}))
		}
		return respInt(int64(len(to)))
	case "SUBSCRIBE", "UNSUBSCRIBE":
		var out []byte
		s.mu.Lock()
		for _, ch := range args[1:] {
			if cmd == "SUBSCRIBE" {
				if s.subs[ch] == nil {
					s.subs[ch] = map[*respConn]bool{}
				}
				s.subs[ch][c] = true
			} else {
				delete(s.subs[ch], c)
			}
			out = append(out, "*3\r\n"...)
			out = append(out, respBulk(strings.ToLower(cmd))...)
			out = append(out, respBulk(ch)...)
			out = append(out, respInt(1)...)
		}
		s.mu.Unlock()
		return out
	}
	return respErr("ERR unknown command '" + args[0] + "'")
}

func (s *respServer) subscribers(channel string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.subs[channel])
}

// tracer records round trips: one entry per write, each a list of commands
// rendered "VERB key …" with payloads and numbers elided, so a sequence can be
// compared with what hound sends.
type tracer struct {
	mu    sync.Mutex
	trips [][]string
}

func (tr *tracer) hook(cmds [][]any) {
	trip := make([]string, len(cmds))
	for i, cmd := range cmds {
		trip[i] = traceCommand(cmd)
	}
	tr.mu.Lock()
	tr.trips = append(tr.trips, trip)
	tr.mu.Unlock()
}

func (tr *tracer) take() [][]string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	out := tr.trips
	tr.trips = nil
	return out
}

func traceCommand(cmd []any) string {
	verb := fmt.Sprint(cmd[0])
	arg := func(i int) string {
		if i < len(cmd) {
			return fmt.Sprint(cmd[i])
		}
		return ""
	}
	switch verb {
	case "SET":
		// SET key <body> [EX n] [NX]: keep the key and the flags.
		var flags []string
		for i := 3; i < len(cmd); i++ {
			if s, ok := cmd[i].(string); ok {
				flags = append(flags, s)
			}
		}
		return strings.TrimSpace("SET " + arg(1) + " " + strings.Join(flags, " "))
	case "ZADD":
		return "ZADD " + arg(1) + " " + arg(3)
	case "EVAL":
		return "EVAL " + arg(3) + " " + arg(4)
	case "ZRANGEBYSCORE", "ZREMRANGEBYSCORE":
		return verb + " " + arg(1)
	}
	parts := make([]string, len(cmd))
	for i := range cmd {
		parts[i] = fmt.Sprint(cmd[i])
	}
	return strings.Join(parts, " ")
}

func newTestRedis(t *testing.T, s *respServer) (*Redis, *tracer) {
	t.Helper()
	r := NewRedisWith(RedisOptions{Addr: s.addr(), Password: s.auth})
	tr := &tracer{}
	r.trace = tr.hook
	t.Cleanup(func() { _ = r.Close() })
	return r, tr
}

func assertTrips(t *testing.T, what string, got, want [][]string) {
	t.Helper()
	render := func(trips [][]string) string {
		var b strings.Builder
		for i, trip := range trips {
			fmt.Fprintf(&b, "  %d: %s\n", i+1, strings.Join(trip, " | "))
		}
		return b.String()
	}
	if g, w := render(got), render(want); g != w {
		t.Fatalf("%s: round trips differ from hound's\n got (%d):\n%s want (%d):\n%s", what, len(got), g, len(want), w)
	}
}

// ─── The client ─────────────────────────────────────────────────────────────

func TestRedisCommands(t *testing.T) {
	t.Parallel()
	r, _ := newTestRedis(t, newRespServer(t))
	ctx := bg()

	if _, ok, err := r.Get(ctx, "missing"); ok || err != nil {
		t.Fatalf("Get(missing) = ok %v, err %v", ok, err)
	}
	if ok, err := r.Set(ctx, "k", "line one\r\nline two — ünïcode"); !ok || err != nil {
		t.Fatalf("Set = %v, %v", ok, err)
	}
	if v, ok, _ := r.Get(ctx, "k"); !ok || v != "line one\r\nline two — ünïcode" {
		t.Fatalf("a value with CRLF and multi-byte runes did not survive: %q", v)
	}
	if ok, _ := r.Set(ctx, "k", "other", "NX"); ok {
		t.Fatal("SET NX overwrote an existing key")
	}
	if ok, _ := r.Set(ctx, "lock", "1", "EX", 30, "NX"); !ok {
		t.Fatal("SET EX NX on a free key was refused")
	}
	if ok, err := r.Set(ctx, "empty", ""); !ok || err != nil {
		t.Fatalf("Set(empty) = %v, %v", ok, err)
	}
	if v, ok, _ := r.Get(ctx, "empty"); !ok || v != "" {
		t.Fatalf("an empty value is a value, not a miss: %q %v", v, ok)
	}

	for i, member := range []string{"a", "b", "c"} {
		if _, err := r.ZAdd(ctx, "z", float64(i)+0.0001, member); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := r.ZCard(ctx, "z"); n != 3 {
		t.Fatalf("ZCard = %d", n)
	}
	if got, _ := r.ZRangeByScore(ctx, "z", negInf, posInf, false); strings.Join(got, ",") != "a,b,c" {
		t.Fatalf("ZRangeByScore = %v", got)
	}
	if got, _ := r.ZRangeByScore(ctx, "z", "1", "2.5", true); strings.Join(got, ",") != "b,1.0001,c,2.0001" {
		t.Fatalf("ZRangeByScore WITHSCORES = %v", got)
	}
	if s, ok, _ := r.ZScore(ctx, "z", "b"); !ok || s != "1.0001" {
		t.Fatalf("ZScore = %q %v", s, ok)
	}
	if _, ok, _ := r.ZScore(ctx, "z", "nobody"); ok {
		t.Fatal("ZScore of a missing member reported a score")
	}
	if n, _ := r.ZRem(ctx, "z", "a"); n != 1 {
		t.Fatalf("ZRem = %d", n)
	}
	if n, _ := r.ZRemRangeByScore(ctx, "z", "0", "1.5"); n != 1 {
		t.Fatalf("ZRemRangeByScore = %d", n)
	}
	if n, _ := r.Del(ctx, "k", "lock", "nope"); n != 2 {
		t.Fatalf("Del = %d", n)
	}
	if next, keys, err := r.Scan(ctx, "0", "emp*", 100); err != nil || next != "0" || len(keys) != 1 {
		t.Fatalf("Scan = %q %v %v", next, keys, err)
	}

	// The score that parks a paused job has to cross the wire as an integer:
	// "9.007199254740991e+15" is a float Redis accepts and a string nothing
	// else in the system compares equal to.
	if _, err := r.ZAdd(ctx, "park", maxSafeInteger, "j"); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := r.ZScore(ctx, "park", "j"); s != "9007199254740991" {
		t.Fatalf("MAX_SAFE_INTEGER score read back as %q", s)
	}
}

func TestRedisErrorReplyIsNotATransportFailure(t *testing.T) {
	t.Parallel()
	r, _ := newTestRedis(t, newRespServer(t))
	if _, err := r.one(bg(), "NOSUCH"); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("err = %v", err)
	}
	// The connection is still in step after an error reply.
	if ok, err := r.Set(bg(), "after", "1"); !ok || err != nil {
		t.Fatalf("Set after an error reply = %v, %v", ok, err)
	}
}

func TestRedisPipelineIsOneRoundTrip(t *testing.T) {
	t.Parallel()
	r, tr := newTestRedis(t, newRespServer(t))
	p := r.Pipeline()
	p.Set("a", "1")
	p.Get("a")
	p.Get("missing")
	p.ZAdd("z", 5, "m")
	p.ZRem("z", "m")
	p.Del("a")
	res, err := p.Exec(bg())
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.take()) != 1 {
		t.Fatal("a pipeline took more than one round trip")
	}
	if len(res) != 6 || res[1].Value != "1" || !res[1].OK || res[2].OK || res[3].Value != "1" || res[5].Value != "1" {
		t.Fatalf("results = %+v", res)
	}
	if out, err := r.Pipeline().Exec(bg()); out != nil || err != nil {
		t.Fatalf("an empty pipeline = %v, %v", out, err)
	}
	if len(tr.take()) != 0 {
		t.Fatal("an empty pipeline went to the server")
	}
}

func TestRedisMultiIsOneRoundTripAndAnswersExec(t *testing.T) {
	t.Parallel()
	r, tr := newTestRedis(t, newRespServer(t))
	tx := r.Multi()
	tx.Set("a", "1", "EX", 60)
	tx.ZAdd("z", 1, "m")
	tx.Get("a")
	res, err := tx.Exec(bg())
	if err != nil {
		t.Fatal(err)
	}
	trips := tr.take()
	if len(trips) != 1 || trips[0][0] != "MULTI" || trips[0][len(trips[0])-1] != "EXEC" {
		t.Fatalf("trips = %v", trips)
	}
	if len(res) != 3 || !res[0].OK || res[1].Value != "1" || res[2].Value != "1" {
		t.Fatalf("results = %+v — want EXEC's replies, not the +QUEUEDs", res)
	}
}

func TestRedisConcurrentCallersShareOneConnection(t *testing.T) {
	t.Parallel()
	s := newRespServer(t)
	r, _ := newTestRedis(t, s)
	const n = 200
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key, want := "k"+strconv.Itoa(i), strings.Repeat("v", i)
			if _, err := r.Set(bg(), key, want); err != nil {
				errs <- err
				return
			}
			// A reply delivered to the wrong caller shows up here.
			if got, _, err := r.Get(bg(), key); err != nil || got != want {
				errs <- fmt.Errorf("%s: got %d bytes, want %d (err %v)", key, len(got), len(want), err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	s.mu.Lock()
	conns := len(s.conns)
	s.mu.Unlock()
	if conns != 1 {
		t.Fatalf("%d connections for %d concurrent callers, want 1", conns, n)
	}
}

func TestRedisReconnectsAfterADroppedConnection(t *testing.T) {
	t.Parallel()
	s := newRespServer(t)
	r, _ := newTestRedis(t, s)
	if _, err := r.Set(bg(), "k", "1"); err != nil {
		t.Fatal(err)
	}
	s.dropConnections()
	// The call that discovers the drop may fail; the one after must not.
	eventually(t, 2*time.Second, "the client to redial", func() bool {
		v, ok, err := r.Get(bg(), "k")
		return err == nil && ok && v == "1"
	})
}

func TestRedisAuth(t *testing.T) {
	t.Parallel()
	s := newRespServer(t, "s3cret")

	r, err := NewRedis("redis://:s3cret@" + s.addr() + "/0")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Set(bg(), "k", "1"); err != nil {
		t.Fatalf("with the password: %v", err)
	}

	bad, _ := NewRedis("redis://:wrong@" + s.addr())
	defer bad.Close()
	if _, err := bad.Set(bg(), "k", "1"); err == nil || !strings.Contains(err.Error(), "WRONGPASS") {
		t.Fatalf("with the wrong password: %v", err)
	}
}

func TestRedisURL(t *testing.T) {
	t.Parallel()
	r, err := NewRedis("rediss://user:pw@cache.example.com/3")
	if err != nil {
		t.Fatal(err)
	}
	if r.o.Addr != "cache.example.com:6379" || r.o.Username != "user" || r.o.Password != "pw" || r.o.DB != 3 || r.o.TLS == nil {
		t.Fatalf("options = %+v", r.o)
	}
	for _, bad := range []string{"http://x", "redis://h/notanumber", "://"} {
		if _, err := NewRedis(bad); err == nil {
			t.Errorf("NewRedis(%q) did not fail", bad)
		}
	}
}

func TestRedisClosedClientRefusesCalls(t *testing.T) {
	t.Parallel()
	r, _ := newTestRedis(t, newRespServer(t))
	_, _ = r.Set(bg(), "k", "1")
	_ = r.Close()
	if _, _, err := r.Get(bg(), "k"); err != ErrClosed {
		t.Fatalf("err = %v, want ErrClosed", err)
	}
}

func TestRedisPubSub(t *testing.T) {
	t.Parallel()
	s := newRespServer(t)
	pub, _ := newTestRedis(t, s)
	sub := pub.Duplicate().(*Redis)
	defer sub.Close()

	got := make(chan string, 8)
	sub.OnMessage(func(channel, message string) { got <- channel + "=" + message })
	if err := sub.Subscribe("news"); err != nil {
		t.Fatal(err)
	}
	eventually(t, 2*time.Second, "the subscription to reach the server", func() bool { return s.subscribers("news") == 1 })

	if err := pub.Publish(bg(), "news", `{"a":1}`); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if m != `news={"a":1}` {
			t.Fatalf("got %q", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the message never arrived")
	}

	// A dropped subscriber connection comes back subscribed.
	s.dropConnections()
	eventually(t, 3*time.Second, "the subscriber to resubscribe", func() bool { return s.subscribers("news") == 1 })
	eventually(t, 2*time.Second, "a message after the reconnect", func() bool {
		_ = pub.Publish(bg(), "news", "again")
		select {
		case m := <-got:
			return m == "news=again"
		case <-time.After(50 * time.Millisecond):
			return false
		}
	})

	if err := sub.Unsubscribe("news"); err != nil {
		t.Fatal(err)
	}
	eventually(t, 2*time.Second, "the unsubscribe to reach the server", func() bool { return s.subscribers("news") == 0 })
}

// ─── The engine's round trips ───────────────────────────────────────────────
//
// These are the sequences hound sends, written out. They are the contract
// this port was asked to keep: a change that adds a command to one of them,
// splits a pipeline, or reorders two writes fails here, by name.

func TestRoundTripsEmit(t *testing.T) {
	t.Parallel()
	r, tr := newTestRedis(t, newRespServer(t))
	h := New(Options{DB: r, JobStateTTL: time.Minute, NoShutdownHook: true})
	t.Cleanup(h.Stop)

	id, err := h.EmitAsync(bg(), "user.read", map[string]any{"n": 1}, EmitOptions{Queue: "tasks"})
	if err != nil {
		t.Fatal(err)
	}
	state := "queues:tasks:" + id + ":waiting"
	assertTrips(t, "the first emit to a queue", tr.take(), [][]string{
		{"SET " + state + " EX", "ZADD hound:idx:tasks:waiting " + state, "ZADD hound:queues tasks"},
		{"ZADD queues:tasks:q " + id},
	})

	// The registry write is once per process per queue.
	id2, _ := h.EmitAsync(bg(), "user.read", map[string]any{"n": 2}, EmitOptions{Queue: "tasks"})
	state2 := "queues:tasks:" + id2 + ":waiting"
	assertTrips(t, "every emit after it", tr.take(), [][]string{
		{"SET " + state2 + " EX", "ZADD hound:idx:tasks:waiting " + state2},
		{"ZADD queues:tasks:q " + id2},
	})
}

func TestRoundTripsEmitWithoutTTLSendsNoEX(t *testing.T) {
	t.Parallel()
	r, tr := newTestRedis(t, newRespServer(t))
	h := New(Options{DB: r, NoShutdownHook: true})
	t.Cleanup(h.Stop)
	id, _ := h.EmitAsync(bg(), "e", nil, EmitOptions{Queue: "q1"})
	if got := tr.take()[0][0]; got != "SET queues:q1:"+id+":waiting" {
		t.Fatalf("first command = %q", got)
	}
}

func TestRoundTripsEmitBatch(t *testing.T) {
	t.Parallel()
	r, tr := newTestRedis(t, newRespServer(t))
	h := New(Options{DB: r, JobStateTTL: time.Minute, ClaimCount: 2, NoShutdownHook: true})
	t.Cleanup(h.Stop)

	ids, err := h.EmitBatch(bg(), []BatchEntry{
		{Event: "b", Data: map[string]int{"i": 1}, Options: EmitOptions{Queue: "bq"}},
		{Event: "b", Data: map[string]int{"i": 2}, Options: EmitOptions{Queue: "bq"}},
		{Event: "b", Data: map[string]int{"i": 3}, Options: EmitOptions{Queue: "bq"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	st := func(i int) string { return "queues:bq:" + ids[i] + ":waiting" }
	// One transaction per chunk of ClaimCount: every record and index entry,
	// then every queue entry.
	assertTrips(t, "a batch of three in chunks of two", tr.take(), [][]string{
		{
			"MULTI",
			"SET " + st(0) + " EX", "ZADD hound:idx:bq:waiting " + st(0), "ZADD hound:queues bq",
			"SET " + st(1) + " EX", "ZADD hound:idx:bq:waiting " + st(1),
			"ZADD queues:bq:q " + ids[0], "ZADD queues:bq:q " + ids[1],
			"EXEC",
		},
		{
			"MULTI",
			"SET " + st(2) + " EX", "ZADD hound:idx:bq:waiting " + st(2),
			"ZADD queues:bq:q " + ids[2],
			"EXEC",
		},
	})
}

// roundTripWorker is a Hound over the wire with its poll loop parked: the
// test drives one claim-and-process cycle by hand, so the trace holds exactly
// that cycle and nothing from a background poll or the Reaper.
func roundTripWorker(t *testing.T, mod ...func(*Options)) (*Hound, *tracer, *Redis) {
	t.Helper()
	r, tr := newTestRedis(t, newRespServer(t))
	o := Options{DB: r, JobStateTTL: time.Minute, Concurrency: 5, PollInterval: time.Hour, NoShutdownHook: true}
	for _, m := range mod {
		m(&o)
	}
	h := New(o)
	t.Cleanup(h.Stop)
	return h, tr, r
}

// runOnce claims from queue and processes what it finds, synchronously —
// the body of one consumer iteration.
func runOnce(t *testing.T, h *Hound, queue string) {
	t.Helper()
	proc := newProcessor(h.base, h.o, []string{queue}, h.handle, h.log)
	for _, m := range proc.consumer.claimFrom(queue) {
		_ = proc.consumer.process(m)
	}
}

func TestRoundTripsProcessToCompletion(t *testing.T) {
	t.Parallel()
	h, tr, _ := roundTripWorker(t)
	h.On("job.ok", func(c *Ctx) error { return nil }, HandlerOptions{Queue: "work"})
	id, _ := h.EmitAsync(bg(), "job.ok", nil)
	tr.take()

	runOnce(t, h, "work")
	trips := tr.take()
	if len(trips) != 6 {
		t.Fatalf("a job took %d round trips from claim to ack, want 6:\n%v", len(trips), trips)
	}
	base := "queues:work:" + id
	completed := trips[4][1][len("SET "):strings.LastIndex(trips[4][1], " EX")]
	if !strings.HasPrefix(completed, base+":completed:") {
		t.Fatalf("terminal key = %q", completed)
	}
	assertTrips(t, "claim → run → complete", trips, [][]string{
		{"EVAL queues:work:q queues:work:processing"},
		{"GET " + base + ":waiting", "GET " + base + ":delayed", "GET " + base + ":processing"},
		{"GET queues:work:paused", "GET " + base + ":waiting"},
		{"DEL " + base + ":waiting", "SET " + base + ":processing EX", "ZREM hound:idx:work:waiting " + base + ":waiting", "ZADD hound:idx:work:processing " + base + ":processing"},
		{"DEL " + base + ":processing", "SET " + completed + " EX", "ZREM hound:idx:work:processing " + base + ":processing", "ZADD hound:idx:work:completed " + completed},
		{"ZREM queues:work:processing " + id},
	})
}

func TestRoundTripsEmptyPollIsOneEval(t *testing.T) {
	t.Parallel()
	h, tr, _ := roundTripWorker(t)
	h.On("idle", func(c *Ctx) error { return nil }, HandlerOptions{Queue: "idle"})
	runOnce(t, h, "idle")
	assertTrips(t, "a poll that finds nothing", tr.take(), [][]string{
		{"EVAL queues:idle:q queues:idle:processing"},
	})
}

func TestRoundTripsFailWithoutRetry(t *testing.T) {
	t.Parallel()
	h, tr, _ := roundTripWorker(t)
	h.On("job.bad", func(c *Ctx) error { return fmt.Errorf("boom") }, HandlerOptions{Queue: "work"})
	id, _ := h.EmitAsync(bg(), "job.bad", nil)
	tr.take()

	runOnce(t, h, "work")
	trips := tr.take()
	if len(trips) != 6 {
		t.Fatalf("a failing job took %d round trips, want 6:\n%v", len(trips), trips)
	}
	base := "queues:work:" + id
	if !strings.HasPrefix(trips[4][1], "SET "+base+":failed:") || !strings.HasPrefix(trips[4][0], "DEL "+base+":processing") {
		t.Fatalf("failure transition = %v", trips[4])
	}
	if trips[5][0] != "ZREM queues:work:processing "+id {
		t.Fatalf("nack = %v", trips[5])
	}
}

func TestRoundTripsRetry(t *testing.T) {
	t.Parallel()
	h, tr, _ := roundTripWorker(t)
	h.On("job.retry", func(c *Ctx) error { return fmt.Errorf("again") }, HandlerOptions{Queue: "work"})
	id, _ := h.EmitAsync(bg(), "job.retry", nil, EmitOptions{Attempts: 2, RetryDelay: time.Hour})
	tr.take()

	runOnce(t, h, "work")
	trips := tr.take()
	base := "queues:work:" + id
	// After the handler fails: the failed execution is recorded, then the
	// retry is one write for the record, one for the queue, one to release.
	tail := trips[len(trips)-3:]
	assertTrips(t, "the retry", tail, [][]string{
		{"SET " + base + ":delayed EX", "ZADD hound:idx:work:delayed " + base + ":delayed", "ZADD hound:queues work"},
		{"ZADD queues:work:q " + id},
		{"ZREM queues:work:processing " + id},
	})
}

func TestRoundTripsReaperSweep(t *testing.T) {
	t.Parallel()
	r, tr := newTestRedis(t, newRespServer(t))
	ctx := bg()
	// A job claimed 10 minutes ago whose worker died mid-handler.
	key := stateKey("work", "stuck", Processing)
	_, _ = r.Set(ctx, key, `{"id":"stuck","state":{"name":"e","queue":"work"}}`)
	_, _ = r.ZAdd(ctx, pKey("work"), float64(nowMs()-600_000), "stuck")
	tr.take()

	reap := newReaper(ctx, Options{DB: r, VisibilityTimeout: 30 * time.Second, MaxReclaims: 5, JobStateTTL: time.Minute}, []string{"work"}, New(Options{DB: r, NoShutdownHook: true}).log)
	reap.sweep()
	assertTrips(t, "a sweep that reclaims one job", tr.take(), [][]string{
		{"ZREMRANGEBYSCORE hound:idx:work:processing"},
		{"ZREMRANGEBYSCORE hound:idx:work:waiting"},
		{"ZREMRANGEBYSCORE hound:idx:work:delayed"},
		{"ZREMRANGEBYSCORE hound:idx:work:completed"},
		{"ZREMRANGEBYSCORE hound:idx:work:failed"},
		{"ZRANGEBYSCORE queues:work:processing"},
		{"GET " + key},
		{"SET " + key + " EX", "ZADD hound:idx:work:processing " + key},
		{"ZREM queues:work:processing stuck", "ZADD queues:work:q stuck"},
	})
}

func TestRoundTripsCronTick(t *testing.T) {
	t.Parallel()
	h, tr, _ := roundTripWorker(t)
	h.On("cron.tick", func(c *Ctx) error { return nil }, HandlerOptions{Queue: "sched", Repeat: Cron("* * * * *")})
	if err := h.scheduleCron(bg(), h.cron[0]); err != nil {
		t.Fatal(err)
	}
	trips := tr.take()
	// Scheduling a cron nobody has scheduled: look for the pending tick, then
	// an ordinary emit.
	if len(trips) < 2 {
		t.Fatalf("scheduleCron = %v", trips)
	}
	last := trips[len(trips)-1]
	if !strings.HasPrefix(last[0], "ZADD queues:sched:q ") {
		t.Fatalf("the last write of scheduleCron = %v, want the queue entry", last)
	}
}

// TestEngineOverTheWire is the whole thing through the client: emit, claim,
// run, retry, finish, wait — against the RESP server rather than Memory
// directly, with the real poll loop.
func TestEngineOverTheWire(t *testing.T) {
	t.Parallel()
	s := newRespServer(t)
	r, _ := newTestRedis(t, s)
	exerciseEngine(t, r)
}

// exerciseEngine is what both the wire test and the live test run.
func exerciseEngine(t *testing.T, db *Redis) {
	t.Helper()
	prefix := "t" + execID() // a queue of this run's own, on a shared server
	broker := NewBroker(db)
	h := New(Options{DB: db, Broker: broker, Concurrency: 10, PollInterval: 30 * time.Millisecond, JobStateTTL: time.Minute, NoShutdownHook: true})
	t.Cleanup(h.Stop)
	m := NewManagement(db, h)
	// Reset empties a queue and, as in hound, leaves it in the registry: on a
	// server this test shares, that would be one stale name per run.
	t.Cleanup(func() {
		_ = m.Queues.Reset(bg(), prefix)
		_, _ = db.ZRem(bg(), queueRegistryKey, prefix)
	})

	var mu sync.Mutex
	attempts := map[string]int{}
	h.On(prefix+".flaky", func(c *Ctx) error {
		mu.Lock()
		attempts[c.ID]++
		n := attempts[c.ID]
		mu.Unlock()
		if n < 2 {
			return fmt.Errorf("first attempt fails")
		}
		return nil
	}, HandlerOptions{Queue: prefix})
	h.On(prefix+".bad", func(c *Ctx) error { return fmt.Errorf("always") }, HandlerOptions{Queue: prefix})
	if err := h.Start(bg()); err != nil {
		t.Fatal(err)
	}

	id, err := h.EmitAndWait(bg(), prefix+".flaky", map[string]int{"n": 1}, EmitOptions{Attempts: 2, RetryDelay: 10 * time.Millisecond, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("a job that succeeds on its retry: %v", err)
	}
	if _, err := h.EmitAndWait(bg(), prefix+".bad", nil, EmitOptions{Timeout: 10 * time.Second}); err == nil || err.Error() != "always" {
		t.Fatalf("a job that fails: err = %v", err)
	}

	entries := make([]BatchEntry, 25)
	for i := range entries {
		entries[i] = BatchEntry{Event: prefix + ".flaky", Data: map[string]int{"batch": i}, Options: EmitOptions{Attempts: 2, RetryDelay: 10 * time.Millisecond}}
	}
	if ids, err := h.EmitBatch(bg(), entries); err != nil || len(ids) != 25 {
		t.Fatalf("EmitBatch = %d ids, %v", len(ids), err)
	}
	eventually(t, 15*time.Second, "the batch to finish", func() bool {
		st, err := m.Queues.Stats(bg(), prefix)
		return err == nil && st.Completed == 26 && st.Waiting == 0 && st.Delayed == 0 && st.Processing == 0
	})

	// Find reads the indexes, whose scores are transition times: the retried
	// job's newest record is its completed one.
	found, err := m.Jobs.Find(bg(), FindJobsOptions{Queue: prefix, Status: Completed})
	if err != nil || len(found) != 26 {
		t.Fatalf("Jobs.Find(completed) = %d records, %v", len(found), err)
	}
	var job *JobRecord
	for i := range found {
		if found[i].ID == id {
			job = &found[i]
		}
	}
	if job == nil || job.RetriedAttempts != 1 || job.Name != prefix+".flaky" {
		t.Fatalf("the retried job's completed record = %+v", job)
	}
	// Every failed attempt leaves a failed execution behind, as in hound: the
	// 26 jobs that failed once and the one that only ever fails.
	if st, _ := m.Queues.Stats(bg(), prefix); st.Failed != 27 {
		t.Fatalf("stats = %+v, want 27 jobs with a failed execution", st)
	}
	if n, _ := db.ZCard(bg(), pKey(prefix)); n != 0 {
		t.Fatalf("%d jobs left in the processing set", n)
	}
}

// TestLiveRedis runs the client and the engine against a real server:
//
//	REDIS_URL=redis://127.0.0.1:6379/15 go test ./core/jobs -run TestLiveRedis -v
//
// It writes under queue names of its own and resets them, but give it a
// database that holds nothing you want.
func TestLiveRedis(t *testing.T) {
	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL not set")
	}
	db, err := NewRedis(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	t.Run("claim script", func(t *testing.T) {
		q := "t" + execID()
		store := queueStore{db}
		t.Cleanup(func() { _ = store.deleteQueue(bg(), q) })
		now := float64(nowMs())
		_ = store.enqueue(bg(), q, "due", now-1000)
		_ = store.enqueue(bg(), q, "later", now+3_600_000)
		ids, err := store.claim(bg(), q, 10)
		if err != nil || len(ids) != 1 || ids[0] != "due" {
			t.Fatalf("claim = %v, %v", ids, err)
		}
		if n, _ := store.processingCount(bg(), q); n != 1 {
			t.Fatalf("processing = %d", n)
		}
	})

	t.Run("pub/sub", func(t *testing.T) {
		ch := "t" + execID()
		got := make(chan string, 1)
		b := NewBroker(db)
		stop := b.Subscribe(ch, func(raw json.RawMessage) { got <- string(raw) })
		defer stop()
		eventually(t, 5*time.Second, "a published message", func() bool {
			b.Publish(ch, map[string]int{"n": 1})
			select {
			case m := <-got:
				return m == `{"n":1}`
			case <-time.After(100 * time.Millisecond):
				return false
			}
		})
	})

	t.Run("engine", func(t *testing.T) { exerciseEngine(t, db) })

	t.Run("full handler", func(t *testing.T) {
		prefix := "t" + execID()
		h := New(Options{DB: db, Concurrency: 6, PollInterval: 5 * time.Millisecond, JobStateTTL: time.Minute, NoShutdownHook: true})
		t.Cleanup(func() {
			h.Stop()
			_ = NewManagement(db, h).Queues.Reset(bg(), prefix+"-one")
			_, _ = db.ZRem(bg(), queueRegistryKey, prefix+"-one")
		})
		exerciseFullHandler(t, h, db, prefix, 200)
	})

	t.Run("cron fan-out", func(t *testing.T) {
		prefix := "t" + execID()
		h := New(Options{DB: db, Concurrency: 4, PollInterval: 50 * time.Millisecond, JobStateTTL: time.Minute, NoShutdownHook: true})
		m := NewManagement(db, h)
		t.Cleanup(func() {
			h.Stop()
			for _, q := range []string{prefix + "-tasks", prefix + "-cron"} {
				_ = m.Queues.Reset(bg(), q)
				_, _ = db.ZRem(bg(), queueRegistryKey, q)
			}
		})
		exerciseFanOut(t, h, prefix)
	})
}
