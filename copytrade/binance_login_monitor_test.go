package copytrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nofx/notifier"
	"nofx/store"
)

func TestBinanceLoginSevenRelationshipsOneRunning(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "seven.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err = st.BinanceCreds().Set("", "seven-leaders", "csrf"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		binanceCopyThrottles.Delete(smartMoneyCredentialKey("seven-leaders"))
		smartMoneyCredentialGates.Delete(smartMoneyCredentialKey("seven-leaders"))
	})
	var relationships []map[string]interface{}
	for i := 1; i <= 7; i++ {
		id := fmt.Sprintf("trader-%d", i)
		seedIncidentTrader(t, st, id, "copy_management", true)
		if _, err = st.DB().Exec("UPDATE traders SET decision_mode='copy_trade',is_running=? WHERE id=?", i == 1, id); err != nil {
			t.Fatal(err)
		}
		relationships = append(relationships, map[string]interface{}{"leadPortfolioId": "leader-" + id, "copyPortfolioId": "copy-" + id, "marginBalance": 100})
	}
	leader := "leader-trader-1"
	requests := map[string]int{}
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		endpoint := req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
		requests[endpoint]++
		switch endpoint {
		case BinanceAccountBaseInfoAPI:
			return smartHTTPResponse(200, `{"code":"000000","data":{"userId":"fixture"}}`), nil
		case BinanceLeadPortfolioDetailAPI:
			if req.URL.Query().Get("portfolioId") != leader {
				t.Fatalf("unexpected leader %s", req.URL.Query().Get("portfolioId"))
			}
			return smartHTTPResponse(200, `{"code":"000000","data":{"copyPortfolioId":"copy-trader-1","marginBalance":"100"}}`), nil
		case BinanceCopyTradePositionAPI:
			var body struct {
				PortfolioID string `json:"portfolioId"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.PortfolioID != "copy-trader-1" {
				t.Fatalf("position read for %q err=%v", body.PortfolioID, err)
			}
			return smartHTTPResponse(200, `{"code":"000000","data":[]}`), nil
		case BinanceCopyPortfolioDetailListAPI:
			raw, _ := json.Marshal(map[string]interface{}{"code": "000000", "data": relationships})
			return smartHTTPResponse(200, string(raw)), nil
		default:
			t.Fatalf("unexpected per-leader/history request: %s", endpoint)
			return nil, nil
		}
	})
	e, err := NewEngine("trader-1", &CopyConfig{ProviderType: ProviderBinance, LeaderID: leader}, func() float64 { return 100 }, func() map[string]*Position { return nil }, WithBinanceCredentialsLoader(st.BinanceCreds()))
	if err != nil {
		t.Fatal(err)
	}
	e.store = st
	p := e.provider.(*BinanceProvider)
	p.client.Transport = transport
	if err = e.InitIgnoredPositions(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err = e.syncLeaderState(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = p.GetCopyPortfolioDetail(leader); err != nil {
		t.Fatal(err)
	}
	probe := func(c *store.BinanceCredentials) (string, error) {
		p := NewBinanceProvider(c.P20T, c.CSRFToken)
		p.client.Transport = transport
		err := p.ValidateCredentials()
		return p.FetchedBinanceUserID(), err
	}
	now := time.Now()
	last := map[string]time.Time{}
	pollBinanceLogins(st, last, now, probe)
	pollBinanceLogins(st, last, now.Add(time.Minute), probe)
	// Opening the modal reads these two local queries.
	if list, err := st.BinanceCreds().List(); err != nil || len(list) != 1 {
		t.Fatalf("credentials=%d err=%v", len(list), err)
	}
	if ids, err := st.BinanceCreds().CountBinanceCopyTraderIDs(); err != nil || len(ids) != 7 {
		t.Fatalf("configured=%d err=%v", len(ids), err)
	}
	if _, err = st.DB().Exec("UPDATE traders SET is_running=0"); err != nil {
		t.Fatal(err)
	}
	pollBinanceLogins(st, last, now.Add(time.Hour), probe)
	for _, endpoint := range []string{BinanceAccountBaseInfoAPI, BinanceLeadPortfolioDetailAPI, BinanceCopyTradePositionAPI, BinanceCopyPortfolioDetailListAPI} {
		if requests[endpoint] != 1 {
			t.Fatalf("unexpected request counts: %v", requests)
		}
	}
}

func TestBinanceLoginRuntimeAndMail(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "runtime.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cs := st.BinanceCreds()
	if err := cs.Set("", "shared-cookie", "csrf"); err != nil {
		t.Fatal(err)
	}
	p := NewBinanceProviderWithLoader(cs, "default", "legacy-cookie", "legacy-csrf")
	p.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return smartHTTPResponse(200, `{"code":"100001005","message":"not login"}`), nil
	})
	eng := &Engine{store: st, traderID: "first", config: &CopyConfig{ProviderType: ProviderBinance, LeaderID: "leader"}}
	if _, err = p.GetAccountState("leader"); !eng.reportBinanceCredentialsExpired(err, "syncLeaderState") {
		t.Fatal("runtime expiry was lost")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		c, err := cs.Get("")
		if err != nil {
			t.Fatal(err)
		}
		if c.LastStatus == store.BinanceCredsStatusExpired {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("runtime did not update modal state")
		}
		time.Sleep(10 * time.Millisecond)
	}
	capture := &notifier.CaptureNotifier{}
	restore := notifier.SetGlobalForTesting(capture, true)
	defer restore()
	deliverBinanceLoginMail(context.Background(), st)
	if len(capture.Alerts) != 1 || capture.Alerts[0].Fields["Event"] != "first" || !capture.Alerts[0].BeforeSend() {
		t.Fatalf("missing first alert: %v", capture.Alerts)
	}
	first := capture.Alerts[0]
	first.StatusHook(notifier.DeliverySent, nil)
	if needed, err := cs.NeedsLoginProbe("default"); err != nil || !needed {
		t.Fatalf("failed startup must continue account-only probe: %v %v", needed, err)
	}
	for _, checkErr := range []error{errors.New("network error containing a private body"), &BinanceHTTPError{StatusCode: 429}, &BinanceHTTPError{StatusCode: 503}} {
		result, err := checkBinanceLogin(st, "default", func(*store.BinanceCredentials) (string, error) { return "", checkErr })
		c, _ := cs.Get("")
		if err != nil || result.Status != "error" || c.LastStatus != "expired" || strings.Contains(c.LastError, "private body") {
			t.Fatalf("transient: %v %v", result, err)
		}
	}
	if _, err = checkBinanceLogin(st, "default", func(*store.BinanceCredentials) (string, error) { return "fixture", nil }); err != nil {
		t.Fatal(err)
	}
	deliverBinanceLoginMail(context.Background(), st)
	if len(capture.Alerts) != 2 || capture.Alerts[1].Fields["Event"] != "recovered" {
		t.Fatalf("missing recovery: %v", capture.Alerts)
	}
	if needed, err := cs.NeedsLoginProbe("default"); err != nil || needed {
		t.Fatalf("idle after recovery: %v %v", needed, err)
	}
	if err := cs.Delete(""); err != nil {
		t.Fatal(err)
	}
	_, err = p.GetAccountState("leader")
	var shared *sharedBinanceAuthFailure
	if !errors.Is(err, ErrBinanceCredentialsExpired) || errors.As(err, &shared) {
		t.Fatalf("legacy fallback attributed to shared revision: %v", err)
	}
}

func TestBinanceLoginInFlightProbeCannotOverwriteRotation(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "rotation.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cs := st.BinanceCreds()
	if err := cs.Set("", "old", "csrf"); err != nil {
		t.Fatal(err)
	}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := checkBinanceLogin(st, "default", func(*store.BinanceCredentials) (string, error) {
			close(started)
			<-release
			return "", ErrBinanceCredentialsExpired
		})
		done <- err
	}()
	<-started
	if err := cs.Set("", "new", "csrf"); err != nil {
		t.Fatal(err)
	}
	if _, err := checkBinanceLogin(st, "default", func(*store.BinanceCredentials) (string, error) { return "new-user", nil }); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; !errors.Is(err, store.ErrBinanceObservationSuperseded) {
		t.Fatalf("obsolete response: %v", err)
	}
	c, err := cs.Get("")
	if err != nil || c.LastStatus != "valid" || c.BinanceUserID != "new-user" {
		t.Fatal("obsolete probe overwrote replacement")
	}
}

func TestBinanceLoginObserveAuthEvenWhenPortfolioCacheIsUsed(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "cached-auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cs := st.BinanceCreds()
	if err = cs.Set("", "cached-auth-fixture", "csrf"); err != nil {
		t.Fatal(err)
	}
	p := NewBinanceProviderWithLoader(cs, "default", "", "")
	p.copyDetails = map[string]*BinanceCopyPortfolioDetail{"leader": {LeadPortfolioID: "leader", MarginBalance: 100}}
	p.copyDetailsValid = true
	p.copyDetailsAt = time.Now().Add(-time.Hour)
	p.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) { return smartHTTPResponse(401, "{}"), nil })
	e := &Engine{provider: p, traderID: "trader", config: &CopyConfig{LeaderID: "leader", ProviderType: ProviderBinance}}
	e.SetStore(st)
	detail, err := p.GetCopyPortfolioDetail("leader")
	if err != nil || detail.MarginBalance != 100 {
		t.Fatalf("existing stale-cache behavior lost: %v %v", detail, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c, err := cs.Get("")
		if err != nil {
			t.Fatal(err)
		}
		if c.LastStatus == store.BinanceCredsStatusExpired {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("confirmed HTTP auth failure was hidden by the fallback cache")
}

func TestBinanceLoginSmartMoneyWireFailureUsesOriginalRevision(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "smart-auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cs := st.BinanceCreds()
	if err := cs.Set("", "smart-rotation", "csrf"); err != nil {
		t.Fatal(err)
	}
	original, _ := cs.Get("")
	p := NewBinanceSmartMoneyProviderWithLoader(cs, "default", "", "")
	p.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return smartHTTPResponse(200, `{"code":"100002002","success":false}`), nil
	})
	_, _, err = p.smartMoneyRequest(http.MethodGet, BinanceSmartMoneyProfileAPI, nil)
	var rejected *sharedBinanceAuthFailure
	if !errors.As(err, &rejected) || rejected.revision != original.Revision {
		t.Fatalf("request lost revision: %v", err)
	}
	if err := cs.Set("", "replacement", "csrf"); err != nil {
		t.Fatal(err)
	}
	if err := cs.ObserveLogin(rejected.label, rejected.revision, store.BinanceCredsStatusExpired, "", "", "trader", "leader", rejected.startedAt); !errors.Is(err, store.ErrBinanceObservationSuperseded) {
		t.Fatalf("old Smart Money response: %v", err)
	}
}
