package rpc

// Methods of protocol version 1.
const (
	MethodStatus          = "status"
	MethodPeers           = "peers"
	MethodSync            = "sync"
	MethodBlockchainInfo  = "blockchain.info"
	MethodMempoolInfo     = "mempool.info"
	MethodStop            = "stop"
	MethodMiningStatus    = "mining.status"
	MethodWalletStatus    = "wallet.status"
	MethodWalletAddresses = "wallet.addresses"
	MethodWalletBalance   = "wallet.balance"
	MethodWalletHistory   = "wallet.history"
	MethodWalletPending   = "wallet.pending"
)

// Limits of the methods that return pages.
const (
	DefaultPageLimit = 100
	MaxPageLimit     = 1000
)

// RequiredPermission returns the permission that a method needs, or an empty
// value if the method does not exist.
func RequiredPermission(method string) Permission {
	switch method {
	case MethodStatus, MethodPeers, MethodSync, MethodBlockchainInfo, MethodMempoolInfo:
		return Read
	case MethodStop:
		return Stop
	case MethodMiningStatus:
		return Mining
	case MethodWalletStatus, MethodWalletAddresses, MethodWalletBalance, MethodWalletHistory, MethodWalletPending:
		return Wallet
	}
	return ""
}

// pageMethod reports whether a method returns pages.
func pageMethod(method string) bool {
	return method == MethodWalletAddresses || method == MethodWalletHistory || method == MethodWalletPending
}

// Error codes. Clients can depend on them.
const (
	CodeInvalidRequest           = "invalid_request"
	CodeUnauthorized             = "unauthorized"
	CodeForbidden                = "forbidden"
	CodeMethodNotFound           = "method_not_found"
	CodePageTooLarge             = "page_too_large"
	CodeRateLimit                = "rate_limit"
	CodeResponseLimit            = "response_limit"
	CodeUnavailable              = "unavailable"
	CodeWalletIndexesRequired    = "wallet_indexes_required"
	CodeWalletBackendUnavailable = "wallet_backend_unavailable"
	CodeTimeout                  = "timeout"
)

// DescribeError returns the HTTP status and the fixed message of an error code.
// It returns zero values if the code does not exist.
func DescribeError(code string) (status int, message string) {
	switch code {
	case CodeInvalidRequest:
		return 400, "invalid RPC request"
	case CodeUnauthorized:
		return 401, "RPC authentication required"
	case CodeForbidden:
		return 403, "RPC permission denied"
	case CodeMethodNotFound:
		return 404, "unknown RPC method"
	case CodePageTooLarge:
		return 413, "RPC page too large; request fewer records"
	case CodeRateLimit:
		return 429, "RPC request limit reached"
	case CodeResponseLimit:
		return 500, "RPC response unavailable"
	case CodeUnavailable:
		return 503, ErrUnavailable.Error()
	case CodeWalletIndexesRequired:
		return 503, ErrWalletIndexes.Error()
	case CodeWalletBackendUnavailable:
		return 503, ErrWalletBackend.Error()
	case CodeTimeout:
		return 504, "RPC request timed out"
	}
	return 0, ""
}
