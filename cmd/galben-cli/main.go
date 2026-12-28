package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	"galben.org/cli/internal/cli"
)

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return cli.Run(ctx, os.Args[1:], output{os.Stdout, stop}, output{os.Stderr, stop})
}

// Once the request is complete, let signals interrupt even a blocked write.
type output struct {
	writer io.Writer
	stop   func()
}

func (w output) Write(p []byte) (int, error) {
	w.stop()
	return w.writer.Write(p)
}
