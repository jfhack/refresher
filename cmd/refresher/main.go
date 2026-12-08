package main

import (
	"os"
)

var version = "dev"

func main() {
	app := NewApp(os.Stdout, os.Stderr, version)
	os.Exit(app.Run(os.Args[1:]))
}
