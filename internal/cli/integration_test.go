//go:build unix

// The client against a real RPC server and, optionally, two daemons.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"galben.org/rpc"
)

func unixTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "glb-cli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	probe, err := net.Listen("unix", filepath.Join(dir, "probe"))
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skip("environment denies Unix sockets: ", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	probe.Close()
	return dir
}

func TestUnixRPCClient(t *testing.T) {
	dir := unixTestDir(t)
	socket := filepath.Join(dir, "rpc.sock")
	token := privateToken(t, dir, "read", testToken)
	credentials, err := rpc.NewCredentials(map[rpc.Permission]string{rpc.Read: testToken})
	if err != nil {
		t.Fatal(err)
	}
	s, err := rpc.Start(rpc.Config{Socket: socket, Credentials: credentials, Timeout: time.Second, Handler: func(context.Context, string) (any, error) {
		return map[string]any{"Network": "testnet", "PeerID": "local", "Height": uint64(3), "Peers": []any{}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var out, stderr bytes.Buffer
	args := []string{"--socket", socket, "--token-file", token, "--json", "status"}
	if code := Run(context.Background(), args, &out, &stderr); code != ExitSuccess || !strings.Contains(out.String(), "local") {
		t.Fatal(code, stderr.String())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	stderr.Reset()
	if code := Run(context.Background(), args, &out, &stderr); code != ExitUnavailable {
		t.Fatal(code, stderr.String())
	}
}

type daemonInstance struct {
	socket, read, stop string
	cmd                *exec.Cmd
	done               chan struct{}
	err                error
	log                bytes.Buffer
}

func availablePort(t *testing.T) int {
	t.Helper()
	for i := 0; i < 20; i++ {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		u, err := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.1:%d", port))
		l.Close()
		if err == nil {
			u.Close()
			return port
		}
	}
	t.Fatal("no available TCP/UDP port")
	return 0
}

func launchDaemon(t *testing.T, binary, dir, read, stop string) *daemonInstance {
	t.Helper()
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	d := &daemonInstance{socket: filepath.Join(dir, "r.sock"), done: make(chan struct{})}
	d.read = privateToken(t, dir, "read", read)
	d.stop = privateToken(t, dir, "stop", stop)
	credentials, err := json.Marshal(map[string]string{"read": read, "stop": stop})
	if err != nil {
		t.Fatal(err)
	}
	file := privateToken(t, dir, "credentials", string(credentials))
	d.cmd = exec.Command(binary, "--data-dir", filepath.Join(dir, "data"), "--p2p-port", fmt.Sprint(availablePort(t)),
		"--p2p-local-only", "--p2p-listen-address", "127.0.0.1", "--min-free-disk-gib=0", "--db-cache-mib=4", "--log-level", "info",
		"--rpc", "--rpc-socket", d.socket, "--rpc-credentials-file", file)
	d.cmd.Stderr = &d.log
	if err := d.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { d.err = d.cmd.Wait(); close(d.done) }()
	t.Cleanup(func() {
		select {
		case <-d.done:
		default:
			d.cmd.Process.Kill()
		}
		select {
		case <-d.done:
		case <-time.After(5 * time.Second):
			t.Error("daemon did not exit")
		}
	})
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if validateSocket(d.socket) == nil {
			return d
		}
		select {
		case <-d.done:
			t.Fatal("daemon exited before RPC startup", d.err)
		case <-deadline.C:
			t.Fatal("daemon RPC startup timed out")
		case <-ticker.C:
		}
	}
}

func TestTwoDaemonInstances(t *testing.T) {
	dir := unixTestDir(t)
	binary := os.Getenv("GALBEN_TEST_DAEMON_PATH")
	if binary == "" {
		t.Skip("set GALBEN_TEST_DAEMON_PATH to a testnet galbend binary")
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	version, err := exec.Command(binary, "--version").Output()
	if err != nil || !bytes.Contains(version, []byte("network=testnet")) {
		t.Fatal("testnet galbend required")
	}
	a := launchDaemon(t, binary, filepath.Join(dir, "a"), testToken, strings.Repeat("b", 64))
	b := launchDaemon(t, binary, filepath.Join(dir, "b"), strings.Repeat("c", 64), strings.Repeat("d", 64))
	invoke := func(d *daemonInstance, token string, want int, args ...string) []byte {
		t.Helper()
		var out, stderr bytes.Buffer
		all := append([]string{"--socket", d.socket, "--token-file", token, "--json"}, args...)
		if code := Run(context.Background(), all, &out, &stderr); code != want {
			t.Fatal(code, stderr.String())
		}
		if want != ExitSuccess && out.Len() != 0 {
			t.Fatal("failed command wrote stdout")
		}
		return out.Bytes()
	}
	state := func(d *daemonInstance) string {
		var status struct {
			Network, PeerID string
			Height          uint64
		}
		if err := json.Unmarshal(invoke(d, d.read, ExitSuccess, "status"), &status); err != nil || status.Network != "testnet" || status.PeerID == "" || status.Height != 0 {
			t.Fatal("unexpected status", err)
		}
		return status.PeerID
	}
	idA, idB := state(a), state(b)
	if idA == idB {
		t.Fatal("instances have the same peer identity")
	}
	for _, d := range []*daemonInstance{a, b} {
		for _, args := range [][]string{{"peers"}, {"sync"}, {"blockchain", "info"}, {"mempool", "info"}} {
			invoke(d, d.read, ExitSuccess, args...)
		}
	}
	invoke(a, a.read, ExitRejected, "stop")
	invoke(a, a.stop, ExitSuccess, "stop")
	select {
	case <-a.done:
		if a.err != nil {
			t.Fatal(a.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("instance A did not stop")
	}
	invoke(a, a.read, ExitUnavailable, "status")
	select {
	case <-b.done:
		t.Fatal("instance B unexpectedly stopped")
	default:
	}
	if state(b) != idB {
		t.Fatal("instance B identity changed")
	}
	invoke(b, b.stop, ExitSuccess, "stop")
	select {
	case <-b.done:
		if b.err != nil {
			t.Fatal(b.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("instance B did not stop")
	}
	for _, d := range []*daemonInstance{a, b} {
		for _, file := range []string{d.read, d.stop} {
			token, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(d.log.Bytes(), token) {
				t.Fatal("token in daemon logs")
			}
		}
		if _, err := os.Lstat(d.socket); !os.IsNotExist(err) {
			t.Fatal("socket remains", err)
		}
	}
}

func TestSocketValidation(t *testing.T) {
	dir := unixTestDir(t)
	path := filepath.Join(dir, "rpc.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for _, tc := range []struct {
		dirMode, socketMode os.FileMode
		valid               bool
	}{
		{0700, 0600, true},
		{0700, 0660, false},
		{0755, 0600, false},
		{0700, 0600, true},
	} {
		if err := os.Chmod(dir, tc.dirMode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, tc.socketMode); err != nil {
			t.Fatal(err)
		}
		if (validateSocket(path) == nil) != tc.valid {
			t.Fatalf("directory %o, socket %o", tc.dirMode, tc.socketMode)
		}
	}
	file := privateToken(t, dir, "regular", testToken)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(dir, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(child, alias); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{file, link, dir + "/./rpc.sock", alias + "/../rpc.sock"} {
		if validateSocket(name) == nil {
			t.Fatal("invalid socket path accepted", name)
		}
	}
}

func TestUnixWalletPage(t *testing.T) {
	dir := unixTestDir(t)
	socket := filepath.Join(dir, "rpc.sock")
	token := privateToken(t, dir, "wallet", testToken)
	credentials, err := rpc.NewCredentials(map[rpc.Permission]string{rpc.Read: strings.Repeat("b", 64), rpc.Wallet: testToken})
	if err != nil {
		t.Fatal(err)
	}
	server, err := rpc.Start(rpc.Config{Socket: socket, Credentials: credentials, Timeout: time.Second, RequestHandler: func(ctx context.Context, req rpc.Request) (any, error) {
		offset, limit := req.Params.Page()
		if req.Method != "wallet.addresses" || offset != 7 || limit != 2 {
			return nil, rpc.ErrInvalidParams
		}
		return map[string]any{"Offset": offset, "Limit": limit, "Total": 3, "Addresses": []any{}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	args := []string{"--socket", socket, "--token-file", token, "--offset", "7", "--limit", "2", "--json", "wallet", "addresses"}
	var out, stderr bytes.Buffer
	if code := Run(context.Background(), args, &out, &stderr); code != ExitSuccess || !strings.Contains(out.String(), `"Addresses": []`) {
		t.Fatal(code, stderr.String(), out.String())
	}
}
