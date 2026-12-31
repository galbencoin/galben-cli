// Options and result checks of the wallet commands.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"galben.org/rpc"
)

const (
	walletAddress = "glb1AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBBcMcAA"
	tipFields     = `"ChainID":"chain","Genesis":"genesis","Tip":"tip","Height":3`
	balanceResult = `{` + tipFields + `,"Address":"","Balance":{"Total":"12345678901234567890.12345678","Available":"1","Locked":"0","Immature":"0","PendingIncoming":"0","PendingOutgoing":"0","Spendable":"1"}}`
	record        = `{"ID":"id","Group":"group","Status":"pending","Type":1,"Source":"","Payments":[{"Address":"dest","Amount":"0.00000001"}],"Fee":"0","Debit":"1","Timestamp":1,"Until":2,"Height":0,"Confirmations":0,"Block":"block","Local":true,"Internal":false}`
	historyResult = `{` + tipFields + `,"Scope":"retained-and-cached","Offset":0,"Limit":100,"Records":[` + record + `]}`
	addressResult = `{"Offset":0,"Limit":100,"Total":1,"Addresses":[{"Index":0,"Address":"` + walletAddress + `","Archived":false}]}`
)

func TestWalletValidation(t *testing.T) {
	for _, amount := range []string{"", " ", "NaN", "-1", "1e5", ".5", "0.", "1.2.3", "1a"} {
		if isDecimal(amount) {
			t.Fatal("invalid decimal accepted", amount)
		}
	}
	for _, amount := range []string{"0", "1.0", "12345678901234567890.12345678901234567890"} {
		if !isDecimal(amount) {
			t.Fatal("valid decimal rejected", amount)
		}
	}
	for _, change := range [][2]string{
		{record, "null"}, {record, "1"}, {record, "{}"},
		{`"ID":"id"`, `"ID":null`}, {`"Status":"pending"`, `"Status":""`},
		{`"Type":1`, `"Type":256`}, {`"Local":true`, `"Local":1`},
		{`"Fee":"0"`, `"Fee":"bad"`}, {`"Debit":"1"`, `"Debit":1`},
		{`"Amount":"0.00000001"`, `"Amount":"-1"`},
		{`"Payments":[`, `"Payments":[null,`}, {`"Payments"`, `"Other"`},
		{`"Scope":"retained-and-cached"`, `"Scope":"other"`},
		{`"ID":"id"`, `"ID":null,"ID":"id"`},
	} {
		result := strings.Replace(historyResult, change[0], change[1], 1)
		raw := []byte(`{"version":1,"result":` + result + `}`)
		if !json.Valid(raw) || result == historyResult {
			t.Fatal("invalid fixture", change)
		}
		for _, method := range []string{"wallet.history", "wallet.pending"} {
			if _, err := decodeResponse(raw, 200, method, nil, nil); err != errResponse {
				t.Fatal("invalid record accepted", change)
			}
		}
	}
}

func TestWalletCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions required")
	}
	dir := t.TempDir()
	wallet := privateToken(t, dir, "wallet", testToken)
	read := privateToken(t, dir, "read", strings.Repeat("b", 64))
	socket := filepath.Join(dir, "rpc.sock")
	check := func(method, flags, params, result string, want int) {
		t.Helper()
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			var req struct {
				Version int
				Method  string
				Params  json.RawMessage
			}
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Version != rpc.Version || req.Method != method || string(req.Params) != params {
				t.Errorf("unexpected request: %s %s", req.Method, req.Params)
			}
			if r.Header.Get("Authorization") != "Bearer "+testToken {
				w.WriteHeader(403)
				io.WriteString(w, `{"version":1,"error":{"code":"forbidden","message":"denied"}}`)
				return
			}
			if status, _ := rpc.DescribeError(result); status != 0 {
				w.WriteHeader(status)
				io.WriteString(w, `{"version":1,"error":{"code":"`+result+`","message":"unavailable"}}`)
				return
			}
			io.WriteString(w, `{"version":1,"result":`+result+`}`)
		}))
		defer server.Close()
		connect := func(string) (dialFunc, error) { return testDial(server), nil }
		for i, jsonOutput := range []bool{false, true} {
			token := wallet
			if result == "forbidden" {
				token = read
			}
			args := []string{"--socket", socket, "--token-file", token}
			if jsonOutput {
				args = append(args, "--json")
			}
			args = append(args, strings.Fields(flags)...)
			args = append(args, strings.Split(method, ".")...)
			var out, stderr bytes.Buffer
			code := run(context.Background(), args, &out, &stderr, connect)
			if code != want || calls.Load() != int32(i+1) {
				t.Fatalf("%s %s: got %d, want %d: %s", method, flags, code, want, stderr.String())
			}
			if want != ExitSuccess {
				if out.Len() != 0 || stderr.Len() == 0 || (method == "stop" && !strings.Contains(stderr.String(), "stop outcome unknown")) {
					t.Fatal("unexpected failure output", out.String(), stderr.String())
				}
				continue
			}
			if out.Len() == 0 || stderr.Len() != 0 {
				t.Fatal("unexpected success output", stderr.String())
			}
			if jsonOutput {
				var value any
				d := json.NewDecoder(strings.NewReader(result))
				d.UseNumber()
				if err := d.Decode(&value); err != nil {
					t.Fatal(err)
				}
				expected, err := json.MarshalIndent(value, "", "  ")
				if err != nil || out.String() != string(expected)+"\n" {
					t.Fatal("result changed", out.String())
				}
			}
		}
	}
	for _, method := range []string{"wallet.addresses", "wallet.balance", "wallet.history", "wallet.pending"} {
		check(method, "", "", "forbidden", ExitRejected)
	}
	check("wallet.balance", "", "", balanceResult, ExitSuccess)
	addressed := strings.Replace(balanceResult, `"Address":""`, `"Address":"`+walletAddress+`"`, 1)
	flags, params := "--address "+walletAddress, `{"address":"`+walletAddress+`"}`
	check("wallet.balance", flags, params, addressed, ExitSuccess)
	check("wallet.balance", flags, params, balanceResult, ExitProtocol)
	check("wallet.balance", flags, params, strings.Replace(addressed, walletAddress, "other", 1), ExitProtocol)
	check("wallet.balance", "", "", addressed, ExitProtocol)
	check("wallet.balance", "", "", strings.Replace(balanceResult, `"Locked":"0"`, `"Locked":"bad"`, 1), ExitProtocol)
	for _, method := range []string{"wallet.addresses", "wallet.history", "wallet.pending"} {
		result := historyResult
		if method == "wallet.addresses" {
			result = addressResult
		}
		check(method, "", "", result, ExitSuccess)
		check(method, "--offset 1", `{"offset":1}`, result, ExitProtocol)
		check(method, "--limit 1", `{"limit":1}`, result, ExitProtocol)
		check(method, "--limit 1000", `{"limit":1000}`, strings.Replace(result, `"Limit":100`, `"Limit":1000`, 1), ExitSuccess)
		page := strings.Replace(result, `"Offset":0,"Limit":100`, `"Offset":7,"Limit":1`, 1)
		page = page[:strings.Index(page, "[")+1] + "]}"
		check(method, "--offset 7 --limit 1", `{"offset":7,"limit":1}`, page, ExitSuccess)
		row := result[strings.Index(result, "[")+1 : len(result)-2]
		two := strings.Replace(result, row, row+","+row, 1)
		two = strings.Replace(two, `"Total":1`, `"Total":2`, 1)
		check(method, "", "", two, ExitSuccess)
		check(method, "--limit 1", `{"limit":1}`, strings.Replace(two, `"Limit":100`, `"Limit":1`, 1), ExitProtocol)
	}
	for _, code := range []string{"page_too_large", "wallet_indexes_required", "wallet_backend_unavailable"} {
		check("wallet.history", "", "", code, ExitRejected)
	}
	check("stop", "", "", `{"Stopping":true,"Extra":[{"a":1},{"a":2}]}`, ExitSuccess)
	for _, result := range []string{
		`{"Stopping":false,"Stopping":true}`, `{"Stopping":true,"Stopping":false}`,
		`{"Stopping":false,"Stopp\u0069ng":true}`, `{"Stopping":true,"Extra":[{"a":null,"a":2}]}`,
	} {
		check("stop", "", "", result, ExitProtocol)
	}
}

func TestInvalidWalletOptions(t *testing.T) {
	connect := func(string) (dialFunc, error) {
		t.Fatal("unexpected connection")
		return nil, errSocket
	}
	dir := t.TempDir()
	base := []string{"--socket", filepath.Join(dir, "rpc.sock"), "--token-file", filepath.Join(dir, "missing")}
	for _, args := range []string{
		"--limit 0 wallet addresses", "--limit 1001 wallet history", "--offset -1 wallet pending",
		"--address invalid wallet balance", "--limit 1 wallet balance", "--offset 0 status",
		"--address " + walletAddress + " wallet history",
	} {
		var out, stderr bytes.Buffer
		if code := run(context.Background(), append(base, strings.Fields(args)...), &out, &stderr, connect); code != ExitUsage || out.Len() != 0 {
			t.Fatal(args, code)
		}
	}
}
