package copytrade

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// BinanceHTTPError preserves response metadata required by the Smart Money
// source scheduler. Callers must not parse error strings to implement 429
// backoff or source-health classification.
type BinanceHTTPError struct {
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

func (e *BinanceHTTPError) Error() string {
	if e == nil {
		return "binance http error"
	}
	return fmt.Sprintf("binance http %d: %s", e.StatusCode, e.Body)
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}

// binanceWebRequest centralizes the authenticated Binance web request
// contract shared by copy-management and Smart Money providers. It never logs
// credentials or response headers.
func binanceWebRequest(client *http.Client, session binanceWebSession, method, url string, body interface{}) ([]byte, int, error) {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, payload)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("accept", "*/*")
	req.Header.Set("clienttype", "web")
	req.Header.Set("csrftoken", session.csrf)
	req.Header.Set("user-agent", "Mozilla/5.0 (compatible; NOFX/1.0)")
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	req.AddCookie(&http.Cookie{Name: "p20t", Value: session.p20t})

	startedAt := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("binance request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("binance read body failed: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return raw, resp.StatusCode, session.authFailure(startedAt)
	}
	if resp.StatusCode != http.StatusOK {
		return raw, resp.StatusCode, &BinanceHTTPError{
			StatusCode: resp.StatusCode,
			Body:       truncate(string(raw), 200),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		}
	}
	// Binance web also throttles with HTTP 200 and a business code. Surface it
	// as a 429 so the credential gate backs off instead of re-polling a tripped
	// limiter every few seconds.
	code := binanceWebCode(raw)
	if isBinanceAuthError(code) {
		return raw, resp.StatusCode, session.authFailure(startedAt)
	}
	if session.revision != "" && url == BinanceAccountBaseInfoAPI && code == BinanceCodeSuccess {
		var info BinanceAccountBaseInfoResp
		if json.Unmarshal(raw, &info) == nil && strings.TrimSpace(info.Data.UserID) == "" {
			return raw, resp.StatusCode, session.authFailure(startedAt)
		}
	}
	if binanceWebRateLimitCodes[code] {
		return raw, http.StatusTooManyRequests, &BinanceHTTPError{
			StatusCode: http.StatusTooManyRequests,
			Body:       truncate(string(raw), 200),
		}
	}
	return raw, resp.StatusCode, nil
}

// binanceWebRateLimitCodes are business codes Binance web returns with HTTP
// 200 when the caller is throttled, e.g. 90801003 "Too many requests. Please
// use WebSocket for updates."
var binanceWebRateLimitCodes = map[string]bool{"90801003": true}

func binanceWebCode(raw []byte) string {
	var envelope struct {
		Code json.RawMessage `json:"code"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return ""
	}
	return strings.Trim(string(envelope.Code), `"`)
}

// Carries the identity used on the wire, never the cookie or CSRF token.
type sharedBinanceAuthFailure struct {
	label, revision string
	startedAt       time.Time
	reported        bool
}

func (f *sharedBinanceAuthFailure) Error() string { return ErrBinanceCredentialsExpired.Error() }
func (f *sharedBinanceAuthFailure) Unwrap() error { return ErrBinanceCredentialsExpired }
func (s binanceWebSession) authFailure(at time.Time) error {
	if s.revision == "" {
		return ErrBinanceCredentialsExpired
	}
	failure := sharedBinanceAuthFailure{label: s.label, revision: s.revision, startedAt: at, reported: s.onAuthFailure != nil}
	if s.onAuthFailure != nil {
		s.onAuthFailure(failure)
	}
	return &failure
}
