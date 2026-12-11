.PHONY: all routes jobs wasm compress run slow static desktop run-desktop clean

MODULE  := github.com/mirairoad/howl-go/examples/toy_app
BIN     := toy_app
DESKTOP := toy_desktop

all: routes jobs wasm compress
	go build -o $(BIN) .

# Crawl client/pages and regenerate the route table.
routes:
	go run github.com/mirairoad/howl-go/core/cmd/fsroutes -module $(MODULE)/client/pages
	go tool templ generate

# Crawl server/jobs and regenerate the job table.
jobs:
	go run github.com/mirairoad/howl-go/core/cmd/fsjobs -dir server/jobs -module $(MODULE)/server/jobs

wasm: routes
	GOOS=js GOARCH=wasm go build -o client/public/views.wasm ./wasm
	install -m 644 "$$(go env GOROOT)/lib/wasm/wasm_exec.js" client/public/wasm_exec.js

# A Brotli copy of everything in client/public worth one, for the static handler
# to serve instead of gzip. After the wasm build, since that is what it
# compresses, and before `go build`, since the copies are embedded with
# everything else. A file that has not changed is not compressed again.
compress: wasm
	go run github.com/mirairoad/howl-go/core/cmd/precompress client/public

run: all
	./$(BIN)

slow: all
	LATENCY=240ms ./$(BIN)

static: all
	./$(BIN) -static ./dist

# The same application in an OS-native window. desktop/ is a nested module
# because it needs cgo and a webview binding, and the framework's go.mod has one
# dependency — so this is not part of `all`, and a machine without WebKitGTK
# still builds everything else.
desktop: all
	cd desktop && go build -o ../$(DESKTOP) .

run-desktop: desktop
	./$(DESKTOP)

clean:
	rm -f $(BIN) $(DESKTOP) client/public/views.wasm client/public/wasm_exec.js client/public/*.br
	rm -rf dist
