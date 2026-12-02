package trader

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
)

// newOKXLeverageCapServer serves one instrument with the given maximum
// leverage ("" = not reported) and records every leverage the trader sets.
func newOKXLeverageCapServer(t *testing.T, maxLever string) (*OKXTrader, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var set []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == okxLeveragePath:
			raw, _ := io.ReadAll(r.Body)
			var body map[string]interface{}
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			set = append(set, body["lever"].(string))
			mu.Unlock()
			_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[]}`))
		case r.URL.Path == okxOrderPath && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[{"ordId":"order-1","clOrdId":"c1","sCode":"0","sMsg":""}]}`))
		case r.URL.Path == okxInstrumentsPath:
			_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[{"instId":"BTC-USDT-SWAP","instType":"SWAP","state":"live","baseCcy":"BTC","quoteCcy":"USDT","settleCcy":"USDT","ctType":"linear","ctVal":"0.1","lotSz":"1","minSz":"1","maxMktSz":"1000","tickSz":"0.1","lever":"` + maxLever + `"}]}`))
		default:
			_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[]}`))
		}
	}))
	oldURL := okxBaseURL
	okxBaseURL = srv.URL
	t.Cleanup(func() { okxBaseURL = oldURL; srv.Close() })
	return NewOKXTrader("k", "s", "p"), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), set...)
	}
}

// A synced leader leverage or a configured fixed leverage above the
// instrument's OKX maximum must open at the maximum instead of being rejected.
func TestOKXOpenCapsLeverageAtInstrumentMaximum(t *testing.T) {
	for _, tc := range []struct {
		name, maxLever string
		requested      int
		want           string
	}{
		{"above maximum", "20", 50, "20"},
		{"within maximum", "20", 10, "10"},
		{"maximum not reported", "", 50, "50"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, setLevers := newOKXLeverageCapServer(t, tc.maxLever)
			confirmed := 0
			if _, err := tr.openLong("BTCUSDT", 1, tc.requested, false, "", nil, func(l int) { confirmed = l }); err != nil {
				t.Fatal(err)
			}
			if got := setLevers(); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("leverage set=%v want [%s]", got, tc.want)
			}
			if want := tc.want; confirmed == 0 || strconv.Itoa(confirmed) != want {
				t.Fatalf("confirmed leverage=%d must report the leverage actually set (%s)", confirmed, want)
			}
		})
	}
}
