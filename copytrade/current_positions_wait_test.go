package copytrade

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"nofx/store"
)

// waitingCurrentCopyEngine seals a price-waiting one-shot copy of a Hyperliquid
// long (entry 2000, no venue open time, like Binance) while the follower
// price is *price. The engine's price hook and preview read *price.
func waitingCurrentCopyEngine(t *testing.T, price *float64, wait bool) (*Engine, *store.Store, *hlAnchorTestProvider, *Position) {
	t.Helper()
	pos := hlAnchorPosition("ETHUSDT", SideLong, 2, 2000)
	e, s := newTestCopyTradeEngine(t, ProviderHyperliquid)
	e.config.LeaderID = "0xleader"
	e.config.SourceGeneration = 1
	e.config.CopyCatchupWindowSeconds = 60
	if _, err := s.DB().Exec(`INSERT INTO traders(id,user_id,name,ai_model_id,exchange_id,initial_balance,lifecycle_status,lifecycle_generation,is_running,decision_mode) VALUES(?,'u','copy','','account',100,'STOPPED',0,0,'copy_trade')`, e.traderID); err != nil {
		t.Fatal(err)
	}
	on, minPct, hours := true, 0.0, 2.0
	cfg := &store.CopyTradeConfig{TraderID: e.traderID, ProviderType: "hyperliquid", LeaderID: "0xleader", CopyRatio: 1, SourceGeneration: 1,
		CopyCurrentPositionsOnce: &on, CopyCurrentPositionsRequestID: uuid.NewString(),
		CopyCurrentPriceFilterEnabled: &on, CopyCurrentMinAdvantagePct: &minPct,
		CopyCurrentWaitForPrice: &wait, CopyCurrentPriceWaitHours: &hours,
		CopyCurrentPositionsSelection: []store.CurrentPositionCopySelection{{LeaderPosID: pos.PosID}}}
	if err := s.CopyTrade().Create(cfg); err != nil {
		t.Fatal(err)
	}
	start, err := s.Trader().BeginStart("u", e.traderID)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Trader().CompleteCopyGuardStart("u", e.traderID, start.Generation, "account"); err != nil {
		t.Fatal(err)
	}
	provider := &hlAnchorTestProvider{fcPollTestProvider{state: &AccountState{TotalEquity: 1000, Timestamp: time.Now(),
		Positions: map[string]*Position{pos.PosID: pos}}}}
	e.provider = provider
	quote := func(string) (float64, error) { return *price, nil }
	e.currentCopyPreview = func(state *AccountState) ([]store.CurrentPositionCopyTask, error) {
		anchored := anchorCurrentCopyLifecycle(ProviderHyperliquid, state, time.Now().UnixMilli())
		return BuildCurrentPositionPreview(s, e.traderID, "0xleader", 1, anchored, 100, nil, quote, &positionMarginLifecycleExecutor{})
	}
	e.currentCopyPrice = quote
	if err = e.InitIgnoredPositions(); err != nil {
		t.Fatal(err)
	}
	if err = e.syncLeaderState(); err != nil {
		t.Fatal(err)
	}
	return e, s, provider, pos
}

func currentCopyOnlyTask(t *testing.T, s *store.Store, traderID string) (*store.CurrentPositionCopy, store.CurrentPositionCopyTask) {
	t.Helper()
	r, err := s.CopyTrade().CurrentPositionCopy(traderID)
	if err != nil || r == nil || len(r.Tasks) != 1 {
		t.Fatalf("request=%+v err=%v", r, err)
	}
	return r, r.Tasks[0]
}

func mappingStatus(t *testing.T, s *store.Store, traderID, posID string) string {
	t.Helper()
	var status string
	if err := s.DB().QueryRow(`SELECT status FROM copy_trade_position_mappings WHERE trader_id=? AND leader_pos_id=?`, traderID, posID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func TestCurrentCopyWaitsForPriceThenCopiesOnce(t *testing.T) {
	price := 2100.0 // long: 5% worse than the leader's 2000
	e, s, _, pos := waitingCurrentCopyEngine(t, &price, true)
	r, task := currentCopyOnlyTask(t, s, e.traderID)
	if r.Status != "SEALED" || task.Status != store.CurrentCopyTaskWaiting || task.Reason != "PRICE_WAITING" || r.PriceWaitUntil == "" {
		t.Fatalf("unfavourable chosen position must wait: %+v", r)
	}
	if st := mappingStatus(t, s, e.traderID, pos.PosID); st != store.MappingStatusIgnored {
		t.Fatalf("a waiting position holds no authorization, mapping=%s", st)
	}
	if fills := e.detectBinancePositionSnapshotFills(); len(fills) != 0 {
		t.Fatalf("waiting position copied: %+v", fills)
	}
	// Still unfavourable: keeps waiting.
	if err := e.syncLeaderState(); err != nil {
		t.Fatal(err)
	}
	if _, task = currentCopyOnlyTask(t, s, e.traderID); task.Status != store.CurrentCopyTaskWaiting {
		t.Fatalf("task=%+v", task)
	}
	price = 1990 // 0.5% better
	if err := e.syncLeaderState(); err != nil {
		t.Fatal(err)
	}
	r, task = currentCopyOnlyTask(t, s, e.traderID)
	if task.Status != "READY" || task.OpenedMS <= 0 || task.ReferencePrice != 1990 || task.EntryPrice != 2000 {
		t.Fatalf("met price must promote the task: %+v", r)
	}
	if st := mappingStatus(t, s, e.traderID, pos.PosID); st != store.MappingStatusCopyPending {
		t.Fatalf("promoted mapping=%s", st)
	}
	fills := e.detectBinancePositionSnapshotFills()
	if len(fills) != 1 || fills[0].CurrentPositionTaskID != task.ID {
		t.Fatalf("promoted copy not produced: %+v", fills)
	}
	d := copyDecision(t, e, fills[0])
	ti := &TraderIntegration{traderID: e.traderID, store: s, engine: e, executor: &positionMarginLifecycleExecutor{marketPrice: 1990}}
	if err := ti.validateCurrentPositionCopy(d); err != nil {
		t.Fatalf("pre-submit recheck rejected the promoted copy: %v", err)
	}
	ti.executor = &positionMarginLifecycleExecutor{marketPrice: 2010}
	if err := ti.validateCurrentPositionCopy(d); err == nil {
		t.Fatal("price that fell back below the rule must not be submitted")
	}
}

func TestCurrentCopyPriceWaitEnds(t *testing.T) {
	t.Run("expired", func(t *testing.T) {
		price := 2100.0
		e, s, _, pos := waitingCurrentCopyEngine(t, &price, true)
		if _, err := s.DB().Exec(`UPDATE copy_trade_current_position_requests SET price_wait_until=? WHERE trader_id=?`, time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano), e.traderID); err != nil {
			t.Fatal(err)
		}
		price = 1990
		if err := e.syncLeaderState(); err != nil {
			t.Fatal(err)
		}
		r, task := currentCopyOnlyTask(t, s, e.traderID)
		if r.Status != "DONE" || task.Status != "SKIPPED" || task.Reason != "PRICE_WAIT_EXPIRED" {
			t.Fatalf("expired wait must end without a copy: %+v", r)
		}
		task.Reason = ""
		task.OpenedMS = time.Now().UnixMilli()
		if reason, err := s.CopyTrade().CurrentCopyEligibility(e.traderID, "0xleader", task); err != nil || reason != "" {
			t.Fatalf("an expired wait stays selectable next time: %q %v", reason, err)
		}
		if st := mappingStatus(t, s, e.traderID, pos.PosID); st != store.MappingStatusIgnored {
			t.Fatalf("mapping=%s", st)
		}
	})
	t.Run("source closed", func(t *testing.T) {
		price := 2100.0
		e, s, provider, _ := waitingCurrentCopyEngine(t, &price, true)
		provider.state = &AccountState{TotalEquity: 1000, Timestamp: time.Now(), Positions: map[string]*Position{}}
		if err := e.syncLeaderState(); err != nil {
			t.Fatal(err)
		}
		r, task := currentCopyOnlyTask(t, s, e.traderID)
		if r.Status != "DONE" || task.Status != "SKIPPED" || task.Reason != "CURRENT_POSITION_COPY_EXPIRED_OR_CHANGED" {
			t.Fatalf("closed source must end the wait: %+v", r)
		}
	})
	t.Run("trader stopped", func(t *testing.T) {
		price := 2100.0
		e, s, _, _ := waitingCurrentCopyEngine(t, &price, true)
		if _, err := s.Trader().BeginStop("u", e.traderID); err != nil {
			t.Fatal(err)
		}
		r, task := currentCopyOnlyTask(t, s, e.traderID)
		if r.Status != "DONE" || task.Status != "SKIPPED" || task.Reason != "TRADER_STOPPED" {
			t.Fatalf("stop must cancel the wait: %+v", r)
		}
	})
	t.Run("wait off keeps the one-shot skip", func(t *testing.T) {
		price := 2100.0
		e, s, _, _ := waitingCurrentCopyEngine(t, &price, false)
		r, task := currentCopyOnlyTask(t, s, e.traderID)
		if r.Status != "DONE" || task.Status != "SKIPPED" || task.Reason != "PRICE_NOT_FAVORABLE" {
			t.Fatalf("request=%+v", r)
		}
	})
}
