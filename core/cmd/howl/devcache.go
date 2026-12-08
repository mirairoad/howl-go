package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// The build cache
//
// Go keeps every package it has ever compiled and trims an entry only after
// five days unused. That suits a toolchain run a few dozen times a day. The dev
// server runs it on every save, and every save leaves a new archive of each
// package downstream of the edit — including the one that embeds client/public,
// which holds views.wasm, which that same save just rewrote. Measured on
// examples/toy_app: 7.7 MB per saved page, 6.7 MB of it that one archive (the
// embed has since left the dev build — see devTag — and it is 1.25 MB). An
// app embedding 15 MB of assets from package main leaves more than twice that,
// on every save of anything. Nothing reads any of it again, and Go holds it for
// five days: a few hundred saves a day is tens of gigabytes, on a disk that
// belongs to someone else.
//
// So the dev server builds in a cache of its own and collects it. Not Go's
// default one: collecting means deleting whatever this build did not use, and
// in the shared cache that is every other Go project on the machine.
//
// The collection is a mark and sweep that borrows Go's own bookkeeping. Go
// refreshes an entry's mtime whenever a build uses it, unless the mtime is
// already less than an hour old. So: age every entry past that hour, let a
// build run, and whatever is still old afterwards was not used. Nothing here
// reads the cache's contents or knows its format beyond the two file suffixes
// Go's own trim goes by.
// ---------------------------------------------------------------------------

const (
	// cacheAged is how far back the mark pushes every entry, and cacheProven
	// how recent an entry must be afterwards to survive. Go's threshold for
	// refreshing an mtime is one hour (mtimeInterval in cmd/go/internal/cache);
	// ageing by two leaves an hour of slack on either side of it.
	cacheAged   = 2 * time.Hour
	cacheProven = time.Hour

	// A session file is rewritten every beat and believed for five. The gap is
	// a laptop lid: a dev server that slept is not one that exited.
	sessionBeat = time.Minute
	sessionTTL  = 5 * time.Minute

	// How many collections in a row may fail their own check before the cache
	// is left alone for good. One can be bad luck — a lock stolen from a build
	// that outlived sessionTTL — and three cannot.
	cacheStrikes = 3
)

// devSession is what another dev server needs to know to keep this one's
// packages alive when it collects the cache they share.
type devSession struct {
	Root string `json:"root"`
	Pkg  string `json:"pkg"`
}

type buildCache struct {
	dir      string // GOCACHE for every go command dev runs; "" is Go's own, never collected
	sessions string // one file per running dev server sharing dir
	lock     string // held by the one dev server with a collection open
	max      int64
	self     devSession
	selfFile string

	// prove returns the cache files a session's build depends on, having made
	// Go look each one up. A field so the tests can stand in for the toolchain.
	prove func(devSession) ([]string, error)

	mu      sync.Mutex
	limit   int64     // max, or higher while the live set alone does not fit under it
	due     bool      // over the limit: the next rebuild opens a collection
	marked  time.Time // when the open collection aged the cache; zero when none is open
	busy    bool      // a measure or a sweep is running
	strikes int       // collections in a row that failed their own check
	broken  bool      // too many: the cache is left to Go's own trim
}

// openBuildCache resolves -cache. The default is one cache for every project
// rather than one inside each .howl/: the standard library compiled for the
// host and for wasm is 280 MB, and a checkout per branch would pay it per
// branch.
func openBuildCache(where string, max int64, self devSession) *buildCache {
	if where == "off" {
		return &buildCache{}
	}
	if where == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			slog.Warn("no user cache directory; building in go's own cache, which howl dev does not collect", slog.Any("err", err))
			return &buildCache{}
		}
		where = filepath.Join(base, "howl-go")
	}
	root, err := filepath.Abs(where)
	if err != nil {
		root = where
	}
	c := &buildCache{
		dir:      filepath.Join(root, "build"),
		sessions: filepath.Join(root, "sessions"),
		lock:     filepath.Join(root, "collecting"),
		max:      max,
		limit:    max,
		self:     self,
	}
	c.prove = c.goList
	for _, dir := range []string{c.dir, c.sessions} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			slog.Warn("build cache unavailable; building in go's own, which howl dev does not collect", slog.Any("err", err))
			return &buildCache{}
		}
	}
	c.selfFile = filepath.Join(c.sessions, fmt.Sprintf("%d-%d.json", os.Getpid(), time.Now().UnixNano()))

	if size, _ := c.size(); size == 0 {
		// Otherwise the first build after upgrading looks like a regression.
		slog.Info("build cache is new: this first build compiles the standard library into it, once",
			slog.String("dir", c.dir))
	} else {
		c.due = size > c.limit
	}
	return c
}

// env is what every go command the dev server runs gets on top of its own
// environment. The application itself does not: it is a child, not a build.
func (c *buildCache) env() []string {
	if c.dir == "" {
		return nil
	}
	return []string{"GOCACHE=" + c.dir}
}

// each visits every cache entry. The shape is the one Go's own trim walks: 256
// two-hex-digit directories, entries ending -a (an action) or -d (its output).
// Anything else in there — README, trim.txt, the fuzz corpus — is not ours.
func (c *buildCache) each(fn func(path string, info fs.FileInfo)) {
	for i := 0; i < 256; i++ {
		sub := filepath.Join(c.dir, fmt.Sprintf("%02x", i))
		entries, err := os.ReadDir(sub)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if !strings.HasSuffix(name, "-a") && !strings.HasSuffix(name, "-d") {
				continue
			}
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			fn(filepath.Join(sub, name), info)
		}
	}
}

func (c *buildCache) size() (bytes int64, entries int) {
	c.each(func(_ string, info fs.FileInfo) {
		bytes += onDisk(info)
		entries++
	})
	return bytes, entries
}

// onDisk rounds a file up to the 4 kB block it occupies. Two thirds of the
// entries are action records of about 150 bytes, so their lengths alone
// undercount the toy app's cache by 12 MB — and the limit is a promise about
// the disk, not about the lengths.
func onDisk(info fs.FileInfo) int64 {
	return (info.Size() + 4095) &^ 4095
}

// beforeBuild opens a collection when one is due, by ageing every entry. It
// runs before the build rather than after so that the build itself does most
// of the proving, including the two things only running them can prove: the
// cached fsroutes and templ executables.
//
// One collection at a time across every dev server on the cache. A second mark
// landing between the first one's proof and its sweep ages what was just
// proven, and the first then deletes the lot — seen with two servers on one
// cache and a 400 MB limit, which is what the lock is for.
func (c *buildCache) beforeBuild() {
	if c.dir == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.due || c.busy || c.broken || !c.marked.IsZero() || !c.acquire() {
		return
	}
	now := time.Now()
	old := now.Add(-cacheAged)
	c.each(func(path string, _ fs.FileInfo) {
		os.Chtimes(path, old, old) //nolint:errcheck // an entry that vanished needs no ageing
	})
	c.marked = now
}

// buildFailed abandons the collection the failed build opened. Its packages
// were never looked up, so sweeping behind it would throw away everything
// downstream of the error; and holding the collection open until the error is
// fixed would hold the lock, and every other dev server's cache, for as long
// as that takes. The aged mtimes it leaves are harmless — Go refreshes each on
// next use — and the cache is still over its limit, so the next build reopens.
func (c *buildCache) buildFailed() {
	if c.dir == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.busy || c.marked.IsZero() {
		return // nothing open, or a sweep from the build before is still using it
	}
	c.marked = time.Time{}
	c.release()
}

// acquire takes the collection lock: a file that exists while one is open. A
// lock older than sessionTTL was left by a dev server killed mid-collection —
// a collection is one build long — and is taken over.
func (c *buildCache) acquire() bool {
	for range 2 {
		f, err := os.OpenFile(c.lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			f.Close()
			return true
		}
		info, err := os.Stat(c.lock)
		if err != nil || time.Since(info.ModTime()) < sessionTTL {
			return false
		}
		os.Remove(c.lock) //nolint:errcheck // whoever loses this race fails the O_EXCL above
	}
	return false
}

func (c *buildCache) release() {
	os.Remove(c.lock) //nolint:errcheck
}

// afterBuild follows a build that succeeded: it sweeps if a collection is
// open, and otherwise measures whether the next build should open one. Either
// way it is off the rebuild's path — the browser has already been told.
func (c *buildCache) afterBuild() {
	if c.dir == "" {
		return
	}
	c.mu.Lock()
	if c.busy || c.broken {
		c.mu.Unlock()
		return
	}
	c.busy = true
	marked := c.marked
	c.mu.Unlock()

	go func() {
		defer func() {
			c.mu.Lock()
			c.busy = false
			c.mu.Unlock()
		}()
		if marked.IsZero() {
			size, _ := c.size()
			c.mu.Lock()
			c.due = size > c.limit
			c.mu.Unlock()
			return
		}
		c.sweep(marked)
	}()
}

// sweep deletes what no build has used since the mark.
//
// The build that just ran is not enough proof on its own. Go skips a target
// that is already up to date without consulting its dependencies — a server
// edit leaves views.wasm alone, and the whole wasm standard library would go
// unproven and be compiled again. So every session is asked outright, through
// `go list -export`, which has to look up each archive to report where it is.
//
// Every session, not only this one: two dev servers share the cache, and the
// other one's packages are garbage from here unless it is asked too.
func (c *buildCache) sweep(marked time.Time) {
	// However this ends, the collection is over and the lock is free. A sweep
	// that could not go ahead leaves the cache over its limit, so the next
	// build opens another.
	defer func() {
		c.mu.Lock()
		c.marked = time.Time{}
		c.mu.Unlock()
		c.release()
	}()
	cutoff := marked.Add(-cacheProven)

	var own []string
	for _, s := range c.liveSessions() {
		paths, err := c.prove(s)
		if s != c.self {
			continue // its tree may be mid-edit; what could be proven has been
		}
		if err != nil {
			return
		}
		own = paths
	}

	// The sweep trusts one thing it does not control: that Go refreshes the
	// mtime of an entry it uses. Check it against the files Go has just told us
	// it used. If a single one still carries the aged time, the mtimes mean
	// nothing — a Go release changed the rule, or something else aged the
	// cache under us — and deleting by them would empty the cache. Skip this
	// collection, and after cacheStrikes of them stop collecting; Go's
	// five-day trim still runs here as it does anywhere.
	checked := 0
	for _, p := range own {
		rel, err := filepath.Rel(c.dir, p)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			checked = 0
			break
		}
		checked++
	}
	if checked == 0 {
		c.mu.Lock()
		c.strikes++
		c.broken = c.strikes >= cacheStrikes
		broken := c.broken
		c.mu.Unlock()
		if broken {
			slog.Warn("build cache no longer collected: go did not mark the entries it used. Leaving it to go's own five-day trim",
				slog.String("dir", c.dir))
		}
		return
	}

	var freed, kept int64
	c.each(func(path string, info fs.FileInfo) {
		if !info.ModTime().Before(cutoff) {
			kept += onDisk(info)
			return
		}
		// A failure is a file another process holds open, on the one platform
		// where that blocks a delete. It will still be old next time.
		if os.Remove(path) == nil {
			freed += onDisk(info)
		} else {
			kept += onDisk(info)
		}
	})

	c.mu.Lock()
	c.due = false
	c.strikes = 0
	// If what is live does not fit, collecting on every save would cost a walk
	// and two `go list`s to free nothing. Give it room, and say so once.
	tight := kept > c.max/4*3
	warn := tight && c.limit == c.max
	c.limit = c.max
	if tight {
		c.limit = kept + c.max/4
	}
	c.mu.Unlock()

	slog.Info("build cache", slog.String("freed", megabytes(freed)), slog.String("kept", megabytes(kept)))
	if warn {
		slog.Warn("the build cache's live packages barely fit under -cache-max; raise it to collect less often",
			slog.String("live", megabytes(kept)), slog.String("max", megabytes(c.max)))
	}
}

// goList is the real prove: the cache file of every package a session's two
// builds link, which Go must look up — and therefore mark as used — to report.
// -e because a tree mid-edit still has dependencies worth keeping.
//
// It runs with this process's environment, not the other session's. Two dev
// servers started with different GOFLAGS produce different archives, and the
// other's would not be proven here; it would recompile them once, and be right.
func (c *buildCache) goList(s devSession) ([]string, error) {
	list := func(pkg string, env ...string) ([]string, error) {
		// The same tags as the build, or this proves the archives of a build
		// nobody runs: a package with a howldev twin compiles to a different
		// file, and the one in use would be swept.
		cmd := exec.Command("go", "list", "-e", "-export", "-deps", "-tags", devTags(), "-f", "{{.Export}}", pkg)
		cmd.Dir = s.Root
		cmd.Env = append(append(os.Environ(), c.env()...), env...)
		out, err := cmd.Output()
		return strings.Fields(string(out)), err
	}
	paths, err := list(s.Pkg)
	if err != nil {
		return paths, err
	}
	if info, statErr := os.Stat(filepath.Join(s.Root, "wasm")); statErr == nil && info.IsDir() {
		wasm, err := list("./wasm", "GOOS=js", "GOARCH=wasm")
		return append(paths, wasm...), err
	}
	return paths, nil
}

// ---------------------------------------------------------------------------
// Sessions
//
// Each running dev server keeps a small file beside the cache saying where it
// is, so that whichever of them collects can keep the others' packages. It is
// a heartbeat rather than a pid because a pid cannot be checked portably, and
// a file left by a crash has to stop counting on its own.
// ---------------------------------------------------------------------------

func (c *buildCache) register(ctx context.Context) {
	if c.dir == "" {
		return
	}
	body, _ := json.Marshal(c.self)
	// Rewritten, not touched: a session another server wrongly gave up on —
	// both asleep under the same lid, one woken first — puts itself back.
	beat := func() { os.WriteFile(c.selfFile, body, 0o644) } //nolint:errcheck // unlisted costs a recompile, nothing more
	beat()
	go func() {
		tick := time.NewTicker(sessionBeat)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				beat()
			}
		}
	}()
}

func (c *buildCache) unregister() {
	if c.selfFile != "" {
		os.Remove(c.selfFile) //nolint:errcheck
	}
}

// liveSessions is this session and every other with a recent heartbeat.
func (c *buildCache) liveSessions() []devSession {
	out := []devSession{c.self}
	entries, _ := os.ReadDir(c.sessions)
	for _, e := range entries {
		path := filepath.Join(c.sessions, e.Name())
		if path == c.selfFile || filepath.Ext(path) != ".json" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if time.Since(info.ModTime()) > sessionTTL {
			os.Remove(path) //nolint:errcheck
			continue
		}
		var s devSession
		if body, err := os.ReadFile(path); err != nil || json.Unmarshal(body, &s) != nil || s.Root == "" || s == c.self {
			continue
		}
		out = append(out, s)
	}
	return out
}

// ---------------------------------------------------------------------------

// parseSize reads -cache-max: a number of bytes, or one with a KB, MB or GB
// suffix. Binary multiples, because that is what the disk is counted in.
func parseSize(s string) (int64, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	shift := 0
	for suffix, sh := range map[string]int{"KB": 10, "MB": 20, "GB": 30} {
		if rest, ok := strings.CutSuffix(s, suffix); ok {
			s, shift = strings.TrimSpace(rest), sh
			break
		}
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("want a size such as 2GB or 500MB, got %q", s)
	}
	return int64(n * float64(int64(1)<<shift)), nil
}

func megabytes(n int64) string {
	return strconv.FormatInt(n>>20, 10) + " MB"
}
