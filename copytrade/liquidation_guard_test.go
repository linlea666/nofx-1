package copytrade

import (
	"testing"

	"nofx/decision"
	"nofx/notifier"
	"nofx/store"
	"nofx/trader"
)

func TestCopyGuardSettlementMissingContractUnitsCannotBypassEvidence(t *testing.T) {
	ti := &TraderIntegration{}
	if err := ti.verifyCopyGuardSettlement(nil, 0, &trader.ClosedPnLRecord{RequiresScopedSettlementProof: true}); err == nil {
		t.Fatal("missing OKX unit conversion was treated as a verified legacy settlement")
	}
}

func TestLiquidationOnlyKeepsManualStopAndUnknownDataNeverExits(t *testing.T) {
	st, c, _ := seedHardeningFill(t)
	policy := store.NewCopyGuardDefaults()
	policy.RiskStopLossEnabled = false
	policy.RiskLiquidationGuardEnabled = true
	policy.RiskProtectionMode = store.RiskProtectionModeATRStructure
	raw, err := store.EncodeCopyGuardPolicySnapshot(policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.DB().Exec(`UPDATE copy_guard_cycles SET policy_snapshot=? WHERE id=?`, raw, c.ID); err != nil {
		t.Fatal(err)
	}
	ex := &positionMarginLifecycleExecutor{}
	ex.setPosition(100, 1, 10, 100, 90)
	ti := controlIntegration(st, ex)
	ti.engine.config.RiskStopLossEnabled = false
	ti.engine.config.RiskLiquidationGuardEnabled = true
	ti.engine.config.FollowExitPolicyVersion = 2
	d := &decision.Decision{IsCopyTrade: true, LeaderPosID: "p", Symbol: "ETHUSDT", Action: "open_long", MarginMode: "cross", Leverage: 10}
	ti.refreshStopLossAfterExecute(d)
	if ex.order == nil || ex.order.TriggerPrice < 90.2 || ex.order.TriggerType != "mark" {
		t.Fatalf("independent guard missing: %+v", ex.order)
	}
	// Manual tight and wide revisions share the same order and persist on restart.
	for _, price := range []float64{95, 93} {
		ex.order.TriggerPrice = price
		ti.refreshStopLossAfterExecute(d)
		if ex.order.TriggerPrice != price {
			t.Fatalf("manual override reverted %+v", ex.order)
		}
	}
	ti = controlIntegration(st, ex)
	ti.refreshStopLossAfterExecute(d)
	if ex.order.TriggerPrice != 93 {
		t.Fatal("manual liquidation-only stop lost at restart")
	}
	ex.positions[0]["liquidationPrice"] = 0.0
	ti.refreshStopLossAfterExecute(d)
	if ex.closeCalls != 0 || ex.order.TriggerPrice != 93 {
		t.Fatal("missing liquidation price changed protection or exited")
	}
	ex.positions[0]["liquidationPrice"] = 96.0
	ti.refreshStopLossAfterExecute(d)
	if ex.order.TriggerPrice <= 96 || ex.order.TriggerPrice >= 100 {
		t.Fatalf("manual override exceeded safety line: %+v", ex.order)
	}
}

func TestExitContractDisablesReentryWithoutChangingFrozenAnchorPolicy(t *testing.T) {
	p := store.NewCopyGuardDefaults()
	p.RiskReentryEnabled = true
	p.RiskReentryDecisionMode = "ai_guarded"
	p.RiskMaxReentries = 2
	raw, err := store.EncodeCopyGuardPolicySnapshot(p)
	if err != nil {
		t.Fatal(err)
	}
	cfg := copyGuardLifecycleConfig(&store.CopyGuardCycle{PolicySnapshot: raw}, &CopyConfig{FollowExitPolicyVersion: 2})
	if cfg.RiskReentryEnabled || cfg.RiskManualReentryEnabled || cfg.RiskMaxReentries != 0 || cfg.RiskReentryDecisionMode != "disabled" {
		t.Fatalf("same-cycle reentry enabled: %+v", cfg)
	}
	if cfg.RiskProtectionMode != p.RiskProtectionMode || cfg.RiskPositionMarginStopPct != p.RiskPositionMarginStopPct {
		t.Fatal("exit contract changed the protection policy")
	}
}

func TestLiquidationPriceNotReportedOnlyForCrossLongs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		side        SideType
		mode        string
		liq, mark   float64
		notReported bool
	}{
		{"cross long without liquidation price", SideLong, "cross", 0, 89, true},
		{"short always has a liquidation price", SideShort, "cross", 0, 89, false},
		{"isolated long has a liquidation price", SideLong, "isolated", 0, 89, false},
		{"reported liquidation price", SideLong, "cross", 50, 89, false},
		{"mark price unavailable", SideLong, "cross", 0, 0, false},
	} {
		if got := liquidationPriceNotReported(tc.side, tc.mode, tc.liq, tc.mark); got != tc.notReported {
			t.Fatalf("%s: got %v", tc.name, got)
		}
	}
}

// Production case: OKX reported liquidation price 0 for a cross long with ample
// equity. The guard logged an error every few seconds and could email a
// "protection missing" escalation. It must stay UNKNOWN, keep re-evaluating,
// and never email; a short with no liquidation price is still missing data.
func TestCrossLongWithoutLiquidationPriceIsQuietAndNeverEmailed(t *testing.T) {
	st, c, _ := seedHardeningFill(t)
	policy := store.NewCopyGuardDefaults()
	policy.RiskStopLossEnabled = false
	policy.RiskLiquidationGuardEnabled = true
	policy.RiskProtectionMode = store.RiskProtectionModeATRStructure
	raw, err := store.EncodeCopyGuardPolicySnapshot(policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.DB().Exec(`UPDATE copy_guard_cycles SET policy_snapshot=? WHERE id=?`, raw, c.ID); err != nil {
		t.Fatal(err)
	}
	ex := &positionMarginLifecycleExecutor{}
	ex.setPosition(100, 1, 10, 100, 0)
	ti := controlIntegration(st, ex)
	ti.engine.config.RiskStopLossEnabled = false
	ti.engine.config.RiskLiquidationGuardEnabled = true
	ti.engine.config.FollowExitPolicyVersion = 2
	d := &decision.Decision{IsCopyTrade: true, LeaderPosID: "p", Symbol: "ETHUSDT", Action: "open_long", MarginMode: "cross", Leverage: 10}
	ti.refreshStopLossAfterExecute(d)
	cycle, err := st.CopyTrade().GetCopyGuardCycle(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ex.closeCalls != 0 || cycle.ProtectionStatus != store.CopyGuardProtectionUnknown || cycle.ProtectionError != errLiquidationPriceNotReported.Error() {
		t.Fatalf("cross long without liquidation price: closes=%d status=%s error=%q", ex.closeCalls, cycle.ProtectionStatus, cycle.ProtectionError)
	}
	alert := notifier.Alert{}
	if ti.attachProtectionIncident(&alert, cycle, "missing_escalation") {
		t.Fatal("a cross long without liquidation price must not be emailed as missing protection")
	}
	// Once the venue reports a liquidation price the guard arms as usual.
	ex.positions[0]["liquidationPrice"] = 90.0
	ti.refreshStopLossAfterExecute(d)
	if ex.order == nil || ex.order.TriggerPrice <= 90 {
		t.Fatalf("guard did not arm after the liquidation price appeared: %+v", ex.order)
	}
}
