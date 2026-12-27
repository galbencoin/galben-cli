package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"galben.org/rpc"
)

var (
	errSocket    = errors.New("daemon unavailable: RPC socket is missing, inaccessible or not private")
	errToken     = errors.New("invalid RPC token file: expected a private regular file containing one lowercase hexadecimal token")
	errTransport = errors.New("daemon unavailable: connection or request failed")
	errTimeout   = errors.New("daemon unavailable: request timed out or was cancelled")
	errResponse  = errors.New("invalid RPC response")
)

type remoteError struct {
	code    string
	message string
}

func (e remoteError) Error() string { return e.code + ": " + e.message }

// Only fixed local diagnostics are emitted, never an arbitrary server message.
var remoteErrors = map[string]struct {
	status  int
	message string
}{
	"invalid_request":            {400, "invalid RPC request"},
	"unauthorized":               {401, "RPC authentication required"},
	"forbidden":                  {403, "RPC permission denied"},
	"method_not_found":           {404, "unknown RPC method"},
	"rate_limit":                 {429, "RPC request limit reached"},
	"unavailable":                {503, "RPC operation unavailable"},
	"timeout":                    {504, "RPC request timed out"},
	"response_limit":             {500, "RPC response unavailable"},
	"page_too_large":             {413, "RPC page too large; request fewer records"},
	"wallet_indexes_required":    {503, "wallet synchronization requires transaction and address indexes"},
	"wallet_backend_unavailable": {503, "wallet backend unavailable or tip changed; retry"},
}

type dialFunc func(context.Context, string, string) (net.Conn, error)

func validateSocket(path string) error {
	if runtime.GOOS == "windows" || !filepath.IsAbs(path) {
		return errSocket
	}
	parent, err := os.Lstat(filepath.Dir(path))
	if err != nil || !parent.IsDir() || parent.Mode().Perm()&0077 != 0 {
		return errSocket
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		return errSocket
	}
	return nil
}

func unixDial(path string) (dialFunc, error) {
	if err := validateSocket(path); err != nil {
		return nil, err
	}
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		if err := validateSocket(path); err != nil {
			return nil, err
		}
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}, nil
}

func readToken(path string) ([]byte, error) {
	if runtime.GOOS == "windows" {
		return nil, errToken
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() < 64 || info.Size() > 65 {
		return nil, errToken
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errToken
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() || opened.Mode().Perm()&0077 != 0 {
		return nil, errToken
	}
	raw, err := io.ReadAll(io.LimitReader(f, 66))
	if err != nil {
		clear(raw)
		return nil, errToken
	}
	if len(raw) == 65 && raw[64] == '\n' {
		raw = raw[:64]
	}
	if len(raw) != 64 {
		clear(raw)
		return nil, errToken
	}
	for _, ch := range raw {
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			clear(raw)
			return nil, errToken
		}
	}
	return raw, nil
}

func request(ctx context.Context, dial dialFunc, token []byte, method string, timeout time.Duration) (any, error) {
	return requestWithParams(ctx, dial, token, method, timeout, nil)
}

func requestWithParams(ctx context.Context, dial dialFunc, token []byte, method string, timeout time.Duration, params *rpc.Params) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body, err := json.Marshal(rpc.Request{Version: rpc.Version, Method: method, Params: params})
	if err != nil {
		return nil, errResponse
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://local"+rpc.Path, bytes.NewReader(body))
	if err != nil {
		return nil, errResponse
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(token))
	transport := &http.Transport{
		DialContext: dial, DisableKeepAlives: true, DisableCompression: true,
		MaxResponseHeaderBytes: 8 << 10,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, errTimeout
		}
		return nil, errTransport
	}
	defer res.Body.Close()
	if res.Header.Get("Content-Type") != "application/json" {
		return nil, errResponse
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, rpc.MaxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, errTimeout
		}
		return nil, errTransport
	}
	if len(raw) > rpc.MaxResponseBytes {
		return nil, errResponse
	}
	return decodeResponse(raw, res.StatusCode, method, token)
}

// Decode the v1 envelope strictly; keep numeric result values exact.
func decodeResponse(raw []byte, status int, method string, token []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return nil, errResponse
	}
	var version int
	var result, failure json.RawMessage
	seen := make(map[string]bool)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] {
			return nil, errResponse
		}
		seen[name] = true
		switch name {
		case "version":
			err = d.Decode(&version)
		case "result":
			err = d.Decode(&result)
		case "error":
			err = d.Decode(&failure)
		default:
			return nil, errResponse
		}
		if err != nil {
			return nil, errResponse
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || d.Decode(new(any)) != io.EOF ||
		version != rpc.Version || seen["result"] == seen["error"] {
		return nil, errResponse
	}
	if seen["error"] {
		remote, err := decodeError(failure)
		if err != nil {
			return nil, errResponse
		}
		if known, ok := remoteErrors[remote.Code]; ok && known.status == status {
			return nil, remoteError{remote.Code, known.message}
		}
		return nil, errResponse
	}
	if status != http.StatusOK {
		return nil, errResponse
	}
	d = json.NewDecoder(bytes.NewReader(result))
	d.UseNumber()
	var value any
	if err := d.Decode(&value); err != nil || !validResult(method, value) || containsToken(value, string(token)) {
		return nil, errResponse
	}
	return value, nil
}

func decodeError(raw []byte) (rpc.Error, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return rpc.Error{}, errResponse
	}
	var remote rpc.Error
	seen := map[string]bool{}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] {
			return rpc.Error{}, errResponse
		}
		seen[name] = true
		switch name {
		case "code":
			err = d.Decode(&remote.Code)
		case "message":
			err = d.Decode(&remote.Message)
		default:
			return rpc.Error{}, errResponse
		}
		if err != nil {
			return rpc.Error{}, errResponse
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || d.Decode(new(any)) != io.EOF || remote.Code == "" || remote.Message == "" {
		return rpc.Error{}, errResponse
	}
	return remote, nil
}

// Result types are determined by the public v1 contract. Additive result
// fields are preserved, including exact JSON integers.
func validResult(method string, value any) bool {
	if method == "peers" {
		peers, ok := value.([]any)
		if !ok {
			return false
		}
		for _, peer := range peers {
			p, ok := peer.(map[string]any)
			if !ok || !isString(p["ID"]) {
				return false
			}
		}
		return true
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return false
	}
	switch method {
	case "status":
		_, peers := obj["Peers"].([]any)
		return isString(obj["Network"]) && isString(obj["PeerID"]) && isUint(obj["Height"]) && peers
	case "sync":
		return isString(obj["State"]) && isUint(obj["LocalHeight"])
	case "blockchain.info":
		return isString(obj["Network"]) && isString(obj["ChainID"]) && isString(obj["Genesis"]) && isString(obj["Tip"]) && isUint(obj["Height"])
	case "mempool.info":
		return isUint(obj["Transactions"]) && isUint(obj["UsedBytes"]) && isUint(obj["PendingBytes"]) && isUint(obj["Revision"])
	case "stop":
		stopping, ok := obj["Stopping"].(bool)
		return ok && stopping
	case "wallet.addresses":
		rows, ok := obj["Addresses"].([]any)
		if !ok || !isUint(obj["Offset"]) || !isUint(obj["Limit"]) || !isUint(obj["Total"]) {
			return false
		}
		for _, row := range rows {
			entry, ok := row.(map[string]any)
			if !ok || !isUint(entry["Index"]) || !isString(entry["Address"]) {
				return false
			}
			if _, ok := entry["Archived"].(bool); !ok {
				return false
			}
		}
		return true
	case "wallet.balance":
		balance, ok := obj["Balance"].(map[string]any)
		if !ok || !walletTipResult(obj) || !isString(obj["Address"]) {
			return false
		}
		for _, name := range []string{"Total", "Available", "Locked", "Immature", "PendingIncoming", "PendingOutgoing", "Spendable"} {
			if !isString(balance[name]) {
				return false
			}
		}
		return true
	case "wallet.history", "wallet.pending":
		_, ok := obj["Records"].([]any)
		return ok && walletTipResult(obj) && isString(obj["Scope"]) && isUint(obj["Offset"]) && isUint(obj["Limit"])
	case "mining.status", "wallet.status":
		enabled, ok := obj["Enabled"].(bool)
		return ok && (method != "wallet.status" || !enabled || isString(obj["Mode"]))
	}
	return false
}

func walletTipResult(obj map[string]any) bool {
	return isString(obj["ChainID"]) && isString(obj["Genesis"]) && isString(obj["Tip"]) && isUint(obj["Height"])
}

func isString(v any) bool { _, ok := v.(string); return ok }

func isUint(v any) bool {
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	// Parse as uint64, without losing precision or accepting a float.
	_, err := strconv.ParseUint(string(n), 10, 64)
	return err == nil
}

func containsToken(v any, token string) bool {
	if token == "" {
		return false
	}
	switch x := v.(type) {
	case string:
		return strings.Contains(x, token)
	case json.Number:
		return strings.Contains(string(x), token)
	case []any:
		for _, item := range x {
			if containsToken(item, token) {
				return true
			}
		}
	case map[string]any:
		for k, item := range x {
			if strings.Contains(k, token) || containsToken(item, token) {
				return true
			}
		}
	}
	return false
}
