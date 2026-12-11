package main

import (
	"context"
	"flag"
	"log"
	"log/slog"

	"github.com/mirairoad/howl-go/core/console"
	"github.com/mirairoad/howl-go/examples/toy_app/boot"
)

//go:generate go run github.com/mirairoad/howl-go/core/cmd/fsroutes -module github.com/mirairoad/howl-go/examples/toy_app/client/pages
//go:generate go run github.com/mirairoad/howl-go/core/cmd/fsapis -dir server/apis -module github.com/mirairoad/howl-go/examples/toy_app/server/apis -client client/api/api_gen.go -client-pkg apiclient
//go:generate go run github.com/mirairoad/howl-go/core/cmd/fsjobs -dir server/jobs -module github.com/mirairoad/howl-go/examples/toy_app/server/jobs

func main() {
	static := flag.String("static", "", "render routes to this directory and exit")
	debug := flag.Bool("debug", false, "log at debug level")
	flag.Parse()

	// Tinted columns in a terminal, JSON into a pipe. Everything that logs
	// through slog — this app, core/app, core/mw — comes out the same way.
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	console.Setup(console.Options{Level: level})

	a, mux := boot.New()

	if *static != "" {
		if err := a.Export(*static); err != nil {
			log.Fatal(err)
		}
		return
	}

	// The workers, and the crons with them. After the export above on purpose:
	// a static build renders pages and exits. Start also takes SIGINT and
	// SIGTERM, so Ctrl+C lets a running job record how it ended before the
	// process goes.
	if err := boot.Jobs().Start(context.Background()); err != nil {
		log.Fatal(err)
	}

	log.Fatal(a.Listen(mux))
}
