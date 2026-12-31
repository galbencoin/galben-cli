package rpc

import (
	"log/slog"
	"net/http"
	"time"
)

// discard receives the messages of a server without a logger.
var discard = slog.New(slog.DiscardHandler)

// recorder remembers the error code of a response, or an empty value.
type recorder struct {
	http.ResponseWriter
	code string
}

// logRequest records the outcome of one request. The method is empty until it
// has been authenticated and recognized. Nothing else from the client is
// logged.
func (s *Server) logRequest(method, code string, elapsed time.Duration) {
	switch code {
	case "":
		s.logger.Debug("[rpc] Request completed", "method", method, "duration", elapsed)
	case CodeUnauthorized, CodeForbidden:
		s.logger.Info("[rpc] Request denied", "method", method, "code", code)
	default:
		s.logger.Debug("[rpc] Request failed", "method", method, "code", code, "duration", elapsed)
	}
}
