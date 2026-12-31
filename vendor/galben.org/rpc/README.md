# galben-rpc

Local RPC server, version 1. The module `galben.org/rpc` implements the server
used by galbend. It is disabled unless the daemon explicitly enables it.
Production transport is HTTP over a filesystem Unix domain socket only; no TCP
listener or remote wallet backend is provided. The independent client is
documented in the sibling `galben-cli/README.md`.

## Access

The operator supplies an absolute, unused socket path in a private directory
(no group or other permission bits) and a private regular credentials file.
Keep the directory and its ancestors under trusted control. The socket is
mode 0600. The full path must fit in the platform's Unix socket address,
including a trailing NUL. The maximum path length is 107 bytes on Linux
and 103 bytes on macOS. Existing paths, including stale sockets, are never removed at
startup; the operator must check a stale socket before removing it.
Normal shutdown removes only the socket created by this server.

The credentials file is a JSON object with a required `read` field and
optional `stop`, `mining` and `wallet` fields. Generate a different
cryptographically random 32-byte value for each field and encode it as
64 lowercase hexadecimal characters. Duplicate keys, unexpected keys,
duplicate values and trailing data are rejected. Store the file with mode
0600; do not pass credentials on the command line or write them to logs.
Only hashes are retained by the server after parsing. Protect client
credentials and rotate them by stopping and restarting the service.
Each credential grants exactly its named permission: none implies another.

## Wire contract

Send HTTP POST to `/v1/rpc`, without a query string, with `Content-Type:
application/json` and one `Authorization: Bearer TOKEN` header. The request is
one JSON object with two required fields (case-sensitive):

```json
{"version":1,"method":"blockchain.info"}
```

A successful response has HTTP 200, `version: 1` and a non-null `result` field.
An error has `version: 1` and `error` containing the stable `code` and
a human-readable `message`. No arbitrary provider errors are returned.
Only `wallet.addresses`, `wallet.balance`, `wallet.history` and
`wallet.pending` accept an optional `params` object. The other methods take
no parameters. Duplicate or unknown keys, null
values, incompatible arguments, invalid types and trailing content are
rejected. Batch calls, notifications and streaming are not supported.

For example, request a page of public wallet addresses:

```json
{"version":1,"method":"wallet.addresses","params":{"offset":0,"limit":100}}
```

For wallet addresses, history and pending, omitted offset defaults to 0
and omitted limit to 100; offset must be nonnegative and limit must be
1–1000 (explicit zero is invalid). Balance accepts only an optional
canonical owned `address`; omit it to query the whole wallet.

| Method | Permission | Result |
|---|---|---|
| status | read | Node diagnostic snapshot (see below) |
| peers | read | Array of connected peer snapshots |
| sync | read | Synchronization progress snapshot |
| blockchain.info | read | Network, ChainID, Genesis, Tip, Height |
| mempool.info | read | Transactions, UsedBytes, PendingBytes, Revision |
| stop | stop | Object with Stopping=true; requests orderly daemon shutdown |
| mining.status | mining | Object with Enabled (service configured, not worker health) |
| wallet.status | wallet | Object with Enabled and, when enabled, Mode |
| wallet.addresses | wallet | Offset, Limit, Total, Addresses (Index, Address, Archived) |
| wallet.balance | wallet | ChainID, Genesis, Tip, Height, Address, Balance |
| wallet.history | wallet | ChainID, Genesis, Tip, Height, Scope, Offset, Limit, Records |
| wallet.pending | wallet | Same result fields as history, limited to observed pending and unresolved local records |

`Mode` is `locked`, `unlocked`, `staking-only` or `watch-only`. Each record
contains ID, Group, Status, Type, Source, Payments (Address, Amount), Fee,
Debit, Timestamp, Until, Height, Confirmations, Block, Local and Internal.

Result field names use the case of the node's public diagnostic types. Status
includes Network, PeerID, ProtocolVersion, ListenAddresses, ChainID, Genesis,
Tip, Height, Mempool, State, Progress, Peers and MaintenanceError. Peers
include ID, Connections (Direction, RemoteAddress), Inbound, Outbound,
Compatible, AnnouncedHeight, AnnouncedTip, Latency and LatencyMeasured.
Latency is in nanoseconds; AnnouncedHeight may be null if the peer has not
reported an accepted status. Progress includes Target, Dependency,
AnnouncedTargetHeight, ValidatedHeight, LinkedHeight, LocalHeight, State,
Error, Sources and NextRetry (RFC 3339 time). Hashes are hexadecimal strings;
heights and byte counts are JSON integers. A read is a snapshot, not a
guarantee of future chain state. The daemon replaces the text of
MaintenanceError and of the progress Error with a fixed message. Status
contains neither private wallet information nor mining secrets. Wallet queries
require the separate wallet permission and an open wallet (locked and
watch-only are supported). Only public addresses and archive state are
returned; labels and raw signed transactions are not exposed. Balance amounts
(Total, Available, Locked, Immature, PendingIncoming, PendingOutgoing and
Spendable), history payment amounts, fees and debits are decimal strings.
Chain-dependent queries require both node indexes and synchronize the
encrypted wallet cache against the active ledger; a changed tip results in an
error rather than a stale result. History scope is retained-and-cached;
pending observations do not guarantee future admission. No signing, unlock,
start or stop-mining method exists.

| HTTP | Error code | Meaning |
|---|---|---|
| 400 | invalid_request | Wrong endpoint, verb, content type, version, malformed or oversized request |
| 401 | unauthorized | Missing or invalid credential |
| 403 | forbidden | Credential lacks the exact permission |
| 404 | method_not_found | Method unknown |
| 413 | page_too_large | Wallet page exceeds the response limit; request fewer records |
| 429 | rate_limit | Request or concurrency limit exceeded |
| 503 | unavailable | Service/provider unavailable |
| 503 | wallet_indexes_required | Enable transaction and address indexes for chain-dependent wallet queries |
| 503 | wallet_backend_unavailable | Wallet backend unavailable or tip changed; retry |
| 504 | timeout | Operation deadline exceeded |
| 500 | response_limit | Response cannot be encoded or exceeds limit |

HTTP itself may reject malformed headers or disconnected clients before an RPC
envelope can be returned. The server limits request bodies to 16 KiB, encoded
responses to 1 MiB, HTTP header configuration to 4 KiB (with Go's parser
allowance), connections to 16, simultaneous operations to 8 and requests to 32
per second globally (including failed authentication). Keep-alive is disabled.
The daemon uses a 3-second read/operation timeout without a wallet and 15
seconds with one. The HTTP write timeout is twice that value. Provider
callbacks must return promptly on cancellation; a timed-out callback retains
its operation slot until it returns. Wallet queries are serialized with
cancellable waiting and check cancellation while scanning. Shutdown cancels
requests and joins callbacks before closing their node and wallet
dependencies. Synchronous local storage operations must finish before their
resources can be safely closed. No credentials or raw requests are logged.

During shutdown the server closes connections still waiting for request
headers. A cancelled operation returns 503 `unavailable` if a response can
still be sent. An expired operation deadline returns 504 `timeout`.
Active connections have up to five seconds to drain before forced closure.
A successful forced close is not itself an error. The five-second limit
does not apply to waiting for provider callbacks.

## Go API

The server is a library. It has no knowledge of the node or wallet, and the
host supplies the results.

| Name | Purpose |
|---|---|
| `Start` | Validates the configuration, creates the socket and serves requests |
| `Server.Done` | Closes when the server stops |
| `Server.Close` | Cancels requests, waits for callbacks and removes the socket |
| `DecodeCredentials`, `NewCredentials` | Parse and check the tokens |
| `ValidateSocket` | Checks a socket path without creating anything |
| `ValidateParams` | Checks the parameters of a method. Clients can use it before sending. |
| `MethodStatus` and the other `Method` constants | Names of the methods |
| `RequiredPermission` | Permission that a method needs, or an empty value for an unknown method |
| `DefaultPageLimit`, `MaxPageLimit` | Limits of the methods that return pages |
| `CodeInvalidRequest` and the other `Code` constants | Error codes |
| `DescribeError` | HTTP status and fixed message of an error code |
| `DecodeObject`, `DecodeFields` | Read a JSON object and reject repeated names |

The server, `galben-cli` and `galben-daemon` share these definitions. A new
method, limit or error code is declared once, in `contract.go`.

`Config` requires a socket path, credentials, a positive timeout of at most
30 seconds and a `RequestHandler`. The older `Handler` type remains available
for providers without parameters, but it cannot serve the wallet balance and
page queries. `Stop` is called after the response to a
stop request has been written. If it is nil, stop requests return
`unavailable`.

Handlers can return `ErrInvalidParams`, `ErrWalletIndexes`,
`ErrWalletBackend` or `ErrUnavailable` to select the public error. Any other
error is reported as `unavailable`. Results that encode as JSON null,
including nil pointers and nil slices, also return `unavailable`. Use an
initialized empty slice for an empty list.

Call `Close` even if `Done` has already closed. It reports unexpected
listener termination, shutdown errors and failures to inspect or remove
the server's own socket. Repeated calls return the same outcome. An absent
or replaced path is left alone.

## Flow

Every request goes through these steps. The first one that fails gives the response.

```text
connection slot (16) -> rate limit (32 per second) -> token -> method, path and headers
  -> strict JSON -> known method -> permission -> parameters
  -> operation slot (8) -> RequestHandler with a deadline -> response up to 1 MiB
  -> Config.Stop, only after a stop response has been written
```

## Ports and adapters

| Port | Direction | Adapter |
| --- | --- | --- |
| `RequestHandler` | Outbound | `rpcRequestHandler` in `galben-daemon`, which queries the node and the wallet |
| `Handler` | Outbound | Older form without parameters |
| `Stop func()` | Outbound | The daemon cancels its main context |
| `POST /v1/rpc` over a Unix socket | Inbound | `galben-cli`, or any HTTP client with Unix socket support |

There is no TCP port. The tests use a loopback listener that production code cannot select.

## Example

This program serves one method. Save it outside this directory, in a module that requires `galben.org/rpc`:

```go
package main

import (
	"context"
	"log"
	"os"
	"time"

	"galben.org/rpc"
)

func main() {
	raw, err := os.ReadFile("/private/galben/rpc-credentials.json")
	if err != nil {
		log.Fatal(err)
	}
	credentials, err := rpc.DecodeCredentials(raw)
	if err != nil {
		log.Fatal(err)
	}
	stop := make(chan struct{})
	server, err := rpc.Start(rpc.Config{
		Socket:      "/private/galben/rpc.sock",
		Credentials: credentials,
		Timeout:     3 * time.Second,
		RequestHandler: func(_ context.Context, r rpc.Request) (any, error) {
			if r.Method == rpc.MethodMempoolInfo {
				return map[string]int{"Transactions": 0, "UsedBytes": 0, "PendingBytes": 0, "Revision": 1}, nil
			}
			return nil, rpc.ErrUnavailable
		},
		Stop: func() { close(stop) },
	})
	if err != nil {
		log.Fatal(err)
	}
	select {
	case <-stop:
	case <-server.Done():
	}
	if err := server.Close(); err != nil {
		log.Fatal(err)
	}
}
```

Create the private directory, one token per permission and the credentials file:

```sh
umask 077
mkdir -p /private/galben
cd /private/galben
for role in read stop mining wallet; do openssl rand -hex 32 > "$role.token"; done
printf '{"read":"%s","stop":"%s","mining":"%s","wallet":"%s"}\n' \
  "$(cat read.token)" "$(cat stop.token)" "$(cat mining.token)" "$(cat wallet.token)" \
  > rpc-credentials.json
```

Each `*.token` file is also valid for the `--token-file` option of `galben-cli`. With `curl`, read the header from a private file so that the token does not appear in the process list:

```sh
printf 'Authorization: Bearer %s\n' "$(cat read.token)" > read.header
curl --silent --unix-socket /private/galben/rpc.sock \
  --header @read.header --header 'Content-Type: application/json' \
  --data '{"version":1,"method":"mempool.info"}' http://local/v1/rpc
```

## Requirements

- Go 1.27.4 or later, as specified in `go.mod`.
- A Unix system for the server. `Start` fails on Windows.

The module uses only the Go standard library.

## Build

This is a library, so `go build` only checks that it compiles:

```sh
GOWORK=off go build ./...
```

## Testing

Run from this repository directory:

```sh
GOWORK=off go test ./...
```

The test suite includes direct Unix socket coverage and a test-only loopback
listener for transport-independent behavior. The direct Unix test is skipped
with an explicit reason when the environment denies Unix socket creation.
There is no production TCP fallback.

## License

Released into the public domain under the Unlicense. See [LICENSE](LICENSE) for details.
