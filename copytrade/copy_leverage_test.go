package copytrade

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"nofx/decision"
	"nofx/store"
)

func TestCopyOrderLeverageRule(t *testing.T) {
	leader := &Position{Leverage: 75}
	for _, tc := range []struct {
		name   string
		config *CopyConfig
		leader *Position
		want   int
	}{
		{"unsynced uses fixed", &CopyConfig{CopyFixedLeverage: 20}, leader, 20},
		{"unsynced default", &CopyConfig{}, leader, 10},
		{"synced follows leader", &CopyConfig{SyncLeverage: true, CopyFixedLeverage: 20}, leader, 75},
		{"synced leader unknown falls back to fixed", &CopyConfig{SyncLeverage: true, CopyFixedLeverage: 20}, &Position{}, 20},
		{"synced without leader falls back to fixed", &CopyConfig{SyncLeverage: true, CopyFixedLeverage: 30}, nil, 30},
		{"no config", nil, leader, 10},
	} {
		if got := copyOrderLeverage(tc.config, tc.leader); got != tc.want {
			t.Fatalf("%s: leverage=%d want %d", tc.name, got, tc.want)
		}
	}
}

type capturingCatchupExecutor struct {
	*positionMarginLifecycleExecutor
	executed []*decision.Decision
}

func (e *capturingCatchupExecutor) ExecuteDecision(d *decision.Decision) error {
	e.executed = append(e.executed, d)
	return errors.New("insufficient margin")
}

// Production case: the opening order used one leverage and the follow-up
// catch-up orders used the leader's 75x regardless of the sync setting, which
// re-levered the whole cross position. A catch-up must follow the same rule.
func TestOrdinaryCatchupUsesCopyLeverageRule(t *testing.T) {
	for _, tc := range []struct {
		name string
		sync bool
		want int
	}{
		{"leverage not synced keeps fixed leverage", false, 20},
		{"leverage synced follows leader", true, 75},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.New(filepath.Join(t.TempDir(), "catchup-leverage.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			intent, claimed, err := st.CopyTrade().ReserveExecutionIntent(&store.CopyTradeExecutionIntent{
				TraderID: "trader-1", LeaderPosID: "leader-pos", SourceRevision: 1,
				CanonicalKey: "leader|trader-1|leader-pos|1", SourceFillID: "fill-1",
				Action: "open_long", Symbol: "ETHUSDT", Side: "long",
				MarginMode: "cross", LeaderTargetSize: 4, TargetQuantity: 1,
			})
			if err != nil || !claimed {
				t.Fatalf("reserve intent claimed=%v err=%v", claimed, err)
			}
			if err = st.CopyTrade().SavePositionMapping(&store.CopyTradePositionMapping{
				TraderID: "trader-1", LeaderID: "leader", LeaderPosID: "leader-pos",
				Symbol: "ETHUSDT", Side: "long", MarginMode: "cross",
				Status: store.MappingStatusActive, SourceRevision: 1, LastKnownSize: 4,
				OpenedAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			if _, err = st.DB().Exec(`UPDATE copy_trade_execution_intents SET status='PARTIALLY_FILLED',filled_quantity=0.4 WHERE id=?`, intent.ID); err != nil {
				t.Fatal(err)
			}
			intent, err = st.CopyTrade().GetExecutionIntentByID(intent.ID)
			if err != nil {
				t.Fatal(err)
			}
			ex := &capturingCatchupExecutor{positionMarginLifecycleExecutor: &positionMarginLifecycleExecutor{marketPrice: 100}}
			engine := &Engine{traderID: "trader-1", config: &CopyConfig{
				ProviderType: ProviderOKX, LeaderID: "leader", SyncLeverage: tc.sync, CopyFixedLeverage: 20,
				CopyCatchupWindowSeconds: 60, CopyCatchupMaxAdverseBPS: 20,
			}, leaderState: &AccountState{Positions: map[string]*Position{
				"leader-pos": {PosID: "leader-pos", Symbol: "ETHUSDT", Side: SideLong, Size: 4, EntryPrice: 100, Leverage: 75, MarginMode: "cross"},
			}}}
			ti := &TraderIntegration{traderID: "trader-1", store: st, engine: engine, executor: ex}
			ti.executeOrdinaryCatchup(intent)
			if len(ex.executed) == 0 {
				t.Fatal("catch-up did not reach order submission")
			}
			if got := ex.executed[0].Leverage; got != tc.want {
				t.Fatalf("catch-up leverage=%d want %d", got, tc.want)
			}
		})
	}
}

// Non-positive values mean "default" (10x), like the other copy settings.
func TestCopyFixedLeverageValidation(t *testing.T) {
	for leverage, ok := range map[int]bool{0: true, -1: true, 1: true, 30: true, 50: true, 51: false, 100: false} {
		err := ValidateStoredRiskPolicy(&store.CopyTradeConfig{ProviderType: "okx", CopyFixedLeverage: leverage})
		if (err == nil) != ok {
			t.Fatalf("leverage %d: err=%v want ok=%v", leverage, err, ok)
		}
	}
}
