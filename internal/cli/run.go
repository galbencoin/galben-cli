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
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"galben.org/rpc"
)

// Exit codes. Scripts depend on them, so they must not change.
const (
	ExitSuccess     = 0
	ExitLocal       = 1
	ExitUsage       = 2
	ExitUnavailable = 3
	ExitRejected    = 4
	ExitProtocol    = 5
)

// usage is the help text.
var usage = fmt.Sprintf(`Usage: galben-cli [options] command

Options (before command):
  --socket PATH       Absolute private Unix RPC socket path (required)
  --token-file PATH   Private file containing one RPC token (required)
  --json              Print the JSON result instead of human-readable text
  --timeout DURATION  Total request timeout (default 8s, maximum 30s)
  --address ADDRESS   Owned address (wallet balance only)
  --offset N          Page offset (wallet addresses/history/pending, default 0)
  --limit N           Page limit (wallet addresses/history/pending, default %d, 1-%d)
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
  wallet addresses   Public addresses and archive state (wallet permission)
  wallet balance     Global or per-address balance (wallet permission)
  wallet history     Retained and cached movements (wallet permission)
  wallet pending     Observed pending movements (wallet permission)
`, rpc.DefaultPageLimit, rpc.MaxPageLimit)

// Run executes one command and returns the exit code of the process.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return run(ctx, args, stdout, stderr, unixDial)
}

// run is Run with a replaceable connection, for tests.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, connect func(string) (dialFunc, error)) int {
	var socket, tokenFile, address string
	var offset, limit int
	var jsonOutput, help bool
	var timeout time.Duration
	// The flag package would print its own messages, so discard them.
	flags := flag.NewFlagSet("galben-cli", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&socket, "socket", "", "")
	flags.StringVar(&tokenFile, "token-file", "", "")
	flags.BoolVar(&jsonOutput, "json", false, "")
	flags.DurationVar(&timeout, "timeout", 8*time.Second, "")
	flags.StringVar(&address, "address", "", "")
	flags.IntVar(&offset, "offset", 0, "")
	flags.IntVar(&limit, "limit", rpc.DefaultPageLimit, "")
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
	var params *rpc.Params
	// Send only the parameters that the user wrote.
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "address", "offset", "limit":
			if params == nil {
				params = &rpc.Params{}
			}
			switch f.Name {
			case "address":
				params.Address = &address
			case "offset":
				params.Offset = &offset
			case "limit":
				params.Limit = &limit
			}
		}
	})
	// Validate everything before reading the token or opening the socket.
	if err := rpc.ValidateParams(method, params); err != nil {
		return diagnostic(stderr, ExitUsage, "Invalid command parameters; see --help")
	}
	if runtime.GOOS == "windows" {
		return diagnostic(stderr, ExitLocal, "Local RPC requires Unix sockets and POSIX file permissions; Windows is unsupported")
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
	result, err := requestWithParams(ctx, dial, token, method, timeout, params)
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
		// The daemon may have received the request before the failure.
		if method == rpc.MethodStop {
			message += "; stop outcome unknown; check daemon state before retrying"
		}
		return diagnostic(stderr, code, message)
	}
	// Prepare the complete output before writing any of it.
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

// methods lists the RPC methods of the commands in the help text.
var methods = []string{
	rpc.MethodStatus, rpc.MethodPeers, rpc.MethodSync, rpc.MethodBlockchainInfo, rpc.MethodMempoolInfo, rpc.MethodStop, rpc.MethodMiningStatus,
	rpc.MethodWalletStatus, rpc.MethodWalletAddresses, rpc.MethodWalletBalance, rpc.MethodWalletHistory, rpc.MethodWalletPending,
}

// command converts the words of a command to an RPC method name. It returns
// an empty text if the command does not exist.
func command(args []string) string {
	method := strings.Join(args, ".")
	// The library also describes methods that this client cannot check yet. A
	// name with a dot must come from two words.
	if !slices.Contains(methods, method) || len(args) != 1+strings.Count(method, ".") {
		return ""
	}
	return method
}

// diagnostic prints an error message and returns the exit code.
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

// renderField prints a value next to its name, or on the following lines if
// it is an object or a list.
func renderField(w *bytes.Buffer, indent string, v any) {
	switch v.(type) {
	case map[string]any, []any:
		fmt.Fprintln(w)
		render(w, indent+"  ", v)
	default:
		fmt.Fprintln(w, " "+scalar(v))
	}
}

// scalar formats a simple value. Strings are always quoted.
func scalar(v any) string {
	if v == nil {
		return "null"
	}
	if s, ok := v.(string); ok {
		return strconv.QuoteToASCII(s)
	}
	return fmt.Sprint(v)
}

// safeLabel reports whether a name can be printed without quotes.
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
