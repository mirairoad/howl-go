package main

import (
	"log"

	"example.com/howl-hello/client"
	"example.com/howl-hello/client/pages"
	"github.com/mirairoad/howl-go/core/app"
)

//go:generate go run github.com/mirairoad/howl-go/core/cmd/fsroutes -module example.com/howl-hello/client/pages

func main() {
	a := app.New(app.Config{
		Routes:   pages.FsClientRoutes(),
		Shell:    pages.App,
		NotFound: pages.NotFound,
		Public:   client.Public(),
	})
	log.Fatal(a.Listen(a.Mux()))
}
