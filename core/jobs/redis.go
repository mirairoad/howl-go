package jobs

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Redis is Storage over the Redis protocol, written against the standard
// library: one connection, RESP2, and the dozen commands the engine uses.
//
// It is here, rather than a dependency on a client library, for the reason
// db/pg takes anything with QueryContext: the framework's go.mod has one
// dependency. The trade is honest — this is not a general Redis client. There
// is no cluster support, no sentinel, no RESP3, no connection pool. What it
// does have is the property the engine was tuned around: requests from every
// goroutine are written to one socket in order and answered in order, so ten
// handlers finishing at once are ten requests in flight on one connection
// rather than ten waiting their turn. That is how ioredis behaves under hound,
// and why the round-trip counts in this package mean what they say.
//
// An application that already has a Redis client — or needs cluster — should
// implement Storage over it instead; the interface is small on purpose.
type Redis struct {
	o RedisOptions

	mu     sync.Mutex // serialises writes, and connecting
	conn   *redisConn
	closed bool

	sub redisSub

	// trace, when set, sees every round trip as it is written: the commands
	// of one write. Tests assert the engine's sequences against hound's with
	// it; nothing else sets it.
	trace func(cmds [][]any)
}

// RedisOptions are the connection settings. NewRedis fills them from a URL.
type RedisOptions struct {
	// Addr is host:port. Default 127.0.0.1:6379.
	Addr     string
	Username string
	Password string
	DB       int
	// TLS, when set, wraps the connection. NewRedis sets it for rediss://.
	TLS *tls.Config
	// DialTimeout defaults to 5s.
	DialTimeout time.Duration
}

// NewRedis parses a redis:// or rediss:// URL —
// redis://[user:password@]host[:port][/db] — and returns a client. It does not
// connect: the first command does, and so does the one after a dropped
// connection.
func NewRedis(rawURL string) (*Redis, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("jobs: redis url: %w", err)
	}
	if u.Scheme != "redis" && u.Scheme != "rediss" {
		return nil, fmt.Errorf("jobs: redis url must start with redis:// or rediss://, got %q", u.Scheme)
	}
	o := RedisOptions{Addr: u.Host}
	if u.Port() == "" {
		o.Addr = net.JoinHostPort(u.Hostname(), "6379")
	}
	if u.User != nil {
		o.Username = u.User.Username()
		o.Password, _ = u.User.Password()
	}
	if db := strings.Trim(u.Path, "/"); db != "" {
		n, err := strconv.Atoi(db)
		if err != nil {
			return nil, fmt.Errorf("jobs: redis url: database %q is not a number", db)
		}
		o.DB = n
	}
	if u.Scheme == "rediss" {
		o.TLS = &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}
	}
	return NewRedisWith(o), nil
}

// NewRedisWith returns a client for explicit options.
func NewRedisWith(o RedisOptions) *Redis {
	if o.Addr == "" {
		o.Addr = "127.0.0.1:6379"
	}
	if o.DialTimeout <= 0 {
		o.DialTimeout = 5 * time.Second
	}
	r := &Redis{o: o}
	r.sub.r = r
	return r
}

// ErrClosed is returned by every call after Close.
var ErrClosed = errors.New("jobs: redis: Connection is closed")

// redisError is an error reply from the server (-ERR …), as opposed to the
// transport failing.
type redisError string

func (e redisError) Error() string { return string(e) }

type redisConn struct {
	nc net.Conn
	br *bufio.Reader

	mu      sync.Mutex
	pending []*redisCall
	dead    bool
}

type redisCall struct {
	want    int
	replies []any
	done    chan error
}

// fail ends the connection and every request still waiting on it.
func (c *redisConn) fail(err error) {
	c.mu.Lock()
	if c.dead {
		c.mu.Unlock()
		return
	}
	c.dead = true
	pending := c.pending
	c.pending = nil
	c.mu.Unlock()
	_ = c.nc.Close()
	for _, call := range pending {
		call.done <- err
	}
}

func (c *redisConn) isDead() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dead
}

// read is the connection's one reader. Replies come back in the order the
// requests were written, so each one belongs to the call at the head of the
// queue until that call has all of its own.
func (c *redisConn) read() {
	for {
		v, err := readReply(c.br)
		if err != nil {
			c.fail(err)
			return
		}
		c.mu.Lock()
		if len(c.pending) == 0 {
			c.mu.Unlock()
			c.fail(errors.New("jobs: redis: reply with no request waiting"))
			return
		}
		call := c.pending[0]
		call.replies = append(call.replies, v)
		finished := len(call.replies) == call.want
		if finished {
			c.pending = c.pending[1:]
		}
		c.mu.Unlock()
		if finished {
			call.done <- nil
		}
	}
}

// dial opens a connection and runs the handshake. Used for the command
// connection and for the subscriber's.
func (r *Redis) dial(ctx context.Context) (net.Conn, *bufio.Reader, error) {
	d := net.Dialer{Timeout: r.o.DialTimeout}
	var nc net.Conn
	var err error
	if r.o.TLS != nil {
		nc, err = (&tls.Dialer{NetDialer: &d, Config: r.o.TLS}).DialContext(ctx, "tcp", r.o.Addr)
	} else {
		nc, err = d.DialContext(ctx, "tcp", r.o.Addr)
	}
	if err != nil {
		return nil, nil, err
	}
	br := bufio.NewReaderSize(nc, 64<<10)

	var hello [][]any
	if r.o.Password != "" {
		if r.o.Username != "" {
			hello = append(hello, []any{"AUTH", r.o.Username, r.o.Password})
		} else {
			hello = append(hello, []any{"AUTH", r.o.Password})
		}
	}
	if r.o.DB != 0 {
		hello = append(hello, []any{"SELECT", r.o.DB})
	}
	if len(hello) > 0 {
		_ = nc.SetDeadline(time.Now().Add(r.o.DialTimeout))
		if _, err := nc.Write(encodeCommands(hello)); err != nil {
			_ = nc.Close()
			return nil, nil, err
		}
		for range hello {
			v, err := readReply(br)
			if err == nil {
				if e, isErr := v.(redisError); isErr {
					err = e
				}
			}
			if err != nil {
				_ = nc.Close()
				return nil, nil, fmt.Errorf("jobs: redis handshake: %w", err)
			}
		}
		_ = nc.SetDeadline(time.Time{})
	}
	return nc, br, nil
}

// do sends commands as one write and waits for one reply each: a round trip,
// whatever len(cmds) is.
func (r *Redis) do(ctx context.Context, cmds [][]any) ([]any, error) {
	if len(cmds) == 0 {
		return nil, nil
	}
	if r.trace != nil {
		r.trace(cmds)
	}
	buf := encodeCommands(cmds)
	call := &redisCall{want: len(cmds), replies: make([]any, 0, len(cmds)), done: make(chan error, 1)}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, ErrClosed
	}
	if r.conn == nil || r.conn.isDead() {
		nc, br, err := r.dial(ctx)
		if err != nil {
			r.mu.Unlock()
			return nil, err
		}
		r.conn = &redisConn{nc: nc, br: br}
		go r.conn.read()
	}
	c := r.conn
	// Queued before it is written, under the lock that orders the writes: the
	// reader matches replies to calls by position, so the two orders must be
	// the same one.
	c.mu.Lock()
	if c.dead {
		c.mu.Unlock()
		r.mu.Unlock()
		return nil, io.ErrUnexpectedEOF
	}
	c.pending = append(c.pending, call)
	c.mu.Unlock()
	_, werr := c.nc.Write(buf)
	r.mu.Unlock()
	if werr != nil {
		c.fail(werr)
	}

	select {
	case err := <-call.done:
		if err != nil {
			return nil, err
		}
		return call.replies, nil
	case <-ctx.Done():
		// The reply still arrives and is dropped into the buffered channel;
		// the connection stays in step.
		return nil, ctx.Err()
	}
}

func (r *Redis) one(ctx context.Context, args ...any) (any, error) {
	res, err := r.do(ctx, [][]any{args})
	if err != nil {
		return nil, err
	}
	if e, ok := res[0].(redisError); ok {
		return nil, e
	}
	return res[0], nil
}

// ─── Storage ────────────────────────────────────────────────────────────────

func (r *Redis) Get(ctx context.Context, key string) (string, bool, error) {
	v, err := r.one(ctx, "GET", key)
	if err != nil || v == nil {
		return "", false, err
	}
	s, _ := v.(string)
	return s, true, nil
}

func (r *Redis) Set(ctx context.Context, key, value string, args ...any) (bool, error) {
	v, err := r.one(ctx, append([]any{"SET", key, value}, args...)...)
	return v != nil, err
}

func (r *Redis) Del(ctx context.Context, keys ...string) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	return r.int(ctx, strArgs("DEL", "", keys)...)
}

func (r *Redis) ZAdd(ctx context.Context, key string, score float64, member string) (int64, error) {
	return r.int(ctx, "ZADD", key, score, member)
}

func (r *Redis) ZRangeByScore(ctx context.Context, key, min, max string, withScores bool) ([]string, error) {
	args := []any{"ZRANGEBYSCORE", key, min, max}
	if withScores {
		args = append(args, "WITHSCORES")
	}
	v, err := r.one(ctx, args...)
	return toStrings(v), err
}

func (r *Redis) ZRem(ctx context.Context, key string, members ...string) (int64, error) {
	if len(members) == 0 {
		return 0, nil
	}
	return r.int(ctx, strArgs("ZREM", key, members)...)
}

func (r *Redis) ZRemRangeByScore(ctx context.Context, key, min, max string) (int64, error) {
	return r.int(ctx, "ZREMRANGEBYSCORE", key, min, max)
}

func (r *Redis) ZCard(ctx context.Context, key string) (int64, error) {
	return r.int(ctx, "ZCARD", key)
}

func (r *Redis) ZScore(ctx context.Context, key, member string) (string, bool, error) {
	v, err := r.one(ctx, "ZSCORE", key, member)
	if err != nil || v == nil {
		return "", false, err
	}
	s, _ := v.(string)
	return s, true, nil
}

// Eval sends the script itself every time, as ioredis's eval does. EVALSHA
// would save the bytes and cost a fallback path for the server that has never
// seen the script; the claim script is 400 bytes.
func (r *Redis) Eval(ctx context.Context, script string, keys []string, args ...any) (any, error) {
	cmd := []any{"EVAL", script, len(keys)}
	for _, k := range keys {
		cmd = append(cmd, k)
	}
	v, err := r.one(ctx, append(cmd, args...)...)
	if err != nil {
		return nil, err
	}
	if list, ok := v.([]any); ok {
		return toStrings(list), nil
	}
	return v, nil
}

func (r *Redis) Scan(ctx context.Context, cursor, pattern string, count int) (string, []string, error) {
	v, err := r.one(ctx, "SCAN", cursor, "MATCH", pattern, "COUNT", count)
	if err != nil {
		return "0", nil, err
	}
	parts, _ := v.([]any)
	if len(parts) != 2 {
		return "0", nil, errors.New("jobs: redis: unexpected SCAN reply")
	}
	next, _ := parts[0].(string)
	return next, toStrings(parts[1]), nil
}

func (r *Redis) int(ctx context.Context, args ...any) (int64, error) {
	v, err := r.one(ctx, args...)
	n, _ := v.(int64)
	return n, err
}

func strArgs(cmd, key string, rest []string) []any {
	out := make([]any, 0, len(rest)+2)
	out = append(out, cmd)
	if key != "" {
		out = append(out, key)
	}
	for _, s := range rest {
		out = append(out, s)
	}
	return out
}

func toStrings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// Close closes the connection and the subscriber's. Calls in flight fail.
func (r *Redis) Close() error {
	r.mu.Lock()
	r.closed = true
	c := r.conn
	r.conn = nil
	r.mu.Unlock()
	if c != nil {
		c.fail(ErrClosed)
	}
	r.sub.close()
	return nil
}

// ─── Pipeline / Multi ───────────────────────────────────────────────────────

type redisPipeline struct {
	r     *Redis
	cmds  [][]any
	multi bool
}

func (r *Redis) Pipeline() Pipeline { return &redisPipeline{r: r} }
func (r *Redis) Multi() Pipeline    { return &redisPipeline{r: r, multi: true} }

func (p *redisPipeline) Get(key string) { p.cmds = append(p.cmds, []any{"GET", key}) }
func (p *redisPipeline) Set(key, value string, args ...any) {
	p.cmds = append(p.cmds, append([]any{"SET", key, value}, args...))
}
func (p *redisPipeline) Del(keys ...string) { p.cmds = append(p.cmds, strArgs("DEL", "", keys)) }
func (p *redisPipeline) ZAdd(key string, score float64, member string) {
	p.cmds = append(p.cmds, []any{"ZADD", key, score, member})
}
func (p *redisPipeline) ZRem(key string, members ...string) {
	p.cmds = append(p.cmds, strArgs("ZREM", key, members))
}

func (p *redisPipeline) Exec(ctx context.Context) ([]Result, error) {
	cmds := p.cmds
	p.cmds = nil
	if len(cmds) == 0 {
		return nil, nil
	}
	if !p.multi {
		replies, err := p.r.do(ctx, cmds)
		if err != nil {
			return nil, err
		}
		return toResults(replies), nil
	}

	// MULTI, the commands and EXEC in a single write — one round trip, as
	// ioredis sends a transaction. Only EXEC's reply carries results; the
	// rest are +OK and +QUEUED.
	wrapped := make([][]any, 0, len(cmds)+2)
	wrapped = append(wrapped, []any{"MULTI"})
	wrapped = append(wrapped, cmds...)
	wrapped = append(wrapped, []any{"EXEC"})
	replies, err := p.r.do(ctx, wrapped)
	if err != nil {
		return nil, err
	}
	switch exec := replies[len(replies)-1].(type) {
	case redisError:
		// EXECABORT: a command was refused at queue time. Say which.
		for _, q := range replies[1 : len(replies)-1] {
			if e, ok := q.(redisError); ok {
				return nil, e
			}
		}
		return nil, exec
	case []any:
		return toResults(exec), nil
	}
	return nil, errors.New("emitBatch: transaction discarded")
}

func toResults(replies []any) []Result {
	out := make([]Result, len(replies))
	for i, v := range replies {
		switch t := v.(type) {
		case nil:
		case redisError:
			out[i].Err = t
		case string:
			out[i] = Result{Value: t, OK: true}
		case int64:
			out[i] = Result{Value: fmtInt(t), OK: true}
		default:
			out[i].OK = true
		}
	}
	return out
}

// ─── Pub/sub ────────────────────────────────────────────────────────────────

// Publish is an ordinary command, on the ordinary connection.
func (r *Redis) Publish(ctx context.Context, channel, message string) error {
	_, err := r.one(ctx, "PUBLISH", channel, message)
	return err
}

// Subscribe, Unsubscribe and OnMessage use a second connection that this
// client opens for the purpose: a Redis connection that has subscribed can run
// nothing else. It reconnects and resubscribes by itself, and a message
// published while it was down is gone — pub/sub has no memory, which is the
// Broker's contract too.
func (r *Redis) Subscribe(channels ...string) error   { return r.sub.change("SUBSCRIBE", channels) }
func (r *Redis) Unsubscribe(channels ...string) error { return r.sub.change("UNSUBSCRIBE", channels) }
func (r *Redis) OnMessage(fn func(channel, message string)) {
	r.sub.mu.Lock()
	r.sub.listeners = append(r.sub.listeners, fn)
	r.sub.mu.Unlock()
}

// Duplicate returns a second client with the same settings.
func (r *Redis) Duplicate() PubSub { return NewRedisWith(r.o) }

type redisSub struct {
	r *Redis

	mu        sync.Mutex
	channels  map[string]bool
	listeners []func(channel, message string)
	nc        net.Conn
	running   bool
	closed    bool
}

func (s *redisSub) change(cmd string, channels []string) error {
	if len(channels) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.channels == nil {
		s.channels = map[string]bool{}
	}
	for _, ch := range channels {
		if cmd == "SUBSCRIBE" {
			s.channels[ch] = true
		} else {
			delete(s.channels, ch)
		}
	}
	if !s.running {
		s.running = true
		go s.loop()
		return nil // the loop subscribes to everything on connect
	}
	if s.nc != nil {
		if _, err := s.nc.Write(encodeCommands([][]any{strArgs(cmd, "", channels)})); err != nil {
			_ = s.nc.Close() // the loop notices, reconnects and resubscribes
		}
	}
	return nil
}

func (s *redisSub) loop() {
	backoff := 100 * time.Millisecond
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()

		nc, br, err := s.r.dial(context.Background())
		if err == nil {
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				_ = nc.Close()
				return
			}
			s.nc = nc
			if len(s.channels) > 0 {
				all := make([]string, 0, len(s.channels))
				for ch := range s.channels {
					all = append(all, ch)
				}
				_, err = nc.Write(encodeCommands([][]any{strArgs("SUBSCRIBE", "", all)}))
			}
			s.mu.Unlock()
		}
		if err == nil {
			backoff = 100 * time.Millisecond
			err = s.read(br)
		}

		s.mu.Lock()
		if s.nc != nil {
			_ = s.nc.Close()
			s.nc = nil
		}
		closed := s.closed
		s.mu.Unlock()
		if closed {
			return
		}
		time.Sleep(backoff)
		if backoff *= 2; backoff > 5*time.Second {
			backoff = 5 * time.Second
		}
	}
}

func (s *redisSub) read(br *bufio.Reader) error {
	for {
		v, err := readReply(br)
		if err != nil {
			return err
		}
		push, _ := v.([]any)
		if len(push) != 3 {
			continue
		}
		if kind, _ := push[0].(string); kind != "message" {
			continue // subscribe / unsubscribe acknowledgements
		}
		channel, _ := push[1].(string)
		message, _ := push[2].(string)
		s.mu.Lock()
		listeners := append([]func(string, string){}, s.listeners...)
		s.mu.Unlock()
		for _, fn := range listeners {
			fn(channel, message)
		}
	}
}

func (s *redisSub) close() {
	s.mu.Lock()
	s.closed = true
	if s.nc != nil {
		_ = s.nc.Close()
	}
	s.mu.Unlock()
}

// ─── RESP ───────────────────────────────────────────────────────────────────

func encodeCommands(cmds [][]any) []byte {
	b := make([]byte, 0, 128*len(cmds))
	for _, cmd := range cmds {
		b = append(b, '*')
		b = strconv.AppendInt(b, int64(len(cmd)), 10)
		b = append(b, '\r', '\n')
		for _, arg := range cmd {
			var s string
			switch v := arg.(type) {
			case string:
				s = v
			case int:
				s = strconv.Itoa(v)
			case int64:
				s = fmtInt(v)
			case float64:
				s = fmtScore(v)
			default:
				s = fmt.Sprint(v)
			}
			b = append(b, '$')
			b = strconv.AppendInt(b, int64(len(s)), 10)
			b = append(b, '\r', '\n')
			b = append(b, s...)
			b = append(b, '\r', '\n')
		}
	}
	return b
}

// readReply reads one RESP2 value: a string, an int64, nil, a []any, or a
// redisError — returned as a value, because inside a pipeline an error reply
// is one command's answer and not the end of the connection.
func readReply(br *bufio.Reader) (any, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 3 || line[len(line)-2] != '\r' {
		return nil, errors.New("jobs: redis: malformed reply")
	}
	body := line[1 : len(line)-2]
	switch line[0] {
	case '+':
		return body, nil
	case '-':
		return redisError(body), nil
	case ':':
		n, err := strconv.ParseInt(body, 10, 64)
		return n, err
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		return string(buf[:n]), nil
	case '*':
		n, err := strconv.Atoi(body)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		list := make([]any, n)
		for i := range list {
			if list[i], err = readReply(br); err != nil {
				return nil, err
			}
		}
		return list, nil
	}
	return nil, fmt.Errorf("jobs: redis: unexpected reply type %q", line[0])
}
