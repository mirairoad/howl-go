//go:build !howldev

// Package client holds the application's browser-side assets. The embed lives
// here, one directory above public/, because go:embed refuses a ".." path and
// every binary that serves the files — the server, a desktop shell — needs the
// same ones.
package client

import (
	"embed"
	"io/fs"
)

//go:embed public
var publicFS embed.FS

// Public is client/public rooted at its own directory, ready for
// app.Config.Public.
func Public() fs.FS {
	sub, err := fs.Sub(publicFS, "public")
	if err != nil {
		panic(err) // the path is a compile-time constant; this cannot fail
	}
	return sub
}
