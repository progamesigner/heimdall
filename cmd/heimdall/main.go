package main

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/progamesigner/heimdall/internal/cli"
)

var version = "dev"

func main() {
	if err := cli.Run(os.Args[1:], version); err != nil {
		if len(os.Args) > 1 && os.Args[1] == "serve" {
			slog.New(slog.NewJSONHandler(os.Stderr, nil)).Error("heimdall", "err", err)
		} else {
			fmt.Fprintln(os.Stderr, "heimdall:", err)
		}
		os.Exit(1)
	}
}
