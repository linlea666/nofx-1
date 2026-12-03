package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestBinanceLoginIncidentLifecycle(t *testing.T) {
	st := newCredsTestStore(t)
	cs := st.BinanceCreds()
	if err := cs.Set("default", "test-cookie", "test-csrf"); err != nil {
		t.Fatal(err)
	}
	c, err := cs.Get("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	observe := func(status string) {
		t.Helper()
		now = now.Add(time.Millisecond)
		if err := cs.ObserveLogin(c.Label, c.Revision, status, "check", "", "", "", now); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(want int) CopyTradeSourceIncident {
		t.Helper()
		got, err := st.CopyTrade().ClaimBinanceLoginMail(context.Background(), now)
		if err != nil || len(got) != want {
			t.Fatalf("claims=%v want=%d err=%v", got, want, err)
		}
		if want == 0 {
			return CopyTradeSourceIncident{}
		}
		return got[0]
	}
	deliver := func(i CopyTradeSourceIncident, status string) {
		t.Helper()
		if err := st.CopyTrade().MarkBinanceLoginMail(context.Background(), i, i.MailKind, status, "", now, SourceIncidentMailPolicy{}); err != nil {
			t.Fatal(err)
		}
	}
	rate, kind, err := st.CopyTrade().RecordSourceIncidentObservation(SourceIncidentObservation{ScopeKey: BinanceRateLimitScope, ScopeKind: SourceIncidentScopeCredential, Failed: true, Cause: "HTTP_429", ObservedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.CopyTrade().MarkSourceIncidentMailDelivery(rate.ID, kind, "sent", "", now); err != nil {
		t.Fatal(err)
	}
	observe(BinanceCredsStatusExpired)
	first := claim(1)
	if first.ID == rate.ID || first.FrozenMailSentCount != 0 || first.MailKind != SourceIncidentMailFrozen {
		t.Fatalf("first=%+v", first)
	}
	observe(BinanceCredsStatusExpired)
	claim(0)
	deliver(first, "failed")
	observe(BinanceCredsStatusExpired)
	claim(0) // A repeated failure must not reset SMTP backoff.
	now = now.Add(time.Minute)
	retry := claim(1)
	deliver(first, "sent") // delayed callback from obsolete claim
	deliver(retry, "sent")
	deliver(retry, "queued") // worker may beat the queued callback
	claim(0)
	now = now.Add(time.Hour)
	reminder := claim(1)
	if reminder.ID != first.ID || reminder.FrozenMailSentCount != 1 {
		t.Fatalf("reminder=%+v", reminder)
	}
	observe(BinanceCredsStatusError)
	view, err := cs.Get("")
	if err != nil || view.LastStatus != BinanceCredsStatusExpired {
		t.Fatalf("transient changed status: %v %v", view.LastStatus, err)
	}
	observe(BinanceCredsStatusValid)
	if current, err := st.CopyTrade().BinanceLoginMailCurrent(context.Background(), reminder); err != nil || current {
		t.Fatalf("obsolete reminder current=%v err=%v", current, err)
	}
	recovery := claim(1)
	if recovery.MailKind != SourceIncidentMailRecovered {
		t.Fatalf("unexpected %v", recovery)
	}
	deliver(recovery, "sent")
	observe(BinanceCredsStatusExpired)
	second := claim(1)
	if second.ID == first.ID || second.FrozenMailSentCount != 0 {
		t.Fatalf("second expiry=%+v", second)
	}
	// Recovery before SMTP must preserve the historical first alert and only
	// schedule recovery once that first attempt actually succeeds.
	observe(BinanceCredsStatusValid)
	claim(0)
	if ok, err := st.CopyTrade().BinanceLoginMailCurrent(context.Background(), second); err != nil || !ok {
		t.Fatalf("short outage lost first notice: %v %v", ok, err)
	}
	deliver(second, "sent")
	if i := claim(1); i.ID != second.ID || i.MailKind != SourceIncidentMailRecovered {
		t.Fatalf("short outage recovery: %+v", i)
	}
}

func TestBinanceLoginRevisionAndAtomicity(t *testing.T) {
	st := newCredsTestStore(t)
	cs := st.BinanceCreds()
	if err := cs.Set("", "cookie", "csrf"); err != nil {
		t.Fatal(err)
	}
	old, _ := cs.Get("")
	now := time.Now()
	observe := func(c *BinanceCredentials, at time.Time) error {
		return cs.ObserveLogin(c.Label, c.Revision, BinanceCredsStatusExpired, "expired", "", "", "", at)
	}
	if _, err := st.DB().Exec("CREATE TRIGGER reject_login BEFORE INSERT ON copy_trade_source_incidents BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	if err := observe(old, now); err == nil {
		t.Fatal("expected transaction failure")
	}
	if c, _ := cs.List(); c[0].LastStatus != BinanceCredsStatusUnknown {
		t.Fatal("credential status committed without incident")
	}
	if _, err := st.DB().Exec("DROP TRIGGER reject_login"); err != nil {
		t.Fatal(err)
	}
	if err := cs.Delete(""); err != nil {
		t.Fatal(err)
	}
	if err := cs.Set("", "cookie", "csrf"); err != nil {
		t.Fatal(err)
	}
	if err := observe(old, now); !errors.Is(err, ErrBinanceObservationSuperseded) {
		t.Fatalf("old revision: %v", err)
	}
	current, _ := cs.Get("")
	if err := cs.ObserveLogin(current.Label, current.Revision, BinanceCredsStatusValid, "", "account", "", "", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := observe(current, now); !errors.Is(err, ErrBinanceObservationSuperseded) {
		t.Fatalf("late failure: %v", err)
	}
	if err := observe(current, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := cs.Delete(""); err != nil {
		t.Fatal(err)
	}
	if jobs, err := st.CopyTrade().ClaimBinanceLoginMail(context.Background(), now.Add(time.Hour)); err != nil || len(jobs) != 0 {
		t.Fatalf("mail after deletion: %v %v", jobs, err)
	}
}

func TestBinanceLoginLegacyAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "login.db")
	st, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.BinanceCreds().Set("", "cookie", "csrf"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	old, _, err := st.CopyTrade().RecordSourceIncidentObservation(SourceIncidentObservation{ScopeKey: legacyBinanceCredentialScope, ScopeKind: SourceIncidentScopeCredential, Cause: SourceHealthAuthFailed, Failed: true, ObservedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.DB().Exec("UPDATE copy_trade_source_incidents SET frozen_mail_status='SENT',frozen_mail_sent_count=127 WHERE id=?", old.ID); err != nil {
		t.Fatal(err)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = New(path)
	if err != nil {
		t.Fatal(err)
	}
	needed, err := st.BinanceCreds().NeedsLoginProbe("default")
	if err != nil || !needed {
		t.Fatalf("legacy probe=%v err=%v", needed, err)
	}
	c, _ := st.BinanceCreds().Get("")
	if err = st.BinanceCreds().ObserveLogin(c.Label, c.Revision, BinanceCredsStatusExpired, "expired", "", "", "", now); err != nil {
		t.Fatal(err)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	jobs, err := st.CopyTrade().ClaimBinanceLoginMail(context.Background(), now)
	if err != nil || len(jobs) != 1 || jobs[0].FrozenMailSentCount != 0 || jobs[0].ID == old.ID {
		t.Fatalf("fresh first claim after restart: %v %v", jobs, err)
	}
	var count int
	if err := st.DB().QueryRow("SELECT frozen_mail_sent_count FROM copy_trade_source_incidents WHERE id=? AND status='CLOSED'", old.ID).Scan(&count); err != nil || count != 127 {
		t.Fatalf("historical count=%d err=%v", count, err)
	}
}
