// Package runtime holds the framework's client-side code: the router, the
// prefetcher, head merging, island hydration and the wasm bridge. It is
// embedded here rather than copied into each application, so every app serves
// the same /static/app.js.
package runtime

import (
	"bytes"
	"embed"
	"io/fs"
	"regexp"
	"sync"
)

//go:embed app.js transitions.css
var files embed.FS

// Assets is the framework's static files, served under /static/.
func Assets() fs.FS { return assets() }

var assets = sync.OnceValue(func() fs.FS {
	src, err := files.ReadFile("app.js")
	if err != nil {
		panic(err) // embedded above; this cannot fail
	}
	return served{FS: files, js: withoutComments(src)}
})

// More than half of app.js explains the rest of it, which is what a source file
// is for and not what a phone should download: 17.4 kB gzipped as written,
// 7.9 kB without. It was the heaviest thing on a public page after the images.
//
// The lines are emptied rather than removed, so a stack trace from a browser
// still names the line to open in this directory. Only whole-line comments go;
// that needs no JavaScript parser as long as no template literal spans lines,
// and runtime_test.go holds app.js to that.
var commentLine = regexp.MustCompile(`(?m)^[ \t]*//.*$`)

func withoutComments(js []byte) []byte { return commentLine.ReplaceAll(js, nil) }

// served is the embedded files with app.js replaced.
type served struct {
	fs.FS
	js []byte
}

func (s served) Open(name string) (fs.File, error) {
	f, err := s.FS.Open(name)
	if err != nil || name != "app.js" {
		return f, err
	}
	st, err := f.Stat()
	f.Close()
	if err != nil {
		return nil, err
	}
	return &file{Reader: bytes.NewReader(s.js), info: info{FileInfo: st, size: int64(len(s.js))}}, nil
}

type file struct {
	*bytes.Reader
	info info
}

func (f *file) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *file) Close() error               { return nil }

type info struct {
	fs.FileInfo
	size int64
}

func (i info) Size() int64 { return i.size }
