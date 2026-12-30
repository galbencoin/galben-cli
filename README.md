# galben-cli

Independent command-line client for Galben local RPC v1. The module is
`galben.org/cli`. It does not open a node, ledger or wallet, or connect to
P2P. It has no TCP or remote wallet transport.
Local RPC requires Unix sockets and POSIX permissions. Windows is unsupported.
Help remains available on Windows.

## Requirements

- Go 1.27.4 or later, as specified in `go.mod`.
- `galben.org/rpc`, at the version pinned in `go.mod`, from the module cache or a configured proxy.

## Build

Run from this repository directory:

```sh
go build -o galben-cli ./cmd/galben-cli
```

When building from an archive without valid VCS metadata, use
`-buildvcs=false`.

To use the sibling `galben-rpc` checkout instead of the pinned version, add
both modules to a workspace at the common repository root:

```sh
go work use ./galben-cli ./galben-rpc
cd galben-cli
go build -buildvcs=false -o galben-cli ./cmd/galben-cli
```

If there is no workspace, first run `go work init ./galben-cli ./galben-rpc`
from the common root instead of `go work use`. Do not commit the temporary
workspace or local replacements. The daemon determines the network.

## Usage

Start the daemon with local RPC enabled as described in the daemon README.
Select one instance explicitly using its absolute socket path. Use a clean
path without `.`, `..`, repeated separators or a trailing slash. Use a private
regular file containing **only the corresponding 64 lowercase hexadecimal
characters** from the server's credentials configuration, optionally followed
by one newline (LF). Set mode 0600 and keep its directory and ancestors under
trusted control. Do not provide the full server credentials JSON, put a token
on the command line, or distribute all permission tokens to clients. Use a
different token file for each permission and instance as appropriate. The
client does not write any files or store credentials.

```sh
./galben-cli --help
./galben-cli --socket /private/a/rpc.sock --token-file /private/a/read.token status
./galben-cli --socket /private/a/rpc.sock --token-file /private/a/read.token --json peers
./galben-cli --socket /private/a/rpc.sock --token-file /private/a/read.token sync
./galben-cli --socket /private/a/rpc.sock --token-file /private/a/read.token blockchain info
./galben-cli --socket /private/a/rpc.sock --token-file /private/a/read.token mempool info
./galben-cli --socket /private/a/rpc.sock --token-file /private/a/mining.token mining status
./galben-cli --socket /private/a/rpc.sock --token-file /private/a/wallet.token wallet status
./galben-cli --socket /private/a/rpc.sock --token-file /private/a/wallet.token --offset 0 --limit 50 wallet addresses
./galben-cli --socket /private/a/rpc.sock --token-file /private/a/wallet.token --json wallet balance
./galben-cli --socket /private/a/rpc.sock --token-file /private/a/wallet.token --limit 20 wallet history
./galben-cli --socket /private/a/rpc.sock --token-file /private/a/wallet.token wallet pending
./galben-cli --socket /private/b/rpc.sock --token-file /private/b/read.token status
./galben-cli --socket /private/a/rpc.sock --token-file /private/a/stop.token stop
./galben-cli --socket /private/b/rpc.sock --token-file /private/b/read.token status
```

Options precede the command. All commands require `--socket` and
`--token-file`. `--json` selects JSON; `--timeout` specifies a positive Go
duration (default 8s, maximum 30s). For chain-dependent wallet queries on a
long history, use a longer value such as `--timeout 20s`. The total HTTP
request deadline covers connection, headers and body. The daemon retains its
own shorter operation deadline. `--help` needs neither files nor a daemon.
Optional `--address` accepts a canonical owned address only for wallet
balance; omitting it queries the whole wallet. Optional `--offset` (default 0,
nonnegative) and `--limit` (default 100, 1–1000) are accepted only for wallet
addresses, history and pending. Explicit zero limit is invalid. Use decimal
page numbers without leading zeros to avoid octal interpretation. Options are
validated before reading the token or opening the socket.

| Command | RPC method | Permission |
|---|---|---|
| status | status | read |
| peers | peers | read |
| sync | sync | read |
| blockchain info | blockchain.info | read |
| mempool info | mempool.info | read |
| stop | stop | stop |
| mining status | mining.status | mining |
| wallet status | wallet.status | wallet |
| wallet addresses | wallet.addresses | wallet |
| wallet balance | wallet.balance | wallet |
| wallet history | wallet.history | wallet |
| wallet pending | wallet.pending | wallet |

Mining status describes whether the service is configured, not worker health.
Wallet queries do not unlock or sign, and do not expose private keys, labels
or raw transactions. Balance, history and pending require both transaction and
address indexes on the daemon. Monetary amounts remain decimal strings. A
disabled wallet or unavailable backend returns an error, not a zero balance.
Reduce the limit if RPC returns page_too_large. No signing, unlocking or
mining control commands are implemented. Stop requests an orderly shutdown of
the selected instance only; the acknowledgement does not prove the process has
already exited. If the outcome is unknown, check the daemon state before
retrying. No request is automatically retried or redirected.

## Flow

```text
arguments -> command and parameter checks -> token file -> socket checks
  -> one HTTP request over the Unix socket -> strict response checks -> stdout
```

Nothing is sent if any check on the left fails. The client never retries.

## Ports and adapters

| Port | Direction | Adapter |
| --- | --- | --- |
| `connect func(string) (dialFunc, error)` | Outbound | `unixDial`, over a private Unix socket. Tests use loopback servers. |
| RPC v1 contract | Outbound | Served by `galben-rpc` inside `galbend` |
| Arguments, stdout, stderr and exit code | Inbound | Terminal or scripts |

`galben.org/rpc` supplies the request types and the parameter checks, so both sides apply the same rules. The client opens no network port.

## Script example

Wait until the node is synchronized. The exit code distinguishes a daemon that is not running from a rejected request:

```sh
#!/bin/sh
set -u
cli() { ./galben-cli --socket /private/a/rpc.sock --token-file /private/a/read.token --json "$@"; }
while :; do
    result=$(cli sync) || { code=$?; echo "galben-cli failed with code $code" >&2; exit "$code"; }
    printf '%s\n' "$result"
    case $result in *'"State": "Synced"'*) exit 0 ;; esac
    sleep 5
done
```

## Output and exit codes

Success writes the result to stdout. The default human-readable output is
a field-oriented view with nested objects and lists; strings are quoted and
control characters escaped, and integers are not converted to floating point.
For example, a blockchain snapshot may contain:

```text
blockchain info:
ChainID: "..."
Genesis: "..."
Height: 0
Network: "testnet"
Tip: "..."
```

With `--json`, stdout contains exactly one formatted JSON **result** object
(or array for peers), without the transport envelope. Field names, values
and number precision follow RPC v1. Error messages always go to stderr,
including when using `--json`; failed calls do not write a result. A local
output write error can of course leave partial output.

| Exit code | Meaning |
|---|---|
| 0 | Successful command or help |
| 1 | Local failure (token file or output write) |
| 2 | Invalid command or options |
| 3 | Daemon unavailable, connection/transport failure, client timeout or cancellation |
| 4 | RPC v1 error (such as unauthorized, forbidden, rate_limit or timeout from the daemon) |
| 5 | Invalid, incompatible or oversized RPC response |

The client checks that the socket parent is private and the socket is a real
mode-0600 Unix socket, not a regular file or symlink. A socket that fails
these checks gives exit code 3. The client uses HTTP over that filesystem
socket only. It does not honor HTTP proxy environment variables, follow
redirects, decompress responses, or automatically retry requests. It limits
response headers to 8 KiB and the response body to the RPC v1 1 MiB limit. The
client rejects duplicate JSON keys at any depth and checks the envelope and
error fields. Additional result fields are retained. Wallet responses must
match the requested address or global scope, offset and limit as applicable.
Pages may be short or empty. The client checks the history scope, record and
payment fields, and unsigned decimal amounts. Arbitrary server error messages
and raw transport errors are not printed. The client suppresses any result
that directly echoes the supplied token. Never trust a socket or token
directory controlled by another user; filesystem permissions are part of the
trust model.

A header rejected by the HTTP transport gives exit code 3. A body over
1 MiB gives exit code 5. During a request, Ctrl+C or SIGTERM cancels the
request. Before writing output, the client restores the previous signal
behavior so a blocked write can be interrupted. On Unix a closed output
pipe may terminate the process with SIGPIPE.

## Testing

Run from this repository directory:

```sh
go test -count=1 ./...
```

With the workspace configured above, check that this command prints the
sibling RPC directory:

```sh
go list -f '{{.Dir}}' galben.org/rpc
```

Unit tests use loopback HTTP servers. The production client uses Unix
sockets only. `TestUnixRPCClient` and `TestUnixWalletPage` exercise the
RPC server over Unix sockets. `TestTwoDaemonInstances` requires a testnet
daemon built according to its README. It starts two separate instances,
stops one and verifies that the other remains available.

```sh
GALBEN_TEST_DAEMON_PATH=/absolute/path/to/galbend-testnet go test -count=1 -v -run '^(TestUnixRPCClient|TestUnixWalletPage|TestTwoDaemonInstances)$' ./internal/cli
```

Confirm that each integration test reports PASS. The Unix tests skip when
socket creation is denied. The two-instance test also skips when the
daemon path is unset.

## License

Released into the public domain under the Unlicense. See [LICENSE](LICENSE) for details.
