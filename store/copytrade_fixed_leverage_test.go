package store

import "testing"

func TestCopyFixedLeveragePersistsThroughEveryWritePath(t *testing.T) {
	s := resolutionStore(t)
	createLifecycleTestTrader(t, s, "t", TraderLifecycleStopped, 0)
	cs := s.CopyTrade()
	c := &CopyTradeConfig{TraderID: "t", ProviderType: "okx", LeaderID: "leader", CopyRatio: 1, SourceGeneration: 1, CopyFixedLeverage: 30}
	if err := cs.Create(c); err != nil {
		t.Fatal(err)
	}
	read := func() int {
		t.Helper()
		got, err := cs.GetByTraderID("t")
		if err != nil {
			t.Fatal(err)
		}
		return got.CopyFixedLeverage
	}
	if got := read(); got != 30 {
		t.Fatalf("create: leverage=%d want 30", got)
	}
	c.CopyFixedLeverage = 25
	if err := cs.Update(c); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != 25 {
		t.Fatalf("update: leverage=%d want 25", got)
	}
	c.CopyFixedLeverage = 40
	if err := cs.Upsert(c); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != 40 {
		t.Fatalf("upsert: leverage=%d want 40", got)
	}
	// Rows written before the column existed read as the historical 10x.
	if _, err := s.DB().Exec(`UPDATE copy_trade_configs SET copy_fixed_leverage=NULL WHERE trader_id='t'`); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != DefaultCopyFixedLeverage {
		t.Fatalf("legacy row: leverage=%d want %d", got, DefaultCopyFixedLeverage)
	}
	if d := NewCopyGuardDefaults(); d.CopyFixedLeverage != DefaultCopyFixedLeverage {
		t.Fatalf("new trader default leverage=%d", d.CopyFixedLeverage)
	}
}
