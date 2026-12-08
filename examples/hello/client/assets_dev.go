//go:build howldev

package client

import (
	"io/fs"
	"os"
)

// Public under "howl dev" is the directory itself, not a copy of it.
//
// The dev server builds with -tags howldev and serves /static/ from
// HOWL_PUBLIC_DIR, so an embedded copy would be compiled into a binary that
// never opens it — and compiled again on every save that rebuilds views.wasm,
// which lives in that directory. Nothing but "howl dev" sets the tag.
func Public() fs.FS {
	return os.DirFS(os.Getenv("HOWL_PUBLIC_DIR"))
}
