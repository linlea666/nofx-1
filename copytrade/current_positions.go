package copytrade

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"nofx/decision"
	"nofx/logger"
	"nofx/store"
	"nofx/trader"
)

func proportionalCopyNotional(sourceNotional, leaderEquity, followerEquity, ratio float64) float64 {
	return ratio * (sourceNotional / leaderEquity) * followerEquity
}

// BuildCurrentPositionPreview is a query-only view of the same source identity,
// proportional sizing and independent-position rules used at entry.
func BuildCurrentPositionPreview(st *store.Store, traderID, leaderID string, ratio float64, state *AccountState, followerEquity float64, positions []map[string]interface{}, price func(string) (float64, error), resolver trader.ExecutionInstrumentResolver) ([]store.CurrentPositionCopyTask, error) {
	if state == nil || state.Positions == nil {
		return nil, fmt.Errorf("完整领航员仓位快照不可用")
	}
	if len(state.Positions) > 0 && (!positiveFinite(state.TotalEquity) || !positiveFinite(followerEquity)) {
		return nil, fmt.Errorf("领航员或跟随账户总权益不可用，复制请求保留待执行")
	}
	out := make([]store.CurrentPositionCopyTask, 0, len(state.Positions))
	keys := make([]string, 0, len(state.Positions))
	for id := range state.Positions {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	seen := map[string]bool{}
	for _, id := range keys {
		p := state.Positions[id]
		if p == nil || p.Size <= 0 {
			continue
		}
		t := store.CurrentPositionCopyTask{LeaderPosID: p.PosID, Symbol: p.Symbol, Side: string(p.Side), MarginMode: p.MarginMode, OpenedMS: p.OpenedMS, Size: p.Size, EntryPrice: p.EntryPrice, Leverage: p.Leverage, Status: "READY"}
		if t.LeaderPosID != "" && seen[t.LeaderPosID] {
			return nil, fmt.Errorf("领航员快照包含重复仓位标识，复制请求保留待执行")
		}
		seen[t.LeaderPosID] = true
		if t.LeaderPosID == "" {
			t.LeaderPosID = "unknown:" + id
			t.Reason = "SOURCE_IDENTITY_UNAVAILABLE"
		}
		if !positiveFinite(t.Size) {
			t.Size = 0
			t.Reason = "SOURCE_IDENTITY_UNAVAILABLE"
		}
		if !positiveFinite(t.EntryPrice) {
			t.EntryPrice = 0
		}
		reason, err := st.CopyTrade().CurrentCopyEligibility(traderID, leaderID, t)
		if err != nil {
			return nil, err
		}
		if t.Reason == "" {
			t.Reason = reason
		}

		if !positiveFinite(p.PositionValue) {
			t.Reason = "SOURCE_VALUE_UNAVAILABLE"
		} else {
			t.Notional = proportionalCopyNotional(p.PositionValue, state.TotalEquity, followerEquity, ratio)
			if !positiveFinite(t.Notional) {
				t.Notional = 0
				t.Reason = "SOURCE_VALUE_UNAVAILABLE"
			}
		}
		if resolver == nil {
			t.Reason = "EXECUTION_INSTRUMENT_UNAVAILABLE"
		} else if instrument, resolveErr := resolver.ResolveExecutionInstrument(p.Symbol); resolveErr != nil || instrument == nil {
			t.Reason = "EXECUTION_INSTRUMENT_UNAVAILABLE"
		}
		if price != nil {
			t.ReferencePrice, err = price(p.Symbol)
		}
		if err != nil || !positiveFinite(t.ReferencePrice) {
			t.ReferencePrice = 0
			t.Reason = "EXECUTION_PRICE_UNAVAILABLE"
		}
		for _, actual := range positions {
			if !strings.EqualFold(getStringField(actual, "symbol"), p.Symbol) || !strings.EqualFold(getStringField(actual, "side"), string(p.Side)) {
				continue
			}
			qty, _ := knownQuantityField(actual, "positionAmt", "quantity", "size")
			if math.Abs(qty) <= 0 {
				continue
			}
			var owned int
			if err = st.DB().QueryRow(`SELECT COUNT(*) FROM copy_trade_position_custody WHERE trader_id=? AND symbol=? AND side=? AND margin_mode=? AND state='MANAGED'`, traderID, p.Symbol, string(p.Side), getStringField(actual, "marginMode", "mgnMode")).Scan(&owned); err != nil {
				return nil, err
			}
			if owned == 0 {
				t.Reason = "INDEPENDENT_SAME_SIDE_POSITION"
			}
		}
		if t.Reason != "" {
			t.Status = "SKIPPED"
		}
		out = append(out, t)
	}
	if err := st.CopyTrade().ValidateCurrentCopyCandidates(traderID, leaderID, out); err != nil {
		return nil, err
	}
	return out, nil
}
func positiveFinite(n float64) bool { return n > 0 && !math.IsNaN(n) && !math.IsInf(n, 0) }

// currentCopyAnchor fingerprints a position sealed for a one-shot copy from a
// source without venue open times. OpenedMS is the seal-time anchor written to
// the task; it identifies the position only while it is unchanged.
type currentCopyAnchor struct {
	OpenedMS   int64
	Side       string
	MarginMode string
	Size       float64
	EntryPrice float64
}

func sameSourceAmount(a, b float64) bool {
	return math.Abs(a-b) <= math.Max(1e-12, math.Abs(b)*1e-8)
}

// anchorCurrentCopyLifecycle returns a copy of state in which every position
// without a venue open time carries anchorMS, so a one-shot copy can name its
// lifecycle. Sources with native open times are returned unchanged.
func anchorCurrentCopyLifecycle(provider ProviderType, state *AccountState, anchorMS int64) *AccountState {
	if state == nil || state.Positions == nil || nativeSourceLifecycle(provider) {
		return state
	}
	anchored := *state
	anchored.Positions = make(map[string]*Position, len(state.Positions))
	for id, p := range state.Positions {
		if p != nil && p.OpenedMS <= 0 {
			copied := *p
			copied.OpenedMS = anchorMS
			p = &copied
		}
		anchored.Positions[id] = p
	}
	return &anchored
}

// currentCopySizingEquity is the leader-side equity a current-position copy
// sizes against, matching live execution: Binance copy management sizes its
// mirrored positions against the follower copy portfolio's margin balance,
// OKX against the sampled leader equity, other sources the snapshot equity.
func currentCopySizingEquity(source LeaderProvider, leaderID string, state *AccountState) (float64, error) {
	if state == nil {
		return 0, fmt.Errorf("完整领航员仓位快照不可用")
	}
	if len(state.Positions) == 0 {
		return state.TotalEquity, nil
	}
	if bp, ok := source.(*BinanceProvider); ok {
		detail, err := binanceCopyAnchorDetail(bp, leaderID)
		if err != nil {
			return 0, fmt.Errorf("Binance 跟单组合权益不可用: %w", err)
		}
		return detail.MarginBalance, nil
	}
	if equity, ok := source.(interface{ GetLeaderEquity(string) (float64, error) }); ok {
		return equity.GetLeaderEquity(leaderID)
	}
	return state.TotalEquity, nil
}

// CurrentCopyPreviewRequest is a read-only preview of the one-shot copy.
type CurrentCopyPreviewRequest struct {
	Provider                 ProviderType
	Source                   LeaderProvider
	TraderID, LeaderID       string
	Ratio                    float64
	State                    *AccountState
	FollowerEquity           float64
	FollowerPositions        []map[string]interface{}
	Price                    func(string) (float64, error)
	Resolver                 trader.ExecutionInstrumentResolver
	PriceFilterEnabled       bool
	MinAdvantagePct          float64
	ManualMaxDisadvantagePct float64
}

// PreviewCurrentPositionCopy applies the sizing equity, identity rules and
// price rule used when the request is sealed. It returns the tasks and the
// leader-side sizing equity. Anchors of sources without venue open times are
// cleared from the result: the operator's selection names the position and
// the seal anchors and re-proves its lifecycle.
func PreviewCurrentPositionCopy(st *store.Store, r CurrentCopyPreviewRequest) ([]store.CurrentPositionCopyTask, float64, error) {
	equity, err := currentCopySizingEquity(r.Source, r.LeaderID, r.State)
	if err != nil {
		return nil, 0, err
	}
	snapshot := *r.State
	snapshot.TotalEquity = equity
	anchorMS := snapshot.Timestamp.UnixMilli()
	if anchorMS <= 0 {
		anchorMS = time.Now().UnixMilli()
	}
	tasks, err := BuildCurrentPositionPreview(st, r.TraderID, r.LeaderID, r.Ratio, anchorCurrentCopyLifecycle(r.Provider, &snapshot, anchorMS), r.FollowerEquity, r.FollowerPositions, r.Price, r.Resolver)
	if err != nil {
		return nil, 0, err
	}
	if tasks, err = ApplyCurrentCopyPriceFilter(st, r.TraderID, r.LeaderID, tasks, r.PriceFilterEnabled, r.MinAdvantagePct, r.ManualMaxDisadvantagePct, nil); err != nil {
		return nil, 0, err
	}
	if !nativeSourceLifecycle(r.Provider) {
		for i := range tasks {
			tasks[i].OpenedMS = 0
		}
	}
	return tasks, equity, nil
}

// currentCopyOpenedMS is the lifecycle identity a one-shot copy re-proves.
// Native sources use the venue's open time. Other sources use the seal-time
// anchor while the position still matches the sealed fingerprint; any change,
// or an anchor lost to a restart, reads as 0 so the authorization ends
// without a fill and the position stays selectable next time.
func (e *Engine) currentCopyOpenedMS(pos *Position) int64 {
	if pos == nil {
		return 0
	}
	if e.config == nil || nativeSourceLifecycle(e.config.ProviderType) {
		return pos.OpenedMS
	}
	e.currentCopyAnchorMu.Lock()
	anchor, ok := e.currentCopyAnchors[pos.PosID]
	e.currentCopyAnchorMu.Unlock()
	if !ok || string(pos.Side) != anchor.Side || pos.MarginMode != anchor.MarginMode ||
		!sameSourceAmount(pos.Size, anchor.Size) || !sameSourceAmount(pos.EntryPrice, anchor.EntryPrice) {
		return 0
	}
	return anchor.OpenedMS
}

// anchorSealedCurrentCopy records the fingerprints of the positions just
// sealed as READY. It replaces any earlier request's anchors.
func (e *Engine) anchorSealedCurrentCopy(state *AccountState, tasks []store.CurrentPositionCopyTask) {
	if e.config == nil || nativeSourceLifecycle(e.config.ProviderType) {
		return
	}
	byID := map[string]*Position{}
	for _, p := range state.Positions {
		if p != nil {
			byID[p.PosID] = p
		}
	}
	anchors := map[string]currentCopyAnchor{}
	for _, t := range tasks {
		p := byID[t.LeaderPosID]
		if t.Reason != "" || p == nil || t.OpenedMS <= 0 {
			continue
		}
		anchors[t.LeaderPosID] = currentCopyAnchor{OpenedMS: t.OpenedMS, Side: string(p.Side), MarginMode: p.MarginMode, Size: p.Size, EntryPrice: p.EntryPrice}
	}
	e.setCurrentCopyAnchors(anchors)
}

// addCurrentCopyAnchor fingerprints one position promoted from waiting,
// keeping the anchors of the request's other tasks.
func (e *Engine) addCurrentCopyAnchor(p *Position, openedMS int64) {
	if e.config == nil || nativeSourceLifecycle(e.config.ProviderType) || p == nil || openedMS <= 0 {
		return
	}
	e.currentCopyAnchorMu.Lock()
	if e.currentCopyAnchors == nil {
		e.currentCopyAnchors = map[string]currentCopyAnchor{}
	}
	e.currentCopyAnchors[p.PosID] = currentCopyAnchor{OpenedMS: openedMS, Side: string(p.Side), MarginMode: p.MarginMode, Size: p.Size, EntryPrice: p.EntryPrice}
	e.currentCopyAnchorMu.Unlock()
}

func (e *Engine) setCurrentCopyAnchors(anchors map[string]currentCopyAnchor) {
	e.currentCopyAnchorMu.Lock()
	e.currentCopyAnchors = anchors
	e.currentCopyAnchorMu.Unlock()
}

// sourceLifecycleMS is the decision's real source open time. The seal-time
// anchor of a current-position copy from a source without venue open times
// is not one and must not be bound as a source lifecycle.
func (e *Engine) sourceLifecycleMS(openedMS int64) int64 {
	if e.config == nil || nativeSourceLifecycle(e.config.ProviderType) {
		return openedMS
	}
	return 0
}

// currentCopyAdvantagePct is how much better (positive) or worse (negative)
// the follower's current price is than the leader's average entry:
// long  = (entry - price) / entry, short = (price - entry) / entry, in percent.
func currentCopyAdvantagePct(side string, entry, price float64) (float64, bool) {
	if !positiveFinite(entry) || !positiveFinite(price) {
		return 0, false
	}
	switch side {
	case string(SideLong):
		return (entry - price) / entry * 100, true
	case string(SideShort):
		return (price - entry) / entry * 100, true
	default:
		return 0, false
	}
}

// ApplyCurrentCopyPriceFilter skips positions whose current price is not at
// least minAdvantagePct better than the leader's entry, then re-applies the
// direction-group rule so a direction is copied completely or not at all.
// Skipped positions stay ignored and remain selectable next time.
//
// A position that misses the minimum but is at most manualMaxDisadvantagePct
// worse may still be copied when the operator picks it explicitly. accepted
// nil is the preview: such rows stay READY and are flagged PriceManualOnly.
// Otherwise only rows in accepted are kept.
func ApplyCurrentCopyPriceFilter(st *store.Store, traderID, leaderID string, tasks []store.CurrentPositionCopyTask, enabled bool, minAdvantagePct, manualMaxDisadvantagePct float64, accepted map[string]bool) ([]store.CurrentPositionCopyTask, error) {
	if !enabled || len(tasks) == 0 {
		return tasks, nil
	}
	for i := range tasks {
		t := &tasks[i]
		if t.Reason != "" {
			continue
		}
		advantage, ok := currentCopyAdvantagePct(t.Side, t.EntryPrice, t.ReferencePrice)
		if !ok {
			t.Reason = "LEADER_ENTRY_PRICE_UNAVAILABLE"
		} else if advantage < minAdvantagePct {
			switch {
			case manualMaxDisadvantagePct <= 0 || advantage < -manualMaxDisadvantagePct:
				t.Reason = "PRICE_NOT_FAVORABLE"
			case accepted == nil:
				t.PriceManualOnly = true
			case !accepted[t.LeaderPosID]:
				t.Reason = "PRICE_NOT_FAVORABLE"
			}
		}
	}
	if err := st.CopyTrade().ValidateCurrentCopyCandidates(traderID, leaderID, tasks); err != nil {
		return nil, err
	}
	return tasks, nil
}

func (e *Engine) prepareCurrentPositionCopy(state *AccountState) error {
	if e.store == nil || !supportsCurrentPositionCopy(e.config.ProviderType) {
		return nil
	}
	request, err := e.store.CopyTrade().ActiveCurrentPositionCopy(e.traderID)
	if err != nil {
		return err
	}
	if request == nil {
		e.setCurrentCopyAnchors(nil)
		return nil
	}
	if request.Status == "SEALED" {
		if err = e.store.CopyTrade().RefreshCurrentPositionCopy(e.traderID); err != nil {
			return err
		}
		request, err = e.store.CopyTrade().ActiveCurrentPositionCopy(e.traderID)
		if err != nil || request == nil {
			return err
		}
	}
	if request.Status == "PENDING" {
		if e.currentCopyPreview == nil {
			return fmt.Errorf("当前仓位复制的查询适配器不可用")
		}
		positions, err := e.currentCopyPreview(state)
		if err != nil {
			return err
		}
		accepted := map[string]bool{}
		if request.SelectionMode == store.CurrentCopySelectionSelected {
			for _, sel := range request.Selection {
				if sel.AcceptUnfavorable {
					accepted[sel.LeaderPosID] = true
				}
			}
		}
		positions, err = ApplyCurrentCopyPriceFilter(e.store, e.traderID, e.config.LeaderID, positions, request.PriceFilterEnabled, request.MinAdvantagePct, request.ManualMaxDisadvantagePct, accepted)
		if err != nil {
			return err
		}
		generation := e.config.SourceGeneration
		if generation <= 0 {
			generation = 1
		}
		// The copy window starts when we observed the source. FollowCoin's
		// snapshot timestamp is the platform's refresh time (minutes old),
		// which would expire every task immediately.
		if err = e.store.CopyTrade().SealCurrentPositionCopy(e.traderID, e.config.LeaderID, generation, positions, time.Now()); err != nil {
			return err
		}
		e.anchorSealedCurrentCopy(state, positions)
		if sealed, _ := e.store.CopyTrade().CurrentPositionCopy(e.traderID); sealed != nil {
			for _, t := range sealed.Tasks {
				if t.Status == store.CurrentCopyTaskWaiting {
					logger.Infof("⏳ [%s] 复制当前仓位：%s %s 价格未达标，等待达标后自动复制（截止 %s）", e.traderID, t.Symbol, t.Side, sealed.PriceWaitUntil)
				}
			}
		}
		return nil
	}
	if request.Status != "SEALED" {
		return nil
	}
	positions := map[string]*Position{}
	for _, p := range state.Positions {
		if p != nil {
			positions[p.PosID] = p
		}
	}
	expired := !request.WindowAnchorAt.IsZero() && currentCopyWindowExpired(request.WindowAnchorAt, e.config.CopyCatchupWindowSeconds)
	for _, task := range request.Tasks {
		p := positions[task.LeaderPosID]
		changed := p == nil || !positiveFinite(p.Size) || e.currentCopyOpenedMS(p) != task.OpenedMS || string(p.Side) != task.Side || p.MarginMode != task.MarginMode
		if task.IntentID > 0 {
			intent, err := e.store.CopyTrade().GetExecutionIntentByID(task.IntentID)
			if err != nil {
				return err
			}
			sizeChanged := p != nil && math.Abs(p.Size-intent.LeaderTargetSize) > math.Max(1e-12, intent.LeaderTargetSize*1e-8)
			if !changed && !sizeChanged && !expired {
				continue
			}
			facts, err := e.store.CopyTrade().InspectLeaderTransition(task.IntentID)
			if err != nil {
				return err
			}
			if facts.Effect != store.SourceEffectUnsubmitted && facts.Effect != store.SourceEffectZeroFill {
				continue
			}
			if !changed && sizeChanged && !expired {
				if err = e.store.CopyTrade().RefreshUnsubmittedCurrentCopyTarget(task.ID, task.IntentID, p.Size); err != nil {
					return err
				}
				continue
			}
			if err = e.store.CopyTrade().FinishLeaderSourceTransition(store.FinishLeaderSourceTransitionRequest{IntentID: task.IntentID, TraderID: e.traderID, LeaderID: e.config.LeaderID, Disposition: store.SourceSupersedeNoFill, Reason: "CURRENT_POSITION_COPY_EXPIRED_OR_CHANGED", Evidence: "complete source snapshot invalidated the unsubmitted one-shot entry"}); err != nil {
				return err
			}
		} else if task.Status == "READY" && (changed || expired) {
			if err = e.store.CopyTrade().SkipCurrentPositionCopyTask(task.ID, "CURRENT_POSITION_COPY_EXPIRED_OR_CHANGED"); err != nil {
				return err
			}
		}
	}
	e.advanceWaitingCurrentCopy(state, request, positions)
	return e.store.CopyTrade().RefreshCurrentPositionCopy(e.traderID)
}

// currentCopyWaitRetryDelay spaces out fresh previews of one waiting task: a
// preview reads the follower account and, for Binance, the copy portfolio.
const currentCopyWaitRetryDelay = 30 * time.Second

// advanceWaitingCurrentCopy watches the WAITING tasks of a sealed request on
// every source sync. A task ends when its position closes or changes or the
// wait runs out; when the follower price meets the request's minimum advantage
// against the leader's current entry, a fresh preview re-proves eligibility and
// sizing and the task is promoted to READY with a new copy window, so the
// ordinary one-shot path (including the pre-submit price recheck) executes it.
// Failures here are logged and never fail the sync: following the leader,
// above all its closes, must not wait on an optional entry.
func (e *Engine) advanceWaitingCurrentCopy(state *AccountState, request *store.CurrentPositionCopy, positions map[string]*Position) {
	now := time.Now()
	deadline, deadlineErr := time.Parse(time.RFC3339Nano, request.PriceWaitUntil)
	var fresh []store.CurrentPositionCopyTask
	for _, task := range request.Tasks {
		if task.Status != store.CurrentCopyTaskWaiting {
			continue
		}
		p := positions[task.LeaderPosID]
		reason := ""
		switch {
		case p == nil || !positiveFinite(p.Size) || string(p.Side) != task.Side || p.MarginMode != task.MarginMode ||
			(nativeSourceLifecycle(e.config.ProviderType) && p.OpenedMS != task.OpenedMS):
			reason = "CURRENT_POSITION_COPY_EXPIRED_OR_CHANGED"
		case deadlineErr != nil || now.After(deadline):
			reason = "PRICE_WAIT_EXPIRED"
		}
		if reason != "" {
			if err := e.store.CopyTrade().SkipCurrentPositionCopyTask(task.ID, reason); err != nil {
				logger.Warnf("⚠️ [%s] 复制当前仓位：结束等待 %s 失败: %v", e.traderID, task.Symbol, err)
			} else {
				logger.Infof("⏹️ [%s] 复制当前仓位：%s %s 结束等待（%s）", e.traderID, task.Symbol, task.Side, reason)
			}
			continue
		}
		if e.currentCopyPrice == nil || e.currentCopyPreview == nil || now.Before(e.currentCopyWaitRetry[task.ID]) {
			continue
		}
		price, err := e.currentCopyPrice(p.Symbol)
		if err != nil {
			continue
		}
		if advantage, ok := currentCopyAdvantagePct(task.Side, p.EntryPrice, price); !ok || advantage < request.MinAdvantagePct {
			continue
		}
		if e.currentCopyWaitRetry == nil {
			e.currentCopyWaitRetry = map[int64]time.Time{}
		}
		e.currentCopyWaitRetry[task.ID] = now.Add(currentCopyWaitRetryDelay)
		if fresh == nil {
			if fresh, err = e.currentCopyPreview(state); err != nil {
				fresh = nil
				logger.Warnf("⚠️ [%s] 复制当前仓位：%s 价格达标但预览失败，稍后重试: %v", e.traderID, task.Symbol, err)
				continue
			}
		}
		var row *store.CurrentPositionCopyTask
		for i := range fresh {
			if fresh[i].LeaderPosID == task.LeaderPosID {
				row = &fresh[i]
			}
		}
		if row == nil {
			continue
		}
		advantage, ok := currentCopyAdvantagePct(row.Side, row.EntryPrice, row.ReferencePrice)
		if !ok || advantage < request.MinAdvantagePct {
			continue
		}
		reason, err = e.store.CopyTrade().PromoteWaitingCurrentPositionCopy(e.traderID, e.config.LeaderID, task.ID, fresh, now)
		switch {
		case err != nil:
			logger.Warnf("⚠️ [%s] 复制当前仓位：%s 授权失败，稍后重试: %v", e.traderID, task.Symbol, err)
		case reason == "":
			e.addCurrentCopyAnchor(p, row.OpenedMS)
			logger.Infof("📈 [%s] 复制当前仓位：%s %s 价格达标（优势 %.3f%% ≥ %.3f%%），自动复制", e.traderID, task.Symbol, task.Side, advantage, request.MinAdvantagePct)
		case reason == "EXECUTION_PRICE_UNAVAILABLE" || reason == "SOURCE_VALUE_UNAVAILABLE" || reason == "NOT_WAITING":
			// Transient, or already handled elsewhere: keep waiting.
		default:
			if err = e.store.CopyTrade().SkipCurrentPositionCopyTask(task.ID, reason); err != nil {
				logger.Warnf("⚠️ [%s] 复制当前仓位：结束等待 %s 失败: %v", e.traderID, task.Symbol, err)
			} else {
				logger.Infof("⏹️ [%s] 复制当前仓位：%s %s 价格达标但不再符合复制条件（%s），结束等待", e.traderID, task.Symbol, task.Side, reason)
			}
		}
	}
}

// currentCopyWindowExpired measures the copy window from the request's last
// progress (seal or latest fill), so a serial batch is not cut off midway.
// An unknown anchor fails closed.
func currentCopyWindowExpired(anchor time.Time, windowSeconds int) bool {
	return anchor.IsZero() || time.Since(anchor) > time.Duration(windowSeconds)*time.Second
}

func (e *Engine) currentPositionCopyFill(pos *Position, m *store.CopyTradePositionMapping) *Fill {
	task, err := e.store.CopyTrade().CurrentPositionCopyTask(e.traderID, m.LeaderPosID)
	if err != nil || task == nil || pos.PosID != m.LeaderPosID || e.currentCopyOpenedMS(pos) != task.OpenedMS || string(pos.Side) != task.Side || pos.MarginMode != task.MarginMode {
		return nil
	}
	fill := e.buildBinanceSnapshotFillForPosition(pos, m.LeaderPosID, ActionOpen, pos.Size, 0, pos.Size, m.SourceRevision)
	fill.CurrentPositionTaskID = task.ID
	fill.ID = fmt.Sprintf("current-position-copy|%d|%d", task.ID, m.SourceRevision)
	return &fill
}

// Revalidation uses the public source query only. It runs inside the ordinary
// execution mutex immediately before the existing preflight/submission path.
func (ti *TraderIntegration) validateCurrentPositionCopy(dec *decision.Decision) error {
	if dec.ExecutionIntentID > 0 && dec.CurrentPositionTaskID == 0 {
		task, err := ti.store.CopyTrade().CurrentPositionTaskForIntent(dec.ExecutionIntentID)
		if err != nil {
			return err
		}
		if task != nil {
			dec.CurrentPositionTaskID = task.ID
			dec.SourceOpenedMS = task.OpenedMS
		}
	}
	if dec.CurrentPositionTaskID == 0 {
		return nil
	}
	task, lookupErr := ti.store.CopyTrade().CurrentPositionCopyTask(ti.traderID, dec.LeaderPosID)
	if lookupErr != nil {
		return leaderCopyPreflightError("SOURCE_DATA_UNAVAILABLE", "current-position authorization query: %v", lookupErr)
	}
	if task == nil || task.ID != dec.CurrentPositionTaskID {
		return leaderCopyPreflightError("SOURCE_SUPERSEDED", "current-position copy authorization changed")
	}
	if currentCopyWindowExpired(task.WindowAnchorAt, ti.engine.config.CopyCatchupWindowSeconds) {
		return leaderCopyPreflightError("SOURCE_SUPERSEDED", "本次复制窗口已结束")
	}
	state, err := ti.engine.currentSourceSnapshot()
	if err != nil {
		return leaderCopyPreflightError("SOURCE_DATA_UNAVAILABLE", "current-position copy source query: %v", err)
	}
	for _, p := range state.Positions {
		if p != nil && p.PosID == dec.LeaderPosID && dec.SourceOpenedMS > 0 && ti.engine.currentCopyOpenedMS(p) == dec.SourceOpenedMS && p.MarginMode == task.MarginMode && strings.EqualFold(string(p.Side), strings.TrimPrefix(dec.Action, "open_")) && math.Abs(p.Size-dec.LeaderPosSize) <= math.Max(1e-12, p.Size*1e-8) {
			return ti.recheckCurrentCopyPrice(dec, task)
		}
	}
	return leaderCopyPreflightError("SOURCE_SUPERSEDED", "领航员仓位已变化，本次复制开仓失效")
}

// recheckCurrentCopyPrice re-applies the request's price rule with a live
// follower price right before submission. A miss ends this authorization
// without a fill; the position stays ignored and can be selected next time.
func (ti *TraderIntegration) recheckCurrentCopyPrice(dec *decision.Decision, task *store.CurrentPositionCopyTask) error {
	if !task.PriceFilterEnabled {
		return nil
	}
	prices, ok := ti.executor.(interface{ GetMarketPrice(string) (float64, error) })
	if !ok {
		return leaderCopyPreflightError("SOURCE_DATA_UNAVAILABLE", "market query unavailable for current-position price rule")
	}
	price, err := prices.GetMarketPrice(dec.Symbol)
	if err != nil {
		return leaderCopyPreflightError("SOURCE_DATA_UNAVAILABLE", "current-position price query: %v", err)
	}
	required := task.MinAdvantagePct
	if task.AcceptUnfavorable && task.ManualMaxDisadvantagePct > 0 && -task.ManualMaxDisadvantagePct < required {
		// The operator accepted this position at a bounded disadvantage.
		required = -task.ManualMaxDisadvantagePct
	}
	advantage, ok := currentCopyAdvantagePct(task.Side, task.EntryPrice, price)
	if !ok || advantage < required {
		return leaderCopyPreflightError("SOURCE_SUPERSEDED", "当前价格不满足价格优势条件（优势 %.3f%% < 要求 %.3f%%），本次复制放弃，下次可重新勾选", advantage, required)
	}
	return nil
}
