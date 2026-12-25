package main

import (
	"os"

	"github.com/wellavelino/vx-ramify/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:]))
}
