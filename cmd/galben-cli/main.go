// Command galben-cli sends one request to a local daemon and prints the
// result.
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

// run cancels the request on Ctrl+C or SIGTERM and returns the exit code.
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

// Write restores the default signal behavior before the first output.
func (w output) Write(p []byte) (int, error) {
	w.stop()
	return w.writer.Write(p)
}
