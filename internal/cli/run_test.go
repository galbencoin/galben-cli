// Commands, exit codes and text output.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"galben.org/rpc"
)

type testInstance struct {
	server   *httptest.Server
	stopped  atomic.Bool
	requests atomic.Int64
}

func mockInstance(t *testing.T, id, read, stop, mining, wallet string) *testInstance {
	t.Helper()
	instance := &testInstance{}
	instance.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		instance.requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fail := func(status int, code string) {
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(rpc.Response{Version: rpc.Version, Error: &rpc.Error{Code: code, Message: "test failure"}})
		}
		var req rpc.Request
		if r.Method != "POST" || r.URL.Path != rpc.Path || r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Version != rpc.Version {
			fail(400, "invalid_request")
			return
		}
		if instance.stopped.Load() {
			fail(503, "unavailable")
			return
		}
		permission := read
		switch req.Method {
		case "stop":
			permission = stop
		case "mining.status":
			permission = mining
		case "wallet.status":
			permission = wallet
		}
		auth := r.Header.Get("Authorization")
		if auth != "Bearer "+permission {
			if auth == "Bearer "+read || auth == "Bearer "+stop || auth == "Bearer "+mining || auth == "Bearer "+wallet {
				fail(403, "forbidden")
			} else {
				fail(401, "unauthorized")
			}
			return
		}
		var result any
		switch req.Method {
		case "status":
			result = map[string]any{"Network": "testnet", "PeerID": id, "Height": uint64(18446744073709551615), "Peers": []any{}, "State": "idle"}
		case "peers":
			result = []any{map[string]any{"ID": id, "Compatible": true}}
		case "sync":
			result = map[string]any{"State": "idle", "LocalHeight": uint64(0)}
		case "blockchain.info":
			result = map[string]any{"Network": "testnet", "ChainID": "chain", "Genesis": "genesis", "Tip": "tip", "Height": uint64(0)}
		case "mempool.info":
			result = map[string]any{"Transactions": 0, "UsedBytes": 0, "PendingBytes": 0, "Revision": 0}
		case "mining.status":
			result = map[string]any{"Enabled": true}
		case "wallet.status":
			result = map[string]any{"Enabled": true, "Mode": "locked"}
		case "stop":
			result = map[string]any{"Stopping": true}
			instance.stopped.Store(true)
		default:
			fail(404, "method_not_found")
			return
		}
		json.NewEncoder(w).Encode(rpc.Response{Version: rpc.Version, Result: result})
	}))
	t.Cleanup(instance.server.Close)
	return instance
}

func TestTwoInstancesAndCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions required")
	}
	dir := t.TempDir()
	socketA, socketB := filepath.Join(dir, "a.sock"), filepath.Join(dir, "b.sock")
	readA, stopA, miningA, walletA := testToken, strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)
	readB, stopB, miningB, walletB := strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64), strings.Repeat("4", 64)
	a, b := mockInstance(t, "peer-a", readA, stopA, miningA, walletA), mockInstance(t, "peer-b", readB, stopB, miningB, walletB)
	connect := func(path string) (dialFunc, error) {
		switch path {
		case socketA:
			if !a.stopped.Load() {
				return testDial(a.server), nil
			}
		case socketB:
			if !b.stopped.Load() {
				return testDial(b.server), nil
			}
		}
		return nil, errSocket
	}
	files := map[string]string{}
	for name, token := range map[string]string{"readA": readA, "stopA": stopA, "miningA": miningA, "walletA": walletA, "readB": readB} {
		files[name] = privateToken(t, dir, name, token)
	}
	call := func(socket, token string, want int, args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		code := run(context.Background(), append([]string{"--socket", socket, "--token-file", files[token]}, args...), &out, &stderr, connect)
		if code != want {
			t.Fatal("unexpected exit code", code, stderr.String())
		}
		for _, secret := range []string{readA, stopA, miningA, walletA, readB} {
			if strings.Contains(out.String(), secret) || strings.Contains(stderr.String(), secret) {
				t.Fatal("credential exposed")
			}
		}
		if want != ExitSuccess {
			if out.Len() != 0 || stderr.Len() == 0 {
				t.Fatal("unexpected error output")
			}
			return stderr.String()
		}
		if stderr.Len() != 0 {
			t.Fatal("unexpected stderr")
		}
		return out.String()
	}
	if code := run(context.Background(), []string{"--socket", socketA, "--token-file", files["readA"], "status"}, failingWriter{}, io.Discard, connect); code != ExitLocal {
		t.Fatal("result write failure ignored", code)
	}
	if out := call(socketA, "readA", ExitSuccess, "status"); !strings.Contains(out, "peer-a") || !strings.Contains(out, "18446744073709551615") {
		t.Fatal(out)
	}
	if out := call(socketB, "readB", ExitSuccess, "--json", "status"); !strings.Contains(out, "peer-b") || !json.Valid([]byte(out)) {
		t.Fatal(out)
	}
	for _, args := range [][]string{{"peers"}, {"sync"}, {"blockchain", "info"}, {"mempool", "info"}} {
		if out := call(socketA, "readA", ExitSuccess, append([]string{"--json"}, args...)...); !json.Valid([]byte(out)) {
			t.Fatal(out)
		}
	}
	call(socketA, "miningA", ExitSuccess, "mining", "status")
	call(socketA, "walletA", ExitSuccess, "wallet", "status")
	if msg := call(socketA, "readA", ExitRejected, "stop"); !strings.Contains(msg, "forbidden") {
		t.Fatal(msg)
	}
	if msg := call(socketB, "readA", ExitRejected, "status"); !strings.Contains(msg, "unauthorized") {
		t.Fatal(msg)
	}
	if a.stopped.Load() || b.stopped.Load() {
		t.Fatal("unauthorized shutdown")
	}
	call(socketA, "stopA", ExitSuccess, "--json", "stop")
	if msg := call(socketA, "readA", ExitUnavailable, "status"); !strings.Contains(msg, "daemon unavailable") {
		t.Fatal(msg)
	}
	if out := call(socketB, "readB", ExitSuccess, "status"); !strings.Contains(out, "peer-b") || b.stopped.Load() {
		t.Fatal("instance B interrupted")
	}
}

func TestUsageAndUnavailable(t *testing.T) {
	dir := t.TempDir()
	token := privateToken(t, dir, "token", testToken)
	socket := filepath.Join(dir, "missing.sock")
	var out, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"--help"}, &out, &stderr); code != ExitSuccess || !strings.Contains(out.String(), "blockchain info") {
		t.Fatal(code)
	}
	for _, args := range [][]string{{}, {"--token", testToken}, {"--socket", "relative", "--token-file", token, "status"}, {"--socket", socket, "--token-file", token, "wallet", "unlock"}, {"--socket", socket, "--token-file", token, "mining", "start"}, {"--socket", socket, "--token-file", token, "--timeout", "31s", "status"}} {
		out.Reset()
		stderr.Reset()
		if code := Run(context.Background(), args, &out, &stderr); code != ExitUsage || out.Len() != 0 || strings.Contains(stderr.String(), testToken) {
			t.Fatal("invalid command accepted", code)
		}
	}
	out.Reset()
	stderr.Reset()
	if runtime.GOOS == "windows" {
		if code := Run(context.Background(), []string{"--socket", socket, "--token-file", token, "status"}, &out, &stderr); code != ExitLocal || !strings.Contains(stderr.String(), "Windows is unsupported") {
			t.Fatal(code, stderr.String())
		}
		return
	}
	if code := Run(context.Background(), []string{"--socket", socket, "--token-file", token, "status"}, &out, &stderr); code != ExitUnavailable || out.Len() != 0 || !strings.Contains(stderr.String(), "daemon unavailable") {
		t.Fatal(code, stderr.String())
	}
	out.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"--socket", socket, "--token-file", filepath.Join(dir, "missing"), "status"}, &out, &stderr); code != ExitLocal {
		t.Fatal(code)
	}
}

func TestStopUncertainAndOutputErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions required")
	}
	dir := t.TempDir()
	token := privateToken(t, dir, "token", testToken)
	socket := filepath.Join(dir, "rpc.sock")
	args := []string{"--socket", socket, "--token-file", token, "stop"}
	var out, stderr bytes.Buffer
	connect := func(string) (dialFunc, error) {
		return func(context.Context, string, string) (net.Conn, error) { return nil, errors.New(testToken) }, nil
	}
	if code := run(context.Background(), args, &out, &stderr, connect); code != ExitUnavailable || !strings.Contains(stderr.String(), "stop outcome unknown") || strings.Contains(stderr.String(), testToken) {
		t.Fatal(code, stderr.String())
	}
	out.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"--help"}, failingWriter{}, io.Discard); code != ExitLocal {
		t.Fatal(code)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestRenderControlCharacters(t *testing.T) {
	var out bytes.Buffer
	render(&out, "", map[string]any{"key\x1b": "value\n\x1b"})
	if out.String() != `"key\x1b": "value\n\x1b"`+"\n" {
		t.Fatal("unsafe output", out.String())
	}
}
