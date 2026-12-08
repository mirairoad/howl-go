package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// fakeCache lays out a cache the way Go does and returns it with the toolchain
// replaced: prove "uses" the named entries by giving them the mtime Go would.
func fakeCache(t *testing.T, max int64) (*buildCache, func(name string, size int) string) {
	t.Helper()
	root := t.TempDir()
	c := &buildCache{
		dir:      filepath.Join(root, "build"),
		sessions: filepath.Join(root, "sessions"),
		lock:     filepath.Join(root, "collecting"),
		max:      max,
		limit:    max,
		self:     devSession{Root: root, Pkg: "."},
	}
	c.selfFile = filepath.Join(c.sessions, "self.json")
	if err := os.MkdirAll(c.sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name string, size int) string {
		path := filepath.Join(c.dir, name[:2], name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	return c, write
}

// collect runs one whole cycle synchronously: the mark, a build that uses
// `used`, and the sweep behind it.
func collect(t *testing.T, c *buildCache, used ...string) {
	t.Helper()
	c.due = true
	c.beforeBuild()
	if c.marked.IsZero() {
		t.Fatal("a due collection did not open")
	}
	c.prove = func(devSession) ([]string, error) {
		now := time.Now()
		for _, path := range used {
			if err := os.Chtimes(path, now, now); err != nil {
				t.Fatal(err)
			}
		}
		return used, nil
	}
	c.sweep(c.marked)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestCollectKeepsWhatTheBuildUsedAndNothingElse(t *testing.T) {
	c, write := fakeCache(t, 1<<30)
	live := write("aa11-d", 9000)
	liveAction := write("aa11-a", 150)
	dead := write("bb22-d", 9000)
	deadAction := write("bb22-a", 150)
	// Go keeps these beside the entries, and its own trim leaves them alone.
	readme := filepath.Join(c.dir, "README")
	trim := filepath.Join(c.dir, "trim.txt")
	other := write("cc33-x", 10)
	for _, path := range []string{readme, trim} {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	collect(t, c, live, liveAction)

	for _, path := range []string{live, liveAction, readme, trim, other} {
		if !exists(path) {
			t.Errorf("%s was deleted; only unused -a and -d entries may be", filepath.Base(path))
		}
	}
	for _, path := range []string{dead, deadAction} {
		if exists(path) {
			t.Errorf("%s survived a collection no build used it in", filepath.Base(path))
		}
	}
	if !c.marked.IsZero() || c.due || exists(c.lock) {
		t.Errorf("collection still open after its sweep: marked=%v due=%v lock=%v", c.marked, c.due, exists(c.lock))
	}
}

// The property the whole design leans on is Go's, not ours. If Go stops
// refreshing mtimes, every entry looks unused, and a sweep would empty the
// cache after each collection: a full recompile, every few hundred saves,
// forever. Refusing is the only safe answer — and after three refusals in a
// row, so is not trying.
func TestSweepStandsDownWhenGoDidNotMarkWhatItUsed(t *testing.T) {
	c, write := fakeCache(t, 1<<30)
	live := write("aa11-d", 9000)
	dead := write("bb22-d", 9000)
	c.prove = func(devSession) ([]string, error) { return []string{live}, nil } // reported, never touched

	for strike := 1; strike <= cacheStrikes; strike++ {
		if c.broken {
			t.Fatalf("gave up after %d bad collections; one can be a stolen lock", strike-1)
		}
		c.due = true
		c.beforeBuild()
		if c.marked.IsZero() {
			t.Fatalf("collection %d did not open; the one before left the lock held", strike)
		}
		c.sweep(c.marked)
		if !exists(live) || !exists(dead) {
			t.Fatal("swept on mtimes it had just seen to be meaningless")
		}
	}
	if !c.broken {
		t.Fatalf("still collecting after %d collections that could not be trusted", cacheStrikes)
	}
	c.due = true
	c.beforeBuild()
	if !c.marked.IsZero() {
		t.Fatal("a broken cache is still being aged")
	}
}

func TestAGoodSweepForgivesEarlierStrikes(t *testing.T) {
	c, write := fakeCache(t, 1<<30)
	live := write("aa11-d", 9000)
	c.strikes = cacheStrikes - 1
	collect(t, c, live)
	if c.strikes != 0 || c.broken {
		t.Fatalf("strikes = %d, broken = %v after a collection that worked", c.strikes, c.broken)
	}
}

func TestSweepThatCannotProveItsOwnBuildDeletesNothing(t *testing.T) {
	c, write := fakeCache(t, 1<<30)
	entry := write("aa11-d", 9000)

	c.due = true
	c.beforeBuild()
	c.prove = func(devSession) ([]string, error) { return nil, errors.New("go list failed") }
	c.sweep(c.marked)

	if !exists(entry) {
		t.Fatal("deleted entries without knowing which were live")
	}
	if !c.due || c.broken || c.strikes != 0 {
		t.Fatalf("want it simply due again; due=%v broken=%v strikes=%d", c.due, c.broken, c.strikes)
	}
	if exists(c.lock) {
		t.Fatal("the lock outlived the collection; no dev server could collect again")
	}
}

// Two dev servers marking at once is how live entries get deleted: the second
// mark ages what the first has just proven.
func TestOneCollectionAtATimeAcrossDevServers(t *testing.T) {
	c, write := fakeCache(t, 1<<30)
	entry := write("aa11-d", 9000)
	stamp := func() time.Time {
		info, err := os.Stat(entry)
		if err != nil {
			t.Fatal(err)
		}
		return info.ModTime()
	}
	fresh := stamp()

	// Another server's collection is open.
	if err := os.WriteFile(c.lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	c.due = true
	c.beforeBuild()
	if !c.marked.IsZero() || !stamp().Equal(fresh) {
		t.Fatal("aged the cache while another dev server was collecting it")
	}

	// That server was killed mid-collection. Its lock must not outlive it.
	old := time.Now().Add(-sessionTTL - time.Minute)
	if err := os.Chtimes(c.lock, old, old); err != nil {
		t.Fatal(err)
	}
	c.beforeBuild()
	if c.marked.IsZero() {
		t.Fatal("a lock left by a dead dev server blocked collection forever")
	}
}

// The lock is shared with every other dev server on the machine. Holding it
// across a syntax error would hold it for as long as the error took to fix.
func TestFailedBuildAbandonsItsCollection(t *testing.T) {
	c, write := fakeCache(t, 1<<30)
	entry := write("aa11-d", 9000)

	c.due = true
	c.beforeBuild()
	c.buildFailed()

	if !c.marked.IsZero() || exists(c.lock) {
		t.Fatalf("collection still open behind a failed build: marked=%v lock=%v", c.marked, exists(c.lock))
	}
	if !exists(entry) {
		t.Fatal("a failed build swept the cache; it proved nothing downstream of its error")
	}
	if !c.due {
		t.Fatal("the cache is still over its limit and nothing will collect it")
	}
}

// Without this a live set larger than the limit collects on every save: a walk
// of the cache and two `go list`s, each time, to free nothing.
func TestLimitRisesWhenTheLiveSetDoesNotFit(t *testing.T) {
	const max = 1 << 20
	c, write := fakeCache(t, max)
	live := write("aa11-d", max) // exactly the limit, all of it in use

	collect(t, c, live)

	if c.limit <= max {
		t.Fatalf("limit = %d after keeping %d under a max of %d; the next save would collect again", c.limit, max, max)
	}
	write("bb22-d", 100<<10)
	if size, _ := c.size(); size > c.limit {
		t.Fatalf("100 kB of new garbage put %d over the raised limit %d", size, c.limit)
	}

	// And it comes back down once the live set does.
	small := write("cc33-d", 1000)
	collect(t, c, small)
	if c.limit != max {
		t.Fatalf("limit = %d, want it back at %d", c.limit, max)
	}
}

func TestSizeCountsBlocksNotLengths(t *testing.T) {
	c, write := fakeCache(t, 1<<30)
	write("aa11-a", 150)
	write("aa11-d", 4097)
	if size, n := c.size(); size != 4096+8192 || n != 2 {
		t.Fatalf("size = %d over %d entries, want %d over 2", size, n, 4096+8192)
	}
}

func TestOffAndUnavailableBuildInGosOwnCache(t *testing.T) {
	c := openBuildCache("off", 1<<30, devSession{})
	if env := c.env(); env != nil {
		t.Fatalf("env = %v; -cache off must leave GOCACHE alone", env)
	}
	// None of these may touch a disk they were told to stay off.
	c.beforeBuild()
	c.afterBuild()
	c.register(t.Context())
	c.unregister()
}

func TestOpenPutsTheCacheBesideItsSessions(t *testing.T) {
	root := t.TempDir()
	c := openBuildCache(root, 1<<30, devSession{Root: "/app", Pkg: "."})
	if want := "GOCACHE=" + filepath.Join(root, "build"); len(c.env()) != 1 || c.env()[0] != want {
		t.Fatalf("env = %v, want [%s]", c.env(), want)
	}
	// Session files inside GOCACHE would be one `go clean -cache` from gone.
	if filepath.Dir(c.selfFile) != filepath.Join(root, "sessions") {
		t.Fatalf("session file at %s", c.selfFile)
	}
}

func TestSessionsAreHeartbeatsAndADeadOneStopsCounting(t *testing.T) {
	c, _ := fakeCache(t, 1<<30)
	put := func(name string, s devSession, age time.Duration) string {
		path := filepath.Join(c.sessions, name)
		body, _ := json.Marshal(s)
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		return path
	}
	other := devSession{Root: "/other", Pkg: "./cmd/web"}
	put("live.json", other, sessionBeat)
	crashed := put("crashed.json", devSession{Root: "/gone", Pkg: "."}, sessionTTL+time.Minute)
	put("torn.json", devSession{}, 0) // a write caught halfway decodes to nothing

	c.register(t.Context())
	got := c.liveSessions()
	if len(got) != 2 || got[0] != c.self || got[1] != other {
		t.Fatalf("sessions = %+v, want this one and %+v", got, other)
	}
	if exists(crashed) {
		t.Error("a session past its heartbeat was left on disk to be re-read forever")
	}
	c.unregister()
	if exists(c.selfFile) {
		t.Error("a clean exit left its session file behind")
	}
}

func TestEverySessionIsProvenButOnlyOursIsTrusted(t *testing.T) {
	c, write := fakeCache(t, 1<<30)
	mine := write("aa11-d", 9000)
	theirs := write("bb22-d", 9000)
	dead := write("cc33-d", 9000)
	other := devSession{Root: "/other", Pkg: "."}
	body, _ := json.Marshal(other)
	if err := os.WriteFile(filepath.Join(c.sessions, "other.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}

	c.due = true
	c.beforeBuild()
	c.prove = func(s devSession) ([]string, error) {
		now := time.Now()
		if s == other {
			os.Chtimes(theirs, now, now) //nolint:errcheck
			// Mid-edit trees fail to list; what they could prove still counts.
			return nil, errors.New("syntax error")
		}
		os.Chtimes(mine, now, now) //nolint:errcheck
		return []string{mine}, nil
	}
	c.sweep(c.marked)

	if !exists(mine) || !exists(theirs) {
		t.Fatal("swept a package a running dev server depends on")
	}
	if exists(dead) {
		t.Fatal("kept an entry no session used")
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{
		"2GB": 2 << 30, "500mb": 500 << 20, "1.5 GB": 3 << 29, "64KB": 64 << 10, "4096": 4096,
	} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0", "-1GB", "big", "2TBs"} {
		if got, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) = %d, want an error", in, got)
		}
	}
}

// The one test that asks Go itself. Everything above fakes the property the
// collector depends on — that a build refreshes the mtime of what it uses —
// and a Go release that changes it would pass all of them. This one compiles a
// real module, so it needs a toolchain and ~5 s to build the runtime cold.
func TestCollectAgainstTheRealToolchain(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the runtime into an empty cache")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go toolchain on PATH")
	}
	app := t.TempDir()
	files := map[string]string{
		"go.mod":      "module example.com/app\n\ngo 1.21\n",
		"main.go":     "package main\n\nimport \"example.com/app/page\"\n\nfunc main() { println(page.Title) }\n",
		"page/pg.go":  "package page\n\nconst Title = \"zero\"\n",
		"wasm/doc.go": "package main\n\nimport \"example.com/app/page\"\n\nfunc main() { println(page.Title) }\n",
	}
	for name, body := range files {
		path := filepath.Join(app, name)
		os.MkdirAll(filepath.Dir(path), 0o755) //nolint:errcheck
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := openBuildCache(t.TempDir(), 1<<30, devSession{Root: app, Pkg: "."})
	out := t.TempDir()
	build := func() {
		t.Helper()
		for _, target := range []struct {
			pkg, bin string
			env      []string
		}{
			{".", "app", nil},
			{"./wasm", "views.wasm", []string{"GOOS=js", "GOARCH=wasm"}},
		} {
			cmd := exec.Command("go", "build", "-o", filepath.Join(out, target.bin), target.pkg)
			cmd.Dir = app
			cmd.Env = append(append(os.Environ(), c.env()...), target.env...)
			if msg, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go build %s: %v\n%s", target.pkg, err, msg)
			}
		}
	}
	edit := func(title string) {
		t.Helper()
		src := "package page\n\nconst Title = \"" + title + "\"\n"
		if err := os.WriteFile(filepath.Join(app, "page/pg.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	build()
	_, clean := c.size()
	for _, title := range []string{"one", "two", "three"} {
		edit(title)
		build()
	}
	_, grown := c.size()
	if grown <= clean {
		t.Fatalf("three edits left %d entries, the same as none; nothing to collect", grown)
	}

	// A server-only edit: views.wasm stays up to date, so the build proves none
	// of the wasm side. The sweep has to, or it deletes that whole half.
	c.due = true
	c.beforeBuild()
	if err := os.WriteFile(filepath.Join(app, "main.go"),
		[]byte("package main\n\nimport \"example.com/app/page\"\n\nfunc main() { println(page.Title, 1) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	build()
	c.sweep(c.marked)
	if c.broken {
		t.Fatal("go did not refresh the mtime of the entries it used: the collector's one assumption no longer holds")
	}
	_, swept := c.size()
	if swept >= grown {
		t.Fatalf("%d entries before the sweep, %d after: nothing was collected", grown, swept)
	}

	// Nothing live was taken: the same tree builds again without compiling.
	build()
	if _, again := c.size(); again != swept {
		t.Fatalf("rebuilding an unchanged tree added %d entries: the sweep deleted something live", again-swept)
	}
	// And an edit costs what an edit cost before, on both sides — about twenty
	// entries, give or take the few that are content-addressed and coincide.
	// The wasm standard library compiled over again would be two hundred.
	perEdit := (grown - clean) / 3
	edit("four")
	build()
	if _, after := c.size(); after-swept > 2*perEdit {
		t.Fatalf("an edit after the sweep added %d entries where one before it added %d: something live was collected",
			after-swept, perEdit)
	}
}
