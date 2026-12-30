// Package rpc implements the local, versioned Galben RPC transport.
package rpc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha3"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	Version              = 1
	Path                 = "/v1/rpc"
	MaxRequestBytes      = 16 << 10
	MaxResponseBytes     = 1 << 20
	maxSocketPath        = len(syscall.RawSockaddrUnix{}.Path) - 1
	maxConnections       = 16
	maxCalls             = 8
	maxRequestsPerSecond = 32
)

var (
	ErrUnavailable   = errors.New("RPC operation unavailable")
	ErrInvalidParams = errors.New("invalid RPC parameters")
	ErrWalletIndexes = errors.New("wallet synchronization requires transaction and address indexes")
	ErrWalletBackend = errors.New("wallet backend unavailable or tip changed; retry")
)

type Permission string

const (
	Read   Permission = "read"
	Stop   Permission = "stop"
	Mining Permission = "mining"
	Wallet Permission = "wallet"
)

type Request struct {
	Version int     `json:"version"`
	Method  string  `json:"method"`
	Params  *Params `json:"params,omitempty"`
}

// Params contains the optional arguments for the wallet query methods.
// Pointers preserve the distinction between omitted and explicit values.
type Params struct {
	Address *string `json:"address,omitempty"`
	Offset  *int    `json:"offset,omitempty"`
	Limit   *int    `json:"limit,omitempty"`
}

func (p *Params) Page() (offset, limit int) {
	limit = 100
	if p != nil {
		if p.Offset != nil {
			offset = *p.Offset
		}
		if p.Limit != nil {
			limit = *p.Limit
		}
	}
	return
}

func pageMethod(method string) bool {
	return method == "wallet.addresses" || method == "wallet.history" || method == "wallet.pending"
}

// ValidateParams is also used by the CLI before opening a socket.
func ValidateParams(method string, p *Params) error {
	if p == nil {
		return nil
	}
	if pageMethod(method) {
		offset, limit := p.Page()
		if p.Address != nil || offset < 0 || limit < 1 || limit > 1000 {
			return ErrInvalidParams
		}
		return nil
	}
	if method != "wallet.balance" || p.Offset != nil || p.Limit != nil {
		return ErrInvalidParams
	}
	if p.Address != nil {
		// Check the public address encoding and checksum before any I/O.
		// The wallet further verifies that the address belongs to it.
		address := *p.Address
		if len(address) != 74 || !strings.HasPrefix(address, "glb1") {
			return ErrInvalidParams
		}
		raw, err := base64.RawURLEncoding.Strict().DecodeString(address[4:68])
		if err != nil || len(raw) != 48 || bytes.Equal(raw, make([]byte, 48)) {
			return ErrInvalidParams
		}
		sum := sha3.Sum384(append([]byte("glb1"), raw...))
		if address[68:] != base64.RawURLEncoding.EncodeToString(sum[:4]) {
			return ErrInvalidParams
		}
	}
	return nil
}

func decodeParams(raw json.RawMessage) (*Params, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return nil, ErrInvalidParams
	}
	p := &Params{}
	seen := make(map[string]bool)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] {
			return nil, ErrInvalidParams
		}
		seen[name] = true
		switch name {
		case "address":
			if d.Decode(&p.Address) != nil || p.Address == nil {
				return nil, ErrInvalidParams
			}
		case "offset":
			if d.Decode(&p.Offset) != nil || p.Offset == nil {
				return nil, ErrInvalidParams
			}
		case "limit":
			if d.Decode(&p.Limit) != nil || p.Limit == nil {
				return nil, ErrInvalidParams
			}
		default:
			return nil, ErrInvalidParams
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || d.Decode(new(any)) != io.EOF {
		return nil, ErrInvalidParams
	}
	return p, nil
}

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type Response struct {
	Version int    `json:"version"`
	Result  any    `json:"result,omitempty"`
	Error   *Error `json:"error,omitempty"`
}

// Credentials contains only token hashes. Tokens must be distinct 32-byte
// random values encoded as 64 lower-case hexadecimal characters.
type Credentials struct {
	hashes map[Permission][32]byte
}

func validToken(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func NewCredentials(tokens map[Permission]string) (Credentials, error) {
	c := Credentials{hashes: make(map[Permission][32]byte)}
	for role, token := range tokens {
		if (role != Read && role != Stop && role != Mining && role != Wallet) || !validToken(token) {
			return Credentials{}, errors.New("invalid RPC credentials")
		}
		h := sha256.Sum256([]byte(token))
		for _, previous := range c.hashes {
			if h == previous {
				return Credentials{}, errors.New("RPC credentials must be distinct")
			}
		}
		c.hashes[role] = h
	}
	if _, ok := c.hashes[Read]; !ok {
		return Credentials{}, errors.New("RPC read credential required")
	}
	return c, nil
}

// DecodeCredentials rejects duplicate/unknown fields and trailing data.
func DecodeCredentials(raw []byte) (Credentials, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return Credentials{}, errors.New("invalid RPC credentials")
	}
	tokens := make(map[Permission]string)
	for d.More() {
		k, err := d.Token()
		name, ok := k.(string)
		if err != nil || !ok {
			return Credentials{}, errors.New("invalid RPC credentials")
		}
		role := Permission(name)
		if _, ok := tokens[role]; ok {
			return Credentials{}, errors.New("invalid RPC credentials")
		}
		var token string
		if d.Decode(&token) != nil {
			return Credentials{}, errors.New("invalid RPC credentials")
		}
		tokens[role] = token
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return Credentials{}, errors.New("invalid RPC credentials")
	}
	if d.Decode(new(any)) != io.EOF {
		return Credentials{}, errors.New("invalid RPC credentials")
	}
	return NewCredentials(tokens)
}

func (c Credentials) authenticate(header string) Permission {
	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || !validToken(token) {
		return ""
	}
	hash := sha256.Sum256([]byte(token))
	var role Permission
	for p, h := range c.hashes {
		if subtle.ConstantTimeCompare(hash[:], h[:]) == 1 {
			role = p
		}
	}
	return role
}

func required(method string) Permission {
	switch method {
	case "status", "peers", "sync", "blockchain.info", "mempool.info":
		return Read
	case "stop":
		return Stop
	case "mining.status":
		return Mining
	case "wallet.status", "wallet.addresses", "wallet.balance", "wallet.history", "wallet.pending":
		return Wallet
	}
	return ""
}

// Handler must return promptly on cancellation. Stop is delivered separately
// after the successful response has been written.
type Handler func(context.Context, string) (any, error)

// RequestHandler receives validated arguments and must honor cancellation.
// Handler remains available for existing parameterless providers.
type RequestHandler func(context.Context, Request) (any, error)

type Config struct {
	Socket         string
	Credentials    Credentials
	Timeout        time.Duration
	Handler        Handler
	RequestHandler RequestHandler
	Stop           func()
}

type Server struct {
	http     *http.Server
	listener *limitedListener
	socket   string
	info     os.FileInfo
	done     chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	closed   bool
	pending  map[net.Conn]struct{}
	window   time.Time
	requests int
	calls    chan struct{}
	workers  sync.WaitGroup
	once     sync.Once
	serveErr error
	closeErr error
}

// ValidateSocket does not create anything. The containing directory must be
// private and controlled by the operator. Existing paths are never unlinked.
func ValidateSocket(path string) error {
	if runtime.GOOS == "windows" || !filepath.IsAbs(path) {
		return errors.New("RPC requires an absolute Unix socket path")
	}
	if len(path) > maxSocketPath {
		return errors.New("RPC socket path is too long")
	}
	parent := filepath.Dir(path)
	info, err := os.Lstat(parent)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("RPC requires a private socket directory")
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return errors.New("RPC socket path must not exist")
	}
	return nil
}

func Start(c Config) (*Server, error) {
	if (c.Handler == nil && c.RequestHandler == nil) || c.Timeout <= 0 || c.Timeout > 30*time.Second || len(c.Credentials.hashes) == 0 {
		return nil, errors.New("invalid RPC configuration")
	}
	if err := ValidateSocket(c.Socket); err != nil {
		return nil, err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: c.Socket, Net: "unix"})
	if err != nil {
		return nil, errors.New("RPC socket listen failed")
	}
	l.SetUnlinkOnClose(false)
	info, err := os.Lstat(c.Socket)
	if err != nil {
		l.Close()
		return nil, errors.New("RPC socket verification failed")
	}
	if err := os.Chmod(c.Socket, 0600); err != nil {
		l.Close()
		return nil, errors.Join(errors.New("RPC socket permissions failed"), removeSocket(c.Socket, info))
	}
	return startListener(c, l, info), nil
}

// startListener is shared with transport-independent tests. Production Start
// accepts only a private Unix socket.
func startListener(c Config, l net.Listener, info os.FileInfo) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{socket: c.Socket, info: info, done: make(chan struct{}), ctx: ctx, cancel: cancel, calls: make(chan struct{}, maxCalls)}
	s.pending = make(map[net.Conn]struct{})
	s.listener = &limitedListener{Listener: l, slots: make(chan struct{}, maxConnections), done: make(chan struct{})}
	s.http = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.serve(c, w, r) }),
		ReadHeaderTimeout: c.Timeout, ReadTimeout: c.Timeout, WriteTimeout: 2 * c.Timeout, IdleTimeout: c.Timeout,
		ConnState: s.trackPending, MaxHeaderBytes: 4096, ErrorLog: log.New(io.Discard, "", 0),
		BaseContext: func(net.Listener) context.Context { return ctx }}
	s.http.SetKeepAlivesEnabled(false)
	go func() {
		defer close(s.done)
		if err := s.http.Serve(s.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.serveErr = errors.New("RPC listener failed")
		}
	}()
	return s
}

// Connections without a complete request have no response to drain.
func (s *Server) trackPending(c net.Conn, state http.ConnState) {
	s.mu.Lock()
	if state != http.StateNew {
		delete(s.pending, c)
	} else if !s.closed {
		s.pending[c] = struct{}{}
	} else {
		s.mu.Unlock()
		c.Close()
		return
	}
	s.mu.Unlock()
}

func removeSocket(path string, info os.FileInfo) error {
	if info == nil {
		return nil
	}
	actual, err := os.Lstat(path)
	if err == nil {
		if !os.SameFile(info, actual) {
			return nil
		}
		err = os.Remove(path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("RPC socket cleanup failed")
	}
	return nil
}

func (s *Server) Done() <-chan struct{} { return s.done }

func (s *Server) Close() error {
	s.once.Do(func() {
		s.mu.Lock()
		s.closed = true
		pending := s.pending
		s.pending = nil
		s.mu.Unlock()
		s.cancel()
		for c := range pending {
			c.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.http.Shutdown(ctx); err != nil {
			if !errors.Is(err, context.DeadlineExceeded) {
				s.closeErr = errors.New("RPC shutdown failed")
			}
			if err := s.http.Close(); err != nil {
				s.closeErr = errors.Join(s.closeErr, errors.New("RPC forced close failed"))
			}
		}
		_ = s.listener.Close()
		<-s.done
		s.workers.Wait()
		s.closeErr = errors.Join(s.closeErr, s.serveErr, removeSocket(s.socket, s.info))
	})
	return s.closeErr
}

func failure(w http.ResponseWriter, status int, code, message string) {
	writeResponse(w, status, Response{Version: Version, Error: &Error{code, message}}, "")
}

func writeResponse(w http.ResponseWriter, status int, reply Response, method string) bool {
	if status == http.StatusOK {
		result, err := json.Marshal(reply.Result)
		if err != nil {
			failure(w, 500, "response_limit", "RPC response unavailable")
			return false
		}
		if bytes.Equal(result, []byte("null")) {
			failure(w, 503, "unavailable", "RPC operation unavailable")
			return false
		}
		reply.Result = json.RawMessage(result)
	}
	raw, err := json.Marshal(reply)
	if err == nil && len(raw) > MaxResponseBytes && pageMethod(method) {
		status = http.StatusRequestEntityTooLarge
		raw = []byte(`{"version":1,"error":{"code":"page_too_large","message":"RPC page too large; request fewer records"}}`)
	} else if err != nil || len(raw) > MaxResponseBytes {
		status = http.StatusInternalServerError
		raw = []byte(`{"version":1,"error":{"code":"response_limit","message":"RPC response unavailable"}}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, err = w.Write(raw)
	return err == nil && status == http.StatusOK
}

func (s *Server) serve(c Config, w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	now := time.Now()
	if now.Sub(s.window) >= time.Second {
		s.window = now
		s.requests = 0
	}
	s.requests++
	limited := s.requests > maxRequestsPerSecond || s.closed
	s.mu.Unlock()
	if limited {
		failure(w, 429, "rate_limit", "RPC request limit reached")
		return
	}
	role := c.Credentials.authenticate(r.Header.Get("Authorization"))
	if role == "" || len(r.Header.Values("Authorization")) != 1 {
		failure(w, 401, "unauthorized", "RPC authentication required")
		return
	}
	if r.Method != "POST" || r.URL.Path != Path || r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/json" {
		failure(w, 400, "invalid_request", "Invalid RPC request")
		return
	}
	// Parse object keys explicitly to reject duplicates and unknown fields.
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxRequestBytes))
	var req Request
	var rawParams json.RawMessage
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		failure(w, 400, "invalid_request", "Invalid RPC request")
		return
	}
	seen := make(map[string]bool)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] {
			failure(w, 400, "invalid_request", "Invalid RPC request")
			return
		}
		seen[name] = true
		switch name {
		case "version":
			err = d.Decode(&req.Version)
		case "method":
			err = d.Decode(&req.Method)
		case "params":
			err = d.Decode(&rawParams)
		default:
			err = errors.New("unknown field")
		}
		if err != nil {
			failure(w, 400, "invalid_request", "Invalid RPC request")
			return
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || d.Decode(new(any)) != io.EOF || req.Version != Version || req.Method == "" {
		failure(w, 400, "invalid_request", "Invalid RPC request")
		return
	}
	permission := required(req.Method)
	if permission == "" {
		failure(w, 404, "method_not_found", "Unknown RPC method")
		return
	}
	if role != permission {
		failure(w, 403, "forbidden", "RPC permission denied")
		return
	}
	if seen["params"] {
		req.Params, err = decodeParams(rawParams)
		if err != nil || ValidateParams(req.Method, req.Params) != nil {
			failure(w, 400, "invalid_request", "Invalid RPC parameters")
			return
		}
	}
	select {
	case s.calls <- struct{}{}:
	default:
		failure(w, 429, "rate_limit", "RPC request limit reached")
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		<-s.calls
		failure(w, 503, "unavailable", "RPC operation unavailable")
		return
	}
	s.workers.Add(1)
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), c.Timeout)
	defer cancel()
	type outcome struct {
		value any
		err   error
	}
	result := make(chan outcome, 1)
	go func() {
		defer s.workers.Done()
		defer func() { <-s.calls }()
		if req.Method == "stop" {
			if c.Stop == nil {
				result <- outcome{err: ErrUnavailable}
			} else {
				result <- outcome{value: struct{ Stopping bool }{true}}
			}
			return
		}
		var value any
		var err error
		if c.RequestHandler != nil {
			value, err = c.RequestHandler(ctx, req)
		} else if pageMethod(req.Method) || req.Method == "wallet.balance" {
			err = ErrUnavailable
		} else {
			value, err = c.Handler(ctx, req.Method)
		}
		result <- outcome{value, err}
	}()
	cancelled := func() {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			failure(w, 504, "timeout", "RPC request timed out")
		} else {
			failure(w, 503, "unavailable", "RPC operation unavailable")
		}
	}
	select {
	case <-ctx.Done():
		cancelled()
	case res := <-result:
		if ctx.Err() != nil {
			cancelled()
			return
		}
		if res.err != nil {
			switch {
			case errors.Is(res.err, ErrInvalidParams):
				failure(w, 400, "invalid_request", "Invalid RPC parameters")
			case errors.Is(res.err, ErrWalletIndexes):
				failure(w, 503, "wallet_indexes_required", ErrWalletIndexes.Error())
			case errors.Is(res.err, ErrWalletBackend):
				failure(w, 503, "wallet_backend_unavailable", ErrWalletBackend.Error())
			default:
				failure(w, 503, "unavailable", "RPC operation unavailable")
			}
			return
		}
		if writeResponse(w, 200, Response{Version: Version, Result: res.value}, req.Method) && req.Method == "stop" {
			c.Stop()
		}
	}
}

type limitedListener struct {
	net.Listener
	slots chan struct{}
	done  chan struct{}
	once  sync.Once
}

func (l *limitedListener) Accept() (net.Conn, error) {
	select {
	case l.slots <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &limitedConn{Conn: c, release: func() { <-l.slots }}, nil
}
func (l *limitedListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type limitedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitedConn) Close() error { err := c.Conn.Close(); c.once.Do(c.release); return err }
