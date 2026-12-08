// Command precompress writes a Brotli copy of every static file worth one,
// for core/app's static handler to serve instead of gzip.
//
//	go run github.com/mirairoad/howl-go/core/cmd/precompress client/public
//
// It is a build step, after the wasm build and before `go build`, because the
// two halves of this have very different prices. Brotli at its best setting
// takes seconds on a wasm binary, so it cannot happen at startup the way gzip
// does; and Go's standard library has no Brotli encoder, so doing it in the
// server would put a compression library in every application's binary. Here
// the library is a dependency of this tool only, the way goldmark is of mddocs,
// and the server needs nothing new: it serves a file it finds.
//
// The copy is named for the bytes it was made from:
//
//	views.wasm  ->  views.wasm.9f8c2a1b3c4d5e6f.br
//
// The hash is the one the static handler already computes for the ETag, so the
// handler looks for exactly one name and a stale copy cannot be found under
// it. That matters more than it sounds. The server cannot decode Brotli to
// check a copy against its source, and a views.wasm.br left behind by an
// earlier build would otherwise be served, in place of the new binary, to
// every browser that asks for br — which is every browser.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
)

func main() {
	min := flag.Int("min", 1024, "skip files smaller than this many bytes")
	flag.IntVar(&quality, "quality", quality, "Brotli quality, 0-11; 9 is twenty times faster and a tenth larger")
	quiet := flag.Bool("q", false, "print nothing unless something fails")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: precompress [-min bytes] [-quality 0-11] [-q] dir...")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	for _, dir := range flag.Args() {
		results, err := precompress(dir, *min)
		if err != nil {
			fmt.Fprintln(os.Stderr, "precompress:", err)
			os.Exit(1)
		}
		if *quiet {
			continue
		}
		for _, r := range results {
			fmt.Printf("  %-28s %9d -> %9d  %2d%%  %s\n", r.Name, r.Raw, r.Compressed, 100*r.Compressed/r.Raw, r.Note)
		}
	}
}

type result struct {
	Name            string
	Raw, Compressed int
	Note            string
}

// precompress leaves dir holding one current .br beside every file that
// benefits from it, and none that are stale.
func precompress(dir string, min int) ([]result, error) {
	var sources []string
	stale := map[string]bool{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.HasSuffix(path, ".br") {
			stale[path] = true // until a source below claims it
			return nil
		}
		if compressible(path) {
			sources = append(sources, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	var out []result
	for _, path := range sources {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if len(raw) < min {
			continue
		}
		target := path + "." + Hash(raw) + ".br"
		rel, _ := filepath.Rel(dir, path)
		if info, err := os.Stat(target); err == nil {
			// Named for these exact bytes, so it is current by construction.
			// Rebuilding it would cost seconds a build for the same file.
			delete(stale, target)
			out = append(out, result{rel, len(raw), int(info.Size()), "unchanged"})
			continue
		}
		start := time.Now()
		br, err := compress(raw)
		if err != nil {
			return nil, err
		}
		if len(br) >= len(raw) {
			continue
		}
		if err := os.WriteFile(target, br, 0o644); err != nil {
			return nil, err
		}
		out = append(out, result{rel, len(raw), len(br), time.Since(start).Round(time.Millisecond).String()})
	}
	// Whatever is left was made from bytes that are no longer here. The
	// handler would never find it; it would only ride along in the binary.
	for path := range stale {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Hash is the part of a file's name that says which bytes its .br was made
// from: the first eight bytes of their SHA-256, in hex. core/app derives the
// same sixteen characters for the ETag and looks for the copy under them.
func Hash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// quality is Brotli's best by default, because this runs once per changed file
// and the result is downloaded by everybody. Measured on an 8.34 MB views.wasm,
// which gzip -9 takes to 2.27 MB:
//
//	quality  9    1.88 MB    0.8 s
//	quality 10    1.69 MB   10.0 s
//	quality 11    1.66 MB   16.5 s
//
// The window is left at its default. A 16 MB one, so that the second half of
// the binary could refer back to the first, was tried and made no difference:
// 1.657 MB against 1.656.
var quality = brotli.BestCompression

func compress(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := brotli.NewWriterOptions(&buf, brotli.WriterOptions{Quality: quality})
	if _, err := w.Write(raw); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// compressible is the static handler's own rule, by extension: text, and the
// formats that are text in all but name.
func compressible(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".wasm", ".js", ".mjs", ".css", ".json", ".svg", ".html", ".htm", ".txt", ".xml", ".map", ".md":
		return true
	}
	return false
}
