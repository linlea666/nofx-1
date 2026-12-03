package api

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"nofx/store"
)

func TestBinanceLoginManagementUsesSharedIncidentWithoutProbingOnRead(t *testing.T) {
	_, st := newTraderSaveTestServer(t)
	handler := &CopyTradeHandler{store: st}
	original := http.DefaultTransport
	defer func() { http.DefaultTransport = original }()
	checks := 0
	response := `{"code":"000000","data":{"userId":"fixture"}}`
	http.DefaultTransport = releaseTestTransport(func(req *http.Request) (*http.Response, error) {
		checks++
		if req.URL.Path != "/bapi/accounts/v1/private/account/get-user-base-info" {
			t.Fatalf("unexpected endpoint %s", req.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	save := callCopyTradeHandler(t, handler.SetBinanceCredentials, http.MethodPost, "/", map[string]string{"p20t": "fixture-cookie-value", "csrftoken": "fixture-csrf-value"})
	if save.Code != 200 || strings.Contains(save.Body.String(), "fixture-cookie-value") || !strings.Contains(save.Body.String(), `"last_status":"valid"`) {
		t.Fatalf("save: %d %s", save.Code, save.Body.String())
	}
	response = `{"code":"100001005","message":"not login"}`
	test := callCopyTradeHandler(t, handler.TestBinanceCredentials, http.MethodPost, "/test", nil)
	if test.Code != 200 || !strings.Contains(test.Body.String(), `"status":"expired"`) {
		t.Fatalf("test: %d %s", test.Code, test.Body.String())
	}
	jobs, err := st.CopyTrade().ClaimBinanceLoginMail(context.Background(), time.Now())
	if err != nil || len(jobs) != 1 || jobs[0].MailKind != store.SourceIncidentMailFrozen {
		t.Fatalf("manual expiry missing alert: %v %v", jobs, err)
	}
	list := callCopyTradeHandler(t, handler.ListBinanceCredentials, http.MethodGet, "/", nil)
	affected := callCopyTradeHandler(t, handler.ListBinanceCredentialsAffectedTraders, http.MethodGet, "/affected", nil)
	if checks != 2 || list.Code != 200 || affected.Code != 200 || !strings.Contains(list.Body.String(), `"last_status":"expired"`) {
		t.Fatalf("page read probes=%d response=%s", checks, list.Body.String())
	}
}
