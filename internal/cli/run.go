// Package cli implements the independent Galben local RPC command-line client.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	ExitSuccess     = 0
	ExitLocal       = 1
	ExitUsage       = 2
	ExitUnavailable = 3
	ExitRejected    = 4
	ExitProtocol    = 5
)

const usage = `Usage: galben-cli [options] command

Options (before command):
  --socket PATH       Absolute private Unix RPC socket path (required)
  --token-file PATH   Private file containing one RPC token (required)
  --json              Print the JSON result instead of human-readable text
  --timeout DURATION  Total request timeout (default 8s, maximum 30s)
  --help, -h          Show help without opening files or sockets

Commands:
  status             Node diagnostics
  peers              Connected peer snapshots
  sync               Synchronization progress
  blockchain info    Chain identity, tip and height
  mempool info       Mempool statistics
  stop               Request daemon shutdown (stop permission)
  mining status      Mining configuration (mining permission)
  wallet status      Wallet mode (wallet permission)
`

func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return run(ctx, args, stdout, stderr, unixDial)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, connect func(string) (dialFunc, error)) int {
	var socket, tokenFile string
	var jsonOutput, help bool
	var timeout time.Duration
	flags := flag.NewFlagSet("galben-cli", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&socket, "socket", "", "")
	flags.StringVar(&tokenFile, "token-file", "", "")
	flags.BoolVar(&jsonOutput, "json", false, "")
	flags.DurationVar(&timeout, "timeout", 8*time.Second, "")
	flags.BoolVar(&help, "help", false, "")
	flags.BoolVar(&help, "h", false, "")
	if err := flags.Parse(args); err != nil {
		return diagnostic(stderr, ExitUsage, "Invalid arguments; see --help")
	}
	if help {
		if _, err := io.WriteString(stdout, usage); err != nil {
			return diagnostic(stderr, ExitLocal, "Write help failed")
		}
		return ExitSuccess
	}
	method := command(flags.Args())
	if method == "" || !filepath.IsAbs(socket) || tokenFile == "" || timeout <= 0 || timeout > 30*time.Second {
		return diagnostic(stderr, ExitUsage, "Invalid command or options; see --help")
	}
	token, err := readToken(tokenFile)
	if err != nil {
		return diagnostic(stderr, ExitLocal, errToken.Error())
	}
	defer clear(token)
	dial, err := connect(socket)
	if err != nil {
		return diagnostic(stderr, ExitUnavailable, errSocket.Error())
	}
	result, err := request(ctx, dial, token, method, timeout)
	if err != nil {
		var remote remoteError
		if errors.As(err, &remote) {
			return diagnostic(stderr, ExitRejected, remote.Error())
		}
		code := ExitUnavailable
		message := errTransport.Error()
		switch {
		case errors.Is(err, errTimeout):
			message = errTimeout.Error()
		case errors.Is(err, errResponse):
			code, message = ExitProtocol, errResponse.Error()
		}
		if method == "stop" {
			message += "; stop outcome unknown; check daemon state before retrying"
		}
		return diagnostic(stderr, code, message)
	}
	var output []byte
	if jsonOutput {
		output, err = json.MarshalIndent(result, "", "  ")
		output = append(output, '\n')
	} else {
		var b bytes.Buffer
		fmt.Fprintln(&b, strings.Join(flags.Args(), " ")+":")
		render(&b, "", result)
		output = b.Bytes()
	}
	if err != nil {
		return diagnostic(stderr, ExitProtocol, errResponse.Error())
	}
	if _, err := io.Copy(stdout, bytes.NewReader(output)); err != nil {
		return diagnostic(stderr, ExitLocal, "Write result failed")
	}
	return ExitSuccess
}

func command(args []string) string {
	switch strings.Join(args, " ") {
	case "status", "peers", "sync", "stop":
		if len(args) == 1 {
			return args[0]
		}
	case "blockchain info", "mempool info", "mining status", "wallet status":
		if len(args) == 2 {
			return args[0] + "." + args[1]
		}
	}
	return ""
}

func diagnostic(w io.Writer, code int, message string) int {
	fmt.Fprintln(w, message)
	return code
}

// Render all result fields without converting integer values to floats.
// Quote remote strings and keys to prevent terminal control sequences.
func render(w *bytes.Buffer, indent string, v any) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			label := strconv.QuoteToASCII(k)
			if safeLabel(k) {
				label = k
			}
			fmt.Fprintf(w, "%s%s:", indent, label)
			renderField(w, indent, x[k])
		}
	case []any:
		if len(x) == 0 {
			fmt.Fprintln(w, indent+"(none)")
			return
		}
		for _, item := range x {
			fmt.Fprint(w, indent+"-")
			renderField(w, indent, item)
		}
	default:
		fmt.Fprintf(w, "%s%s\n", indent, scalar(x))
	}
}

func renderField(w *bytes.Buffer, indent string, v any) {
	switch v.(type) {
	case map[string]any, []any:
		fmt.Fprintln(w)
		render(w, indent+"  ", v)
	default:
		fmt.Fprintln(w, " "+scalar(v))
	}
}

func scalar(v any) string {
	if v == nil {
		return "null"
	}
	if s, ok := v.(string); ok {
		return strconv.QuoteToASCII(s)
	}
	return fmt.Sprint(v)
}

func safeLabel(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_') {
			return false
		}
	}
	return true
}
