package main

import (
	"bytes"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/mirairoad/howl-go/core/app"
)

// compressibleBytes is long and repetitive enough that Brotli is certain to
// win, and varied enough that two calls with different seeds differ.
func compressibleBytes(seed string) []byte {
	return []byte(strings.Repeat("the quick brown fox "+seed+" jumps over the lazy dog\n", 400))
}

func write(t *testing.T, dir, name string, body []byte) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

func brFiles(t *testing.T, dir string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(dir, "*.br"))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func serve(dir, name, acceptEncoding string) *httptest.ResponseRecorder {
	static := &app.Static{FS: os.DirFS(dir)}
	r := httptest.NewRequest("GET", "/"+name, nil)
	if acceptEncoding != "" {
		r.Header.Set("Accept-Encoding", acceptEncoding)
	}
	w := httptest.NewRecorder()
	static.Handler().ServeHTTP(w, r)
	return w
}

// The two halves agree on a file name and nothing else, and they live in
// different packages with a build step between them. This is the test that
// they still agree: what the tool writes, the handler finds, and what the
// handler sends decodes to the file.
func TestTheHandlerServesWhatTheToolWrote(t *testing.T) {
	dir := t.TempDir()
	source := compressibleBytes("one")
	write(t, dir, "views.wasm", source)
	if _, err := precompress(dir, 1024); err != nil {
		t.Fatal(err)
	}

	got := serve(dir, "views.wasm", "gzip, deflate, br, zstd")
	if enc := got.Header().Get("Content-Encoding"); enc != "br" {
		t.Fatalf("Content-Encoding = %q; the handler did not find the copy the tool made", enc)
	}
	decoded, err := io.ReadAll(brotli.NewReader(got.Body))
	if err != nil || !bytes.Equal(decoded, source) {
		t.Fatalf("what was served as br does not decode to the file (err=%v)", err)
	}
	if got.Header().Get("Content-Type") != "application/wasm" {
		t.Errorf("Content-Type = %q; without application/wasm the browser refuses instantiateStreaming", got.Header().Get("Content-Type"))
	}

	plain, gz := serve(dir, "views.wasm", ""), serve(dir, "views.wasm", "gzip")
	if plain.Header().Get("Content-Encoding") != "" || !bytes.Equal(plain.Body.Bytes(), source) {
		t.Error("a client that asked for no encoding was sent one")
	}
	if gz.Header().Get("Content-Encoding") != "gzip" {
		t.Error("a client without br lost gzip")
	}
	tags := map[string]bool{}
	for _, w := range []*httptest.ResponseRecorder{got, plain, gz} {
		tags[w.Header().Get("ETag")] = true
		if !strings.Contains(w.Header().Get("Vary"), "Accept-Encoding") {
			t.Error("a response with other encodings available does not say Vary: Accept-Encoding; a shared cache would hand one client's to another")
		}
	}
	if len(tags) != 3 {
		t.Errorf("three representations, %d ETags: a cache could answer one with another's bytes", len(tags))
	}
}

// The failure this design exists to make impossible: views.wasm is rebuilt,
// the step that recompresses it is skipped or fails, and every browser gets
// yesterday's binary because yesterday's .br is still lying there.
func TestAStaleCopyIsNeverServed(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "views.wasm", compressibleBytes("old"))
	if _, err := precompress(dir, 1024); err != nil {
		t.Fatal(err)
	}
	current := compressibleBytes("new")
	write(t, dir, "views.wasm", current) // rebuilt; precompress not run again

	got := serve(dir, "views.wasm", "br, gzip")
	if got.Header().Get("Content-Encoding") == "br" {
		t.Fatal("served the Brotli copy of a file that has since changed")
	}
	if got.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("with no current Brotli copy the fallback is gzip, not nothing")
	}
}

func TestRunningAgainReplacesStaleCopiesAndKeepsCurrentOnes(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "views.wasm", compressibleBytes("old"))
	write(t, dir, "app.css", compressibleBytes("css"))
	if _, err := precompress(dir, 1024); err != nil {
		t.Fatal(err)
	}
	before := brFiles(t, dir)
	if len(before) != 2 {
		t.Fatalf("%d .br files for two sources: %v", len(before), before)
	}
	cssCopy := filepath.Join(dir, "app.css."+Hash(compressibleBytes("css"))+".br")
	stamp, err := os.Stat(cssCopy)
	if err != nil {
		t.Fatal(err)
	}

	write(t, dir, "views.wasm", compressibleBytes("new"))
	results, err := precompress(dir, 1024)
	if err != nil {
		t.Fatal(err)
	}
	after := brFiles(t, dir)
	if len(after) != 2 {
		// Three would be the old wasm's copy riding along in the binary, 1.6 MB
		// heavier for every build since.
		t.Fatalf("%d .br files after a rebuild, want 2: %v", len(after), after)
	}
	if again, err := os.Stat(cssCopy); err != nil || !again.ModTime().Equal(stamp.ModTime()) {
		t.Error("recompressed a file that had not changed; at quality 11 that is seconds a build")
	}
	notes := map[string]string{}
	for _, r := range results {
		notes[r.Name] = r.Note
	}
	if notes["app.css"] != "unchanged" || notes["views.wasm"] == "unchanged" {
		t.Errorf("reported %v", notes)
	}
}

func TestOnlyFilesWorthItGetACopy(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "tiny.css", []byte("body{}"))
	write(t, dir, "photo.jpg", compressibleBytes("not really a jpeg, but named like one"))
	write(t, dir, "fonts/a.woff2", compressibleBytes("already compressed, in life"))
	write(t, dir, "js/big.js", compressibleBytes("js"))
	if _, err := precompress(dir, 1024); err != nil {
		t.Fatal(err)
	}
	if got := brFiles(t, dir); len(got) != 0 {
		t.Errorf("made %v; a small file gains nothing and an image is compressed already", got)
	}
	if got := brFiles(t, filepath.Join(dir, "js")); len(got) != 1 {
		t.Errorf("js/big.js has %d copies, want 1", len(got))
	}
	if got := serve(dir, "js/big.js", "br"); got.Header().Get("Content-Encoding") != "br" {
		t.Error("a copy in a subdirectory is not found by the handler")
	}
}

func TestRefusedEncodingsAreNotSent(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "views.wasm", compressibleBytes("one"))
	if _, err := precompress(dir, 1024); err != nil {
		t.Fatal(err)
	}
	for header, want := range map[string]string{
		"br;q=0, gzip":     "gzip",
		"br;q=0.8, gzip":   "br", // a weight is a preference, not a refusal
		"gzip;q=0.5":       "gzip",
		"gzip;q=0, br;q=0": "",
		"BR":               "br",
		"identity":         "",
	} {
		if got := serve(dir, "views.wasm", header).Header().Get("Content-Encoding"); got != want {
			t.Errorf("Accept-Encoding: %s -> Content-Encoding %q, want %q", header, got, want)
		}
	}
}
