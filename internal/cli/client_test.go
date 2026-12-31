// Token files, strict decoding of responses and transport limits.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"galben.org/rpc"
)

const testToken = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func privateToken(t *testing.T, dir, name, token string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTokenFileValidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions required")
	}
	dir := t.TempDir()
	for _, raw := range []string{testToken, testToken + "\n"} {
		file := privateToken(t, dir, "token", raw)
		token, err := readToken(file)
		if err != nil || string(token) != testToken {
			t.Fatal("valid token rejected", err)
		}
		clear(token)
	}
	for _, raw := range []string{"", testToken + "\r\n", strings.ToUpper(testToken), testToken + "x", strings.Repeat("z", 64)} {
		file := privateToken(t, dir, "token", raw)
		if token, err := readToken(file); !errors.Is(err, errToken) || token != nil {
			t.Fatal("invalid token accepted")
		}
	}
	file := privateToken(t, dir, "token", testToken)
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readToken(file); !errors.Is(err, errToken) {
		t.Fatal("public token file accepted")
	}
	if err := os.Chmod(file, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readToken(link); !errors.Is(err, errToken) {
		t.Fatal("symlink accepted")
	}
	if _, err := readToken(dir); !errors.Is(err, errToken) {
		t.Fatal("directory accepted")
	}
}

func TestDecodeResponse(t *testing.T) {
	ok := `{"version":1,"result":{"Network":"testnet","ChainID":"chain","Genesis":"genesis","Tip":"tip","Height":18446744073709551615}}`
	value, err := decodeResponse([]byte(ok), 200, "blockchain.info", []byte(testToken), nil)
	if err != nil {
		t.Fatal(err)
	}
	if value.(map[string]any)["Height"].(json.Number).String() != "18446744073709551615" {
		t.Fatal("integer precision lost")
	}
	for _, raw := range []string{
		`{}`, `{"version":2,"result":{}}`, `{"version":1,"version":1,"result":{}}`,
		`{"version":1,"result":null}`, `{"version":1,"result":{},"error":{}}`,
		`{"version":1,"result":{},"unknown":true}`, ok + " {}", ok + ok,
		`{"version":1,"result":{"Network":"testnet","ChainID":"c","Genesis":"g","Tip":"t","Height":1.5}}`,
		`{"version":1,"result":{"Network":"testnet","ChainID":"c","Genesis":"g","Tip":"t","Height":-1}}`,
		`{"version":1,"result":{"Network":"testnet","ChainID":"c","Genesis":"g","Tip":"` + testToken + `","Height":0}}`,
	} {
		if _, err := decodeResponse([]byte(raw), 200, "blockchain.info", []byte(testToken), nil); !errors.Is(err, errResponse) {
			t.Fatal("invalid response accepted")
		}
	}
	for _, code := range []string{
		"invalid_request", "unauthorized", "forbidden", "method_not_found", "page_too_large", "rate_limit",
		"response_limit", "unavailable", "wallet_indexes_required", "wallet_backend_unavailable", "timeout",
	} {
		status, message := rpc.DescribeError(code)
		raw, _ := json.Marshal(rpc.Response{Version: rpc.Version, Error: &rpc.Error{Code: code, Message: testToken}})
		_, err := decodeResponse(raw, status, "status", []byte(testToken), nil)
		var remote remoteError
		if !errors.As(err, &remote) || remote != (remoteError{code, message}) || strings.Contains(err.Error(), testToken) {
			t.Fatal("invalid error mapping")
		}
	}
	for _, raw := range []string{
		`{"version":1,"error":{"code":"forbidden","code":"forbidden","message":"denied"}}`,
		`{"version":1,"error":{"code":"forbidden","message":"denied","extra":true}}`,
		`{"version":1,"error":{"code":"forbidden","message":null}}`,
		`{"version":1,"error":{"code":"unauthorized","message":"denied"}}`,
		`{"version":1,"error":{"code":"unknown","message":"denied"}}`,
	} {
		if _, err := decodeResponse([]byte(raw), 403, "stop", []byte(testToken), nil); !errors.Is(err, errResponse) {
			t.Fatal("invalid error accepted")
		}
	}

	if _, err := decodeResponse([]byte(`{"version":1,"result":{"Stopping":false}}`), 200, "stop", []byte(testToken), nil); !errors.Is(err, errResponse) {
		t.Fatal("false stop acknowledgement accepted")
	}
	if _, err := decodeResponse([]byte(`{"version":1,"error":{"code":"forbidden","message":"denied"}}`), 200, "stop", []byte(testToken), nil); !errors.Is(err, errResponse) {
		t.Fatal("incorrect status accepted")
	}
}

func testDial(server *httptest.Server) dialFunc {
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}
}

func TestRequestLimitsAndRedirect(t *testing.T) {
	sized := func(size int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			body := `{"version":1,"result":{"Network":"testnet","PeerID":"local","Height":0,"Peers":[]}}`
			w.Write([]byte(body + strings.Repeat(" ", size-len(body))))
		}
	}
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    error
	}{
		{"maximum", sized(rpc.MaxResponseBytes), nil},
		{"oversized", sized(rpc.MaxResponseBytes + 1), errResponse},
		{"content type", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("not JSON")) }, errResponse},
		{"timeout", func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(250 * time.Millisecond):
			}
		}, errTimeout},
		{"redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.1:1/secret", http.StatusTemporaryRedirect)
		}, errResponse},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(tc.handler)
			defer server.Close()
			timeout := 2 * time.Second
			if tc.name == "timeout" {
				timeout = 80 * time.Millisecond
			}
			_, err := requestWithParams(context.Background(), testDial(server), []byte(testToken), "status", timeout, nil)
			if !errors.Is(err, tc.want) {
				t.Fatal(err)
			}
		})
	}
}
