package copytrade

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nofx/copyguardmetrics"
	"nofx/decision"
	"nofx/logger"
	"nofx/market"
	"nofx/notifier"
	"nofx/store"
	"nofx/trader"
)

// DecisionExecutor 决策执行器接口
// 用于避免循环导入，由 trader.AutoTrader 实现
type DecisionExecutor interface {
	ExecuteDecision(dec *decision.Decision) error
	GetAccountInfo() (map[string]interface{}, error)
	GetPositions() ([]map[string]interface{}, error)
}

// StopLossManager 跟单专用的 SL 管理扩展接口（可选实现）
//
// 设计目的：为账户保护止损（v3 风控）提供撤旧/挂新/拿价的能力，
// 同时不污染核心 DecisionExecutor 接口。AutoTrader 自动实现这三个方法。
//
// 调用方通过 type assertion 检测；不实现就降级到「仅依赖 buildDecisionV2 估算的 dec.StopLoss」。
type StopLossManager interface {
	// SetStopLoss 挂一个 algo 条件止损单（多/空均支持）
	SetStopLoss(symbol string, positionSide string, quantity, stopPrice float64) error
	// CancelStopLossOrders 撤销该 symbol 的所有 algo 止损单（不影响止盈单）
	CancelStopLossOrders(symbol string) error
	// GetMarketPrice 获取该 symbol 的实时市价（用于 SL 价格校验等）
	GetMarketPrice(symbol string) (float64, error)
}

type ProtectiveStopManagerV4 interface {
	PlaceProtectiveStop(req trader.ProtectiveStopRequest) (*trader.ProtectiveStopOrder, error)
	AmendProtectiveStop(algoID string, req trader.ProtectiveStopRequest) error
	GetProtectiveStop(algoID, symbol string) (*trader.ProtectiveStopOrder, error)
	GetProtectiveStopByClientID(clientID, symbol string) (*trader.ProtectiveStopOrder, error)
	CancelProtectiveStop(algoID, symbol string) error
}

type ClosedPnLProvider interface {
	GetClosedPnL(start time.Time, limit int) ([]trader.ClosedPnLRecord, error)
}

// ClosedPnLByPositionProvider is optional (OKX only): callers must fall back
// to the time-window GetClosedPnL scan when the executor lacks it.
type ClosedPnLByPositionProvider interface {
	GetClosedPnLByPositionID(symbol, posID string, limit int) ([]trader.ClosedPnLRecord, error)
}

type ClosedPnLBySymbolProvider interface {
	GetClosedPnLBySymbol(symbol string, start time.Time, limit int) ([]trader.ClosedPnLRecord, error)
}
type OrderStatusProvider interface {
	GetOrderStatus(symbol, orderID string) (map[string]interface{}, error)
}
type ClientOrderStatusProvider interface {
	GetOrderStatusByClientID(symbol, clientOrderID string) (map[string]interface{}, error)
}
type ClientOrderCanceler interface {
	CancelOrderByClientID(symbol, clientOrderID string) error
}
type FreshPositionsProvider interface {
	GetPositionsFresh() ([]map[string]interface{}, error)
}
type EmergencyPositionCloser interface {
	ClosePositionMarket(symbol, side string) (string, error)
}

var (
	ErrExecutionReconciliationPending = errors.New("execution order is awaiting exchange reconciliation")
	ErrExecutionTerminalNoFill        = errors.New("execution order reached terminal state without a fill")
	ErrAIReentryAlreadyReserved       = errors.New("AI reentry execution intent already reserved")
	errCopyGuardRiskPreflight         = errors.New("Copy Guard final risk preflight rejected")
)

// ProtectiveStopCapabilityChecker lets Copy Guard probe whether the concrete
// execution exchange (not the AutoTrader wrapper) can place exchange-managed
// protective stops, so startup can reject incapable venues up front.
type ProtectiveStopCapabilityChecker interface {
	SupportsProtectiveStops() bool
}

type CopyGuardCapabilityValidator interface {
	ValidateCopyGuardCapabilities() error
}

var (
	_ DecisionExecutor                      = (*trader.AutoTrader)(nil)
	_ StopLossManager                       = (*trader.AutoTrader)(nil)
	_ ProtectiveStopManagerV4               = (*trader.AutoTrader)(nil)
	_ ClosedPnLProvider                     = (*trader.AutoTrader)(nil)
	_ ClosedPnLByPositionProvider           = (*trader.AutoTrader)(nil)
	_ OrderStatusProvider                   = (*trader.AutoTrader)(nil)
	_ ClientOrderStatusProvider             = (*trader.AutoTrader)(nil)
	_ ClientOrderCanceler                   = (*trader.AutoTrader)(nil)
	_ FreshPositionsProvider                = (*trader.AutoTrader)(nil)
	_ trader.MarkPriceProvider              = (*trader.AutoTrader)(nil)
	_ trader.MarkPriceHistoryProvider       = (*trader.AutoTrader)(nil)
	_ trader.CopyGuardPositionModeValidator = (*trader.AutoTrader)(nil)
	_ ProtectiveStopCapabilityChecker       = (*trader.AutoTrader)(nil)
	_ EmergencyPositionCloser               = (*trader.AutoTrader)(nil)
)

// mappingFailureCircuitThreshold 跟单 active mapping 的连续失败熔断阈值。
//
// 触发条件：同一 leaderPosID 的开/加/平/减仓决策连续失败 N 次（成功时清零）。
// 触发动作：自动 CloseMapping（断开重试链）+ 发送一次熔断告警邮件。
//
// 设计目的：作为防御性兜底，避免 PR-1 的"良性 close 错误关键字"未覆盖到的新错误
// 类型导致死循环；阈值取 5 既能容忍偶发网络/API 抖动，也能在 15s（5×3s）内收敛。
const mappingFailureCircuitThreshold = 5

// TraderIntegration 跟单与交易执行的集成
type TraderIntegration struct {
	lastExitEvidenceRecovery time.Time // execution reconciliation goroutine only
	lastExitEvidenceID       int64
	lastEntryEvidenceID      int64
	traderID                 string
	lifecycleGeneration      int64
	executor                 DecisionExecutor
	engine                   *Engine
	store                    *store.Store
	// policySnapshot is the credential-free canonical policy template loaded
	// from store. New cycles copy this immutable string; runtime CopyConfig is
	// never serialized into lifecycle storage.
	policySnapshot       string
	ctx                  context.Context
	cancel               context.CancelFunc
	running              atomic.Bool
	wg                   sync.WaitGroup
	lastAttemptReconcile map[int64]time.Time
	// executionMu serializes foreground leader transitions with ordinary
	// catch-up orders so an old gap cannot be submitted while a reduce, close,
	// or reversal of the same leader position is already executing.
	executionMu     sync.Mutex
	exitExecutionMu sync.Mutex
	// protectionMu serializes venue-side protective-order maintenance with
	// foreground position transitions. The database also enforces one-way fixed
	// stops, but exchange amend/cancel/place sequences must not overlap inside
	// one process or an older refresh can retire a newer, tighter order.
	protectionMu    sync.Mutex
	protectionWake  chan struct{}
	protectionAsync atomic.Bool
	// riskExitMu is the in-process order boundary for a trusted Copy Guard
	// trigger. Decision execution holds a read lock only while calling the venue;
	// a trigger takes the write lock, installs the gate, then persists it. Thus an
	// order is either already submitted before the trigger or is deterministically
	// blocked after it—there is no check-then-submit race.
	riskExitMu    sync.RWMutex
	riskExitGates map[string]*riskExitGateState
	// protectiveQueryFailures counts consecutive protective-stop lookup
	// failures per cycle so a single API hiccup does not flag the cycle.
	// Only touched from the monitorV4ProtectiveStops goroutine.
	protectiveQueryFailures map[int64]int
	// lastV4Backfill rate-limits the lifecycle backfill sweep for positions
	// followed before Copy Guard v4 was enabled.
	lastV4Backfill         time.Time
	lastCycleSummaryScan   time.Time
	lastOwnershipReconcile time.Time
	// lastProtectionEvent rate-limits repeated identical protection-issue
	// events (poll runs every 3s; a stuck failure used to write thousands of
	// duplicate rows per cycle). Guarded by protectionEventMu because
	// markProtectionIssue runs from both the monitor and executor goroutines.
	// Also guards stopRiskAlerts, which is written from the same two goroutines.
	protectionEventMu   sync.Mutex
	lastProtectionEvent map[string]time.Time
	// stopRiskAlerts remembers, per cycle attempt, that the expected stop loss has
	// already been reported as exceeding the account warning line. See
	// shouldAlertStopRiskThreshold.
	stopRiskAlerts     map[string]*stopRiskAlertState
	residualCloseLast  map[int64]time.Time
	residualCloseTries map[int64]int
	// Overweight correction state (overweight_correction.go); monitor goroutine only.
	lastOverweightCheck time.Time
	overweightStrikes   map[string]int
	// Leader exit watchdog state (leader_exit_watchdog.go); monitor goroutine only.
	lastLeaderExitWatch   time.Time
	leaderExitAbsentSince map[string]time.Time
	// Last decision record of each blocked (custody-pending) intent.
	pendingRecordMu sync.Mutex
	pendingRecordAt map[int64]time.Time
	// protectionRearms counts protective-stop re-arms per cycle inside a rolling
	// window. protection_retries cannot detect an oscillation, because it is reset
	// as soon as the cycle reports healthy again — so a "re-arm succeeds, then
	// immediately fails verification" cycle keeps the counter near zero and the
	// backoff cap is never reached. Only touched from the
	// monitorV4ProtectiveStops goroutine, like protectiveQueryFailures.
	protectionRearms map[int64]*protectionRearmTracker
	// lastPositionMarginSafetyRecheck rate-limits the fresh mark/liquidation/
	// leverage sweep for healthy fixed-stop cycles. Position transitions still
	// revalidate synchronously; this timestamp covers changes that the venue can
	// make without a leader signal (most importantly a moving liquidation line).
	// It is touched only by monitorV4ProtectiveStops.
	lastPositionMarginSafetyRecheck time.Time
	shadowMarkMu                    sync.Mutex
	shadowMarks                     map[int64]*shadowMarkAccumulator
	cycleNumber                     int // 跟单周期计数器
}

type riskExitGateState struct {
	begin     store.CopyGuardRiskExitBegin
	persisted bool
	lastError string
	createdAt time.Time
}

var errCopyGuardRiskExitGate = errors.New("Copy Guard risk exit gate is active")

// errManualStopFollowGate：该仓位已被用户手动停止跟单。
// 覆盖"点击停止时决策已在通道中排队"的竞态窗口：执行前复核映射状态，
// 确保在途的开/加/减/平决策不会作用于用户手动管理中的仓位。
var errManualStopFollowGate = errors.New("position manually detached from copy following")

type protectionRearmTracker struct {
	windowStart time.Time
	count       int
	throttled   bool
}

type shadowMarkAccumulator struct {
	bucketAt         time.Time
	firstObservedAt  time.Time
	lastObservedAt   time.Time
	minimumMark      float64
	maximumMark      float64
	lastMark         float64
	observationCount int
	coveredSeconds   float64
	gapSeconds       float64
}

// NewTraderIntegration 创建交易集成
func NewTraderIntegration(
	traderID string,
	executor DecisionExecutor,
	st *store.Store,
) *TraderIntegration {
	generation := int64(0)
	if st != nil {
		if lifecycle, err := st.Trader().GetLifecycle(traderID); err == nil {
			generation = lifecycle.Generation
		}
	}
	return NewTraderIntegrationWithGeneration(traderID, generation, executor, st)
}

func NewTraderIntegrationWithGeneration(
	traderID string,
	generation int64,
	executor DecisionExecutor,
	st *store.Store,
) *TraderIntegration {
	ctx, cancel := context.WithCancel(context.Background())
	return &TraderIntegration{
		protectionWake:          make(chan struct{}, 1),
		traderID:                traderID,
		lifecycleGeneration:     generation,
		executor:                executor,
		store:                   st,
		ctx:                     ctx,
		cancel:                  cancel,
		lastAttemptReconcile:    make(map[int64]time.Time),
		protectiveQueryFailures: make(map[int64]int),
		lastProtectionEvent:     make(map[string]time.Time),
		stopRiskAlerts:          make(map[string]*stopRiskAlertState),
		residualCloseLast:       make(map[int64]time.Time),
		residualCloseTries:      make(map[int64]int),
		protectionRearms:        make(map[int64]*protectionRearmTracker),
		riskExitGates:           make(map[string]*riskExitGateState),
		shadowMarks:             make(map[int64]*shadowMarkAccumulator),
	}
}

func (ti *TraderIntegration) lifecycleRunning() bool {
	return ti != nil && ti.store != nil &&
		ti.store.Trader().IsGenerationRunning(ti.traderID, ti.lifecycleGeneration)
}

func (ti *TraderIntegration) launch(fn func()) {
	ti.wg.Add(1)
	go func() {
		defer ti.wg.Done()
		fn()
	}()
}

func (ti *TraderIntegration) establishRiskExitGate(in store.CopyGuardRiskExitBegin) error {
	if ti == nil || ti.store == nil || in.CycleID <= 0 || in.LeaderPosID == "" {
		return fmt.Errorf("invalid in-memory Copy Guard risk exit gate")
	}
	in.Metadata = maps.Clone(in.Metadata)
	ti.riskExitMu.Lock()
	if ti.riskExitGates == nil {
		ti.riskExitGates = make(map[string]*riskExitGateState)
	}
	gate := ti.riskExitGates[in.LeaderPosID]
	if gate == nil || gate.begin.CycleID != in.CycleID || gate.begin.AttemptNo != in.AttemptNo {
		gate = &riskExitGateState{begin: in, createdAt: time.Now()}
		ti.riskExitGates[in.LeaderPosID] = gate
	} else {
		// Preserve the first trusted trigger identity while filling in richer
		// exchange evidence supplied by a later reconciliation pass.
		if gate.begin.TriggerPrice <= 0 && in.TriggerPrice > 0 {
			gate.begin.TriggerPrice = in.TriggerPrice
		}
		if gate.begin.Quantity <= 0 && in.Quantity > 0 {
			gate.begin.Quantity = in.Quantity
		}
		if gate.begin.AlgoID == "" && in.AlgoID != "" {
			gate.begin.AlgoID = in.AlgoID
		}
		if orderID := getStringField(in.Metadata, "actual_order_id"); orderID != "" && getStringField(gate.begin.Metadata, "actual_order_id") == "" {
			// The venue may expose the fill order only after the first trigger
			// acknowledgement. Copy-on-write keeps concurrent persistence reads
			// immutable while retaining that identity across restart.
			metadata := make(map[string]interface{}, len(gate.begin.Metadata)+1)
			for key, value := range gate.begin.Metadata {
				metadata[key] = value
			}
			metadata["actual_order_id"] = orderID
			gate.begin.Metadata = metadata
		}
	}
	begin := gate.begin
	// Store event normalization adds audit keys. It must never mutate the
	// shared in-memory gate or the caller's evidence map outside this lock.
	begin.Metadata = maps.Clone(gate.begin.Metadata)
	ti.riskExitMu.Unlock()

	_, err := ti.store.CopyTrade().BeginCopyGuardRiskExit(begin)
	if err == nil {
		err = ti.store.CopyTrade().BlockFollowGroupRiskByCycle(begin.CycleID)
	}
	ti.riskExitMu.Lock()
	if current := ti.riskExitGates[in.LeaderPosID]; current == gate {
		gate.persisted = err == nil
		if err != nil {
			gate.lastError = err.Error()
		} else {
			gate.lastError = ""
		}
	}
	ti.riskExitMu.Unlock()
	return err
}

func (ti *TraderIntegration) retryRiskExitGatePersistence() {
	if ti == nil || ti.store == nil {
		return
	}
	ti.riskExitMu.RLock()
	pending := make([]store.CopyGuardRiskExitBegin, 0)
	for _, gate := range ti.riskExitGates {
		if gate != nil && !gate.persisted {
			pending = append(pending, gate.begin)
		}
	}
	ti.riskExitMu.RUnlock()
	for _, begin := range pending {
		if err := ti.establishRiskExitGate(begin); err != nil {
			logger.Errorf("❌ [%s] Copy Guard 风控退出 gate 持久化重试失败 | cycle=%d posId=%s: %v",
				ti.traderID, begin.CycleID, begin.LeaderPosID, err)
		}
	}
}

func (ti *TraderIntegration) hydrateRiskExitGates() {
	if ti == nil || ti.store == nil {
		return
	}
	cycles, err := ti.store.CopyTrade().ListOpenCopyGuardCycles(ti.traderID)
	if err != nil {
		return
	}
	ti.riskExitMu.Lock()
	defer ti.riskExitMu.Unlock()
	for _, cycle := range cycles {
		if cycle == nil {
			continue
		}
		switch cycle.Status {
		case store.CopyGuardStopPendingFlat, store.CopyGuardStopPartial, store.CopyGuardStopTriggered, store.CopyGuardStoppedWatching:
		default:
			continue
		}
		ti.riskExitGates[cycle.LeaderPosID] = &riskExitGateState{
			begin: store.CopyGuardRiskExitBegin{
				CycleID: cycle.ID, TraderID: ti.traderID, LeaderPosID: cycle.LeaderPosID,
				AttemptNo: cycle.ReentryCount, TriggerSource: "restart_recovery",
			},
			persisted: true, createdAt: time.Now(),
		}
	}
}

func (ti *TraderIntegration) riskExitGateActive(dec *decision.Decision) bool {
	if ti == nil || dec == nil || dec.LeaderPosID == "" {
		return false
	}
	ti.riskExitMu.RLock()
	gate := ti.matchingRiskExitGateLocked(dec)
	if gate != nil && ti.engine != nil && ti.engine.usesFollowGroups() {
		ti.riskExitMu.RUnlock()
		return true
	}
	if gate != nil && isAIReentryDecision(dec) {
		blocked := ti.riskExitGateBlocksReentryLocked(dec, gate)
		ti.riskExitMu.RUnlock()
		return blocked
	}
	ti.riskExitMu.RUnlock()
	if gate == nil {
		return false
	}
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && cycle.ID != gate.begin.CycleID) {
		ti.riskExitMu.Lock()
		if current := ti.riskExitGates[dec.LeaderPosID]; current == gate {
			delete(ti.riskExitGates, dec.LeaderPosID)
		}
		ti.riskExitMu.Unlock()
		return false
	}
	// Database uncertainty is fail-closed once a trusted in-memory gate exists.
	return true
}

// manualStopGateActive 执行前复核：该 posId 的映射是否已被用户手动停止跟单。
// 命中时任何跟随动作（开/加/减/平/重入）都不得执行。
// 查询失败按未命中处理：该门控只是竞态兜底，常态屏蔽在引擎信号匹配层完成。
func (ti *TraderIntegration) manualStopGateActive(dec *decision.Decision) bool {
	if ti == nil || dec == nil || ti.store == nil || dec.LeaderPosID == "" {
		return false
	}
	mapping, err := ti.store.CopyTrade().GetMapping(ti.traderID, dec.LeaderPosID)
	if err != nil || mapping == nil {
		return false
	}
	return mapping.Status == store.MappingStatusManualStopped
}

// riskExitGateBlocksReentryLocked is the single exception to a risk-exit
// gate. A queued reentry may pass only after the original exit is durably
// recorded and that exact lifecycle has explicitly advanced to
// REENTRY_PENDING. In particular, the in-memory-only window after a trusted
// trigger but before a successful database commit remains fail-closed.
//
// The caller holds riskExitMu.RLock so establishRiskExitGate cannot replace or
// downgrade the gate between this check and an exchange submission.
func (ti *TraderIntegration) riskExitGateBlocksReentryLocked(dec *decision.Decision, gate *riskExitGateState) bool {
	if ti == nil || dec == nil || gate == nil || !gate.persisted || ti.store == nil {
		return true
	}
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	return err != nil || cycle.ID != gate.begin.CycleID || cycle.Status != store.CopyGuardReentryPending
}

func (ti *TraderIntegration) clearRiskExitGate(leaderPosID string, cycleID int64) {
	if ti == nil || leaderPosID == "" {
		return
	}
	ti.riskExitMu.Lock()
	if gate := ti.riskExitGates[leaderPosID]; gate != nil && (cycleID <= 0 || gate.begin.CycleID == cycleID) {
		delete(ti.riskExitGates, leaderPosID)
	}
	ti.riskExitMu.Unlock()
}

func (ti *TraderIntegration) executeDecisionUnderRiskExitGate(dec *decision.Decision, executionDecision *decision.Decision) error {
	ti.riskExitMu.RLock()
	if dec != nil {
		if gate := ti.matchingRiskExitGateLocked(dec); gate != nil {
			if !isAIReentryDecision(dec) || ti.riskExitGateBlocksReentryLocked(dec, gate) {
				ti.riskExitMu.RUnlock()
				return errCopyGuardRiskExitGate
			}
		}
	}
	ti.riskExitMu.RUnlock()
	if ti.engine != nil && ti.engine.config != nil && ti.engine.config.FollowExitPolicyVersion >= 2 && isAIReentryDecision(dec) {
		return reasonError("CYCLE_REENTRY_DISABLED", "本轮风险退出后等待领航员下一轮开仓")
	}
	if err := ti.retireOldProtectionBeforeEntry(dec); err != nil {
		return reasonError("OLD_PROTECTION_RETIRING", "%v", err)
	}
	if err := ti.preflightCopyPositionOwnership(dec); err != nil {
		return err
	}
	// Do not hold the gate lock through price/leverage lookups or venue I/O.
	// The durable BeforeExchangeSubmit boundary below is the final check;
	// already-submitted orders are reconciled as in-flight residual exposure.
	return ti.executor.ExecuteDecision(executionDecision)
}

func (ti *TraderIntegration) recordRiskExitSignalIgnored(dec *decision.Decision) {
	if ti == nil || dec == nil || ti.store == nil || dec.LeaderPosID == "" {
		return
	}
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if err != nil {
		return
	}
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
		CycleID: cycle.ID, TraderID: ti.traderID, Type: "RISK_EXIT_SIGNAL_IGNORED",
		Price: dec.EntryPrice, Quantity: dec.FilledQuantity, Notional: dec.PositionSizeUSD,
		Metadata: map[string]interface{}{
			"attempt_no": cycle.ReentryCount, "source_action": dec.Action,
			"copy_trade_action": dec.CopyTradeAction, "execution_intent_id": dec.ExecutionIntentID,
		},
	})
}

// StartCopyTrading 启动跟单
func (ti *TraderIntegration) StartCopyTrading() error {
	if ti.running.Load() {
		return fmt.Errorf("copy trading already running for trader %s", ti.traderID)
	}
	if ti.store == nil {
		return fmt.Errorf("copy trading store is unavailable")
	}
	lifecycle, err := ti.store.Trader().GetLifecycle(ti.traderID)
	if err != nil {
		return fmt.Errorf("load trader lifecycle: %w", err)
	}
	if lifecycle.Generation != ti.lifecycleGeneration ||
		lifecycle.Status != store.TraderLifecycleRunning {
		return fmt.Errorf("trader lifecycle does not permit copy-trading start: status=%s generation=%d", lifecycle.Status, lifecycle.Generation)
	}

	// 从数据库加载跟单配置
	copyConfig, err := ti.store.CopyTrade().GetByTraderID(ti.traderID)
	if err != nil {
		return fmt.Errorf("failed to get copy trade config: %w", err)
	}

	if !copyConfig.Enabled {
		return fmt.Errorf("copy trade is not enabled for trader %s", ti.traderID)
	}
	if copyConfig.RiskPolicyVersion >= 4 {
		ti.policySnapshot, err = ti.store.CopyTrade().EncodeCopyGuardLifecyclePolicySnapshot(copyConfig)
		if err != nil {
			return fmt.Errorf("encode canonical Copy Guard lifecycle policy: %w", err)
		}
	}
	openCycles, err := ti.store.CopyTrade().ListOpenCopyGuardCycles(ti.traderID)
	if err != nil {
		return fmt.Errorf("load active Copy Guard lifecycles: %w", err)
	}
	hasActiveCopyGuardCycles := len(openCycles) > 0
	if SupportsCopyGuard(ProviderType(copyConfig.ProviderType)) &&
		(copyConfig.FollowExitPolicyVersion >= 2 || copyConfig.RiskStopLossEnabled || copyConfig.RiskLiquidationGuardEnabled || hasActiveCopyGuardCycles) {
		owner, ownerErr := ti.store.Trader().GetByID(ti.traderID)
		if ownerErr != nil {
			return fmt.Errorf("load execution account owner: %w", ownerErr)
		}
		if claimErr := ti.store.Trader().ClaimRunningCopyAccount(ti.traderID, ti.lifecycleGeneration, owner.ExchangeID); claimErr != nil {
			return fmt.Errorf("claim copy execution account: %w", claimErr)
		}
	}
	if SupportsCopyGuard(ProviderType(copyConfig.ProviderType)) && copyConfig.FollowExitPolicyVersion >= 2 {
		if err := validateLeaderExitCapabilities(ti.executor); err != nil {
			return fmt.Errorf("leader total-position exit unavailable: %w", err)
		}
	}
	if SupportsCopyGuard(ProviderType(copyConfig.ProviderType)) &&
		((copyConfig.RiskPolicyVersion >= 4 && (copyConfig.RiskStopLossEnabled || copyConfig.RiskLiquidationGuardEnabled)) || hasActiveCopyGuardCycles) {
		if err := validateV4ExecutorCapabilities(ti.executor); err != nil {
			return fmt.Errorf("Copy Guard v4 runtime unavailable: %w", err)
		}
	}

	// 转换为引擎配置
	engineConfig := &CopyConfig{
		ProviderType:             ProviderType(copyConfig.ProviderType),
		LeaderID:                 copyConfig.LeaderID,
		CopyRatio:                copyConfig.CopyRatio,
		SyncLeverage:             copyConfig.SyncLeverage,
		SyncMarginMode:           copyConfig.SyncMarginMode,
		MinTradeWarn:             copyConfig.MinTradeWarn,
		MaxTradeWarn:             copyConfig.MaxTradeWarn,
		CopyCatchupWindowSeconds: copyConfig.CopyCatchupWindowSeconds,
		CopyCatchupMaxAdverseBPS: copyConfig.CopyCatchupMaxAdverseBPS,
		CopyFixedLeverage:        copyConfig.CopyFixedLeverage,
		BinanceP20T:              copyConfig.BinanceP20T,
		BinanceCSRFToken:         copyConfig.BinanceCSRFToken,
		BinanceSourceMode:        BinanceSourceMode(copyConfig.BinanceSourceMode),
		BinanceTopTraderID:       copyConfig.BinanceTopTraderID,
		SourceGeneration:         copyConfig.SourceGeneration,

		// Copy Guard 风控字段透传（v5：两层硬止损 + 可保护性状态机 + 确认式重入）
		RiskStopLossEnabled:            copyConfig.RiskStopLossEnabled,
		RiskLiquidationGuardEnabled:    copyConfig.RiskLiquidationGuardEnabled,
		FollowExitPolicyVersion:        copyConfig.FollowExitPolicyVersion,
		RiskProtectionMode:             copyConfig.RiskProtectionMode,
		RiskPositionMarginStopPct:      copyConfig.RiskPositionMarginStopPct,
		RiskStopMaxAccountLossPct:      copyConfig.RiskStopMaxAccountLossPct,
		RiskAccountPct:                 copyConfig.RiskAccountPct,
		RiskATRMultiplier:              copyConfig.RiskATRMultiplier,
		RiskATRTimeframe:               copyConfig.RiskATRTimeframe,
		RiskLeverageFallback:           copyConfig.RiskLeverageFallback,
		RiskLeverageMaxLoss:            copyConfig.RiskLeverageMaxLoss,
		RiskMarginStopMigrationVersion: copyConfig.RiskMarginStopMigrationVersion,
		RiskReentryEnabled:             copyConfig.RiskReentryEnabled,
		RiskReentryRatio:               copyConfig.RiskReentryRatio,
		RiskReentryDecisionMode:        copyConfig.RiskReentryDecisionMode,
		RiskReentryMinNotional:         copyConfig.RiskReentryMinNotional,
		RiskCycleLossBudgetPct:         copyConfig.RiskCycleLossBudgetPct,
		RiskPortfolioLossBudgetPct:     copyConfig.RiskPortfolioLossBudgetPct,
		RiskRoundTripFeeBPS:            copyConfig.RiskRoundTripFeeBPS,
		RiskAIConfidenceThreshold:      copyConfig.RiskAIConfidenceThreshold,
		RiskAIMinReviewSeconds:         copyConfig.RiskAIMinReviewSeconds,
		RiskAIDailyCallLimit:           copyConfig.RiskAIDailyCallLimit,
		RiskAILifecycleCallLimit:       copyConfig.RiskAILifecycleCallLimit,
		RiskNotificationLevel:          copyConfig.RiskNotificationLevel,

		RiskManualReentryEnabled: copyConfig.RiskManualReentryEnabled,

		RiskPolicyVersion:          copyConfig.RiskPolicyVersion,
		RiskStopMode:               copyConfig.RiskStopMode,
		RiskStopPriority:           copyConfig.RiskStopPriority,
		RiskATRPeriod:              copyConfig.RiskATRPeriod,
		RiskATRCacheMaxAgeMinutes:  copyConfig.RiskATRCacheMaxAgeMinutes,
		RiskATRFallbackPct:         copyConfig.RiskATRFallbackPct,
		RiskTriggerPriceType:       copyConfig.RiskTriggerPriceType,
		RiskSlippageBufferBPS:      copyConfig.RiskSlippageBufferBPS,
		RiskLiquidationBufferATR:   copyConfig.RiskLiquidationBufferATR,
		RiskMaxReentries:           copyConfig.RiskMaxReentries,
		RiskReentryBandATR:         copyConfig.RiskReentryBandATR,
		RiskReentryCooldownSeconds: copyConfig.RiskReentryCooldownSeconds,
		RiskReentryMaxChaseATR:     copyConfig.RiskReentryMaxChaseATR,
		RiskReentryMaxATRExpansion: copyConfig.RiskReentryMaxATRExpansion,
		RiskWatchTimeoutMinutes:    copyConfig.RiskWatchTimeoutMinutes,
		RiskMigrationConfirmed:     copyConfig.RiskMigrationConfirmed,
		RiskAddonBudgetPct:         copyConfig.RiskAddonBudgetPct,

		// v4.1 重入加严 + v5 可保护性/噪音档
		RiskMinStopATRRatio:               copyConfig.RiskMinStopATRRatio,
		RiskMinStopATRRatioExplicit:       copyConfig.RiskMinStopATRRatioExplicit,
		RiskReentryMinRecoveryATR:         copyConfig.RiskReentryMinRecoveryATR,
		RiskReentryMinRecoveryATRExplicit: copyConfig.RiskReentryMinRecoveryATRExplicit,
		RiskReentryCooldownEscalation:     copyConfig.RiskReentryCooldownEscalation,
		RiskReentryRecoveryEscalation:     copyConfig.RiskReentryRecoveryEscalation,
		RiskUnprotectableDisposition:      copyConfig.RiskUnprotectableDisposition,
		RiskUnprotectableAction:           copyConfig.RiskUnprotectableAction,
		RiskReentryNoiseOverride:          copyConfig.RiskReentryNoiseOverride,
	}
	engineConfig.PriceToleranceMajorPct = copyConfig.CopyPriceToleranceMajorPct
	engineConfig.PriceToleranceAltPct = copyConfig.CopyPriceToleranceAltPct
	if copyConfig.CopyTakeProfitMaxWaitSeconds != nil {
		engineConfig.TakeProfitMaxWaitSeconds = *copyConfig.CopyTakeProfitMaxWaitSeconds
	}
	engineConfig.DisableAutoCorrect = copyConfig.CopyAutoCorrectOverweight != nil && !*copyConfig.CopyAutoCorrectOverweight
	engineConfig.FillRiskDefaults() // 兜底默认值（旧库迁移 / 前端未传时）
	if err := ValidateRiskPolicyV4(engineConfig); err != nil {
		return fmt.Errorf("invalid copy guard v4 policy: %w", err)
	}

	// 创建引擎：所有数据源均走快照权威轮询模式。
	// Hyperliquid 不再使用 WebSocket 流式模式（WithStreamingMode 保留供回滚）：
	// 流式路径断线漏推时没有快照差分兜底，且无法追赶 NOFX 停机期间的仓位变化。
	var engineOpts []EngineOption
	engineOpts = append(engineOpts, WithFollowerEquity(ti.getEquityFunc()), WithFollowerPositionsResult(ti.getPositionsResultFunc()))
	if prices, ok := ti.executor.(interface {
		GetMarketPrice(string) (float64, error)
	}); ok {
		engineOpts = append(engineOpts, WithFollowerMarketPrice(prices.GetMarketPrice))
		if resolver, ok := ti.executor.(trader.ExecutionInstrumentResolver); ok {
			engineOpts = append(engineOpts, WithFollowerMinNotional(func(symbol string) (float64, error) {
				inst, err := resolver.ResolveExecutionInstrument(symbol)
				if err != nil || inst == nil {
					return 0, fmt.Errorf("execution instrument unavailable: %v", err)
				}
				price, err := prices.GetMarketPrice(symbol)
				if err != nil || price <= 0 {
					return 0, fmt.Errorf("execution price unavailable: %v", err)
				}
				minimum, err := trader.MinimumExecutableQuantity(inst, price)
				if err != nil {
					return 0, err
				}
				return minimum * price, nil
			}))
		}
	}
	// Binance 启用全局凭证热加载（store.BinanceCreds 实现了 BinanceCredentialsLoader 接口）
	// OKX/HL 路径下 NewProviderWithLoader 不会消费 loader，零影响。
	if engineConfig.ProviderType == ProviderBinance && ti.store != nil {
		engineOpts = append(engineOpts, WithBinanceCredentialsLoader(ti.store.BinanceCreds()))
	}
	if engineConfig.ProviderType == ProviderFollowCoin && ti.store != nil {
		engineOpts = append(engineOpts, WithFollowCoinTokenLoader(ti.store.FollowCoinCreds()))
	}

	engine, err := NewEngine(
		ti.traderID,
		engineConfig,
		ti.getBalanceFunc(),
		ti.getPositionsFunc(),
		engineOpts...,
	)
	if err != nil {
		return fmt.Errorf("failed to create copy trade engine: %w", err)
	}

	// 设置数据库存储（用于仓位映射）
	engine.SetStore(ti.store)
	engine.currentCopyPreview = func(state *AccountState) ([]store.CurrentPositionCopyTask, error) {
		fresh, ok := ti.executor.(trader.FreshPositionProvider)
		if !ok {
			return nil, fmt.Errorf("fresh follower positions unavailable")
		}
		positions, err := fresh.GetPositionsFresh()
		if err != nil {
			return nil, err
		}
		snapshot := *state
		if snapshot.TotalEquity, err = currentCopySizingEquity(engine.provider, engineConfig.LeaderID, state); err != nil {
			return nil, err
		}
		prices, ok := ti.executor.(interface{ GetMarketPrice(string) (float64, error) })
		if !ok {
			return nil, fmt.Errorf("market query unavailable")
		}
		resolver, _ := ti.executor.(trader.ExecutionInstrumentResolver)
		// Sources without venue open times are anchored at seal time; the
		// engine records their fingerprints once the request is sealed.
		anchored := anchorCurrentCopyLifecycle(engineConfig.ProviderType, &snapshot, time.Now().UnixMilli())
		return BuildCurrentPositionPreview(ti.store, ti.traderID, engineConfig.LeaderID, engineConfig.CopyRatio, anchored, ti.getEquityFunc()(), positions, prices.GetMarketPrice, resolver)
	}
	engine.currentCopyPrice = func(symbol string) (float64, error) {
		prices, ok := ti.executor.(interface{ GetMarketPrice(string) (float64, error) })
		if !ok {
			return 0, fmt.Errorf("market query unavailable")
		}
		return prices.GetMarketPrice(symbol)
	}
	ti.engine = engine
	engine.SetCopyGuardRiskExitBegin(ti.establishRiskExitGate)
	engine.SetCopyGuardShadowFinalize(ti.finalizeCopyGuardPositionMarginShadow)
	ti.hydrateRiskExitGates()
	// 未完成意图必须先于任何源基线写入恢复，避免启动初始化推进 mapping
	// 修订号后掩盖一个尚未对账的真实交易所订单。
	ti.recoverExecutionIntents()
	ti.logExecutionReconciliationReport()
	// Before applying the newly migrated position-margin cap, reconcile durable
	// reentry orders and persisted Algo protection against the exchange. This
	// closes the crash window where a protective stop has already flattened the
	// follower but its local lifecycle still looks open. These routines are
	// idempotent and remain in the normal post-start monitor as well.
	if SupportsCopyGuard(engineConfig.ProviderType) && ((engineConfig.RiskPolicyVersion >= 4 && (engineConfig.RiskStopLossEnabled || engineConfig.RiskLiquidationGuardEnabled)) || hasActiveCopyGuardCycles) {
		ti.recoverV4PendingStates()
		ti.pollV4ProtectiveStops()
	}
	migrationPending, migrationErr := ti.reconcileStartupPositionMarginStops()
	if migrationErr != nil {
		migrationPending = true
		logger.Errorf("❌ [%s] 历史仓位止损迁移启动对账失败，冻结风险增加: %v", ti.traderID, migrationErr)
	}
	if migrationPending {
		engine.setRiskIncreaseBlock("历史仓位止损迁移仍在对账；仅开仓和加仓暂停，减仓、平仓、保护与成交对账继续")
	}

	// 🔑 初始化历史仓位：将领航员当前持仓标记为 ignored
	// 这样后续这些仓位的操作都不会跟随，只跟新开仓
	if err := engine.InitIgnoredPositions(); err != nil {
		if engine.isSmartMoneyMode() {
			return fmt.Errorf("Smart Money 首次基线失败，拒绝启动: %w", err)
		}
		if engine.requiresStartupBaseline() {
			return fmt.Errorf("读取领航员当前持仓失败，拒绝启动（否则已有仓位会被当成新开仓跟单）: %w", err)
		}
		logger.Warnf("⚠️ [%s] 初始化历史仓位失败: %v（兼容旧数据源继续启动）", ti.traderID, err)
	}

	// 启动引擎
	if err := engine.Start(ti.ctx); err != nil {
		traderName := ti.traderDisplayName()
		// 异步发送邮件告警（未启用通知器时为 no-op）
		notifier.Notify(notifier.Alert{
			Category:   "copy_trade",
			TraderID:   ti.traderID,
			TraderName: traderName,
			Title:      "跟单引擎启动失败",
			Body: fmt.Sprintf(
				"跟单引擎启动失败 (Copy Trade Engine Start Failed)\n\n"+
					"Trader Name: %s\n"+
					"Trader ID: %s\n"+
					"Provider:  %s\n"+
					"Leader ID: %s\n\n"+
					"错误信息 (Error):\n%s",
				traderName, ti.traderID,
				copyConfig.ProviderType,
				copyConfig.LeaderID,
				err.Error(),
			),
			Fields: map[string]string{
				"TraderName": traderName,
				"Provider":   copyConfig.ProviderType,
				"Leader":     copyConfig.LeaderID,
				"Reason":     err.Error(),
			},
		})
		// Seam D：引擎启动失败（跟随者根本起不来）也进统一日志，便于追踪。
		// 按小时分桶去重，避免重启循环刷屏。
		ti.recordCopyEvent(&store.CopyTradeEvent{
			LeaderID:     copyConfig.LeaderID,
			ProviderType: copyConfig.ProviderType,
			Category:     store.CopyEventCategoryError,
			EventType:    "ENGINE_START_FAILED",
			Severity:     store.CopyEventSeverityError,
			Status:       "failed",
			Summary:      fmt.Sprintf("跟单引擎启动失败: %s", err.Error()),
			Detail:       map[string]interface{}{"error": err.Error()},
			DedupKey:     fmt.Sprintf("err|%s|engine_start|%d", ti.traderID, time.Now().Unix()/3600),
		})
		return fmt.Errorf("failed to start copy trade engine: %w", err)
	}

	// Engine.Start installs the first healthy authoritative leader snapshot.
	// Repair proven legacy ownership gaps before decision consumption begins so
	// the next snapshot can emit the already-missed reduce/close transition.
	ti.reconcileMappingOwnershipGaps(true)

	// Enable durable protection dispatch before decisions can be consumed.
	ti.protectionAsync.Store(SupportsCopyGuard(engineConfig.ProviderType) && (engineConfig.RiskPolicyVersion >= 4 || hasActiveCopyGuardCycles))
	// 启动决策消费协程
	ti.launch(ti.consumeDecisions)
	// 启动风控事件消费协程（v3 风控：SL 触发 / 二次进场告警邮件）
	ti.launch(ti.consumeRiskEvents)
	ti.launch(ti.monitorExecutionIntents)
	// 仓位亏损告警（仅邮件通知）：邮件启用且配置了 NOTIFY_POSITION_LOSS_PCT 时运行。
	if notifier.PositionLossAlertPct() > 0 {
		ti.launch(ti.monitorPositionLossAlerts)
	}
	if migrationPending {
		ti.launch(ti.monitorMigrationMarginStopReconciliation)
	}
	if SupportsCopyGuard(engineConfig.ProviderType) && (engineConfig.RiskPolicyVersion >= 4 || hasActiveCopyGuardCycles) {
		ti.recoverV4PendingStates()
		ti.launch(ti.monitorV4ProtectiveStops)
	}

	ti.running.Store(true)
	if engineConfig.RiskStopLossEnabled {
		// Runtime policy reload and process startup share one repricing barrier.
		// Existing tighter stops remain unchanged; looser stops are tightened to
		// the newly persisted account/trader ceiling.
		ti.repriceActiveProtections()
	}
	logger.Infof("🚀 [%s] 跟单集成已启动 | provider=%s leader=%s",
		ti.traderID, copyConfig.ProviderType, copyConfig.LeaderID)

	return nil
}

func (ti *TraderIntegration) repriceActiveProtections() {
	if ti == nil || ti.store == nil || ti.engine == nil || ti.engine.config == nil ||
		!ti.engine.config.RiskStopLossEnabled {
		return
	}
	mappings, err := ti.store.CopyTrade().ListActiveMappings(ti.traderID)
	if err != nil {
		logger.Errorf("❌ [%s] 读取活动 mapping 以重算保护失败: %v", ti.traderID, err)
		return
	}
	for _, mapping := range mappings {
		action := "open_long"
		if strings.EqualFold(mapping.Side, "short") {
			action = "open_short"
		}
		ti.queueProtectionRefresh(&decision.Decision{
			Symbol: mapping.Symbol, Action: action, IsCopyTrade: true,
			CopyTradeAction: "protection_reprice", LeaderPosID: mapping.LeaderPosID,
			MarginMode: mapping.MarginMode, Reasoning: "Copy Guard policy reload protection reprice",
		})
	}
}

// recoverExecutionIntents reconciles durable mutations before source polling
// resumes. It never places an order: RESERVED intents are released for source
// replay, while submitted intents are adopted only when the exchange proves a
// fill for the persisted client order id.
func (ti *TraderIntegration) recoverExecutionIntents() {
	ti.reconcileExecutionIntents(true)
}

const (
	// The monitor reconciles roughly every three seconds. Align the attempt
	// ceiling with the age ceiling so a short venue outage cannot escalate to
	// manual review after only about one minute.
	executionReconciliationMaxAttempts = 600
	executionReconciliationMaxAge      = 30 * time.Minute
)

func (ti *TraderIntegration) recordExecutionReconciliationFailure(intent *store.CopyTradeExecutionIntent, reasonCode, message string) {
	if intent == nil {
		return
	}
	terminal, err := ti.store.CopyTrade().RecordExecutionReconciliationFailure(
		intent.ID, reasonCode, message, executionReconciliationMaxAttempts, executionReconciliationMaxAge,
	)
	if err != nil {
		logger.Errorf("❌ [%s] 执行意图对账失败状态落库失败 | intent=%d: %v", ti.traderID, intent.ID, err)
		return
	}
	if terminal {
		logger.Errorf("🚨 [%s] 执行意图超过自动对账边界，已转人工复核 | intent=%d posId=%s reason=%s",
			ti.traderID, intent.ID, intent.LeaderPosID, reasonCode)
	}
}

func (ti *TraderIntegration) logExecutionReconciliationReport() {
	if ti.store == nil {
		return
	}
	report, err := ti.store.CopyTrade().GetExecutionReconciliationReport(ti.traderID)
	if err != nil {
		logger.Warnf("⚠️ [%s] 启动执行生命周期对账报告生成失败: %v", ti.traderID, err)
		return
	}
	total := report.UnfinishedIntents + report.ManualReviewIntents + report.OpenCyclesWithoutMapping + report.ActiveMappingsWithoutCycle + report.UnprotectedOpenCycles + report.PendingIntentRisk
	if total == 0 {
		logger.Infof("✅ [%s] 启动执行生命周期对账无异常（只读，未自动补单）", ti.traderID)
		return
	}
	logger.Warnf("⚠️ [%s] 启动执行生命周期对账待处理 | unfinished_intents=%d manual_review_intents=%d open_cycles_without_mapping=%d recoverable_ownership_gaps=%d ambiguous_ownership_gaps=%d active_mappings_without_cycle=%d unprotected_open_cycles=%d pending_intent_risk=%d",
		ti.traderID, report.UnfinishedIntents, report.ManualReviewIntents, report.OpenCyclesWithoutMapping, report.RecoverableOwnershipGaps, report.AmbiguousOwnershipGaps, report.ActiveMappingsWithoutCycle, report.UnprotectedOpenCycles, report.PendingIntentRisk)
}

func (ti *TraderIntegration) reconcileExecutionIntents(startup bool) {
	if ti.store == nil {
		return
	}
	if startup || time.Since(ti.lastExitEvidenceRecovery) >= time.Minute {
		ti.lastExitEvidenceRecovery = time.Now()
		ti.recoverExitOrderEvidence()
		ti.recoverHistoricalEntryEvidence()
	}
	intents, err := ti.store.CopyTrade().ListUnfinishedExecutionIntents(ti.traderID)
	if err != nil {
		logger.Warnf("⚠️ [%s] 读取未完成执行意图失败: %v", ti.traderID, err)
		return
	}
	if startup {
		blockers, blockerErr := ti.store.CopyTrade().ListRecoverableOrdinaryCatchupIntents(ti.traderID)
		if blockerErr != nil {
			logger.Warnf("⚠️ [%s] 读取历史普通补仓 revision 阻塞失败: %v", ti.traderID, blockerErr)
		} else {
			intents = append(intents, blockers...)
		}
	}
	if startup && ti.engine != nil && ti.engine.config != nil &&
		SupportsCopyGuard(ti.engine.config.ProviderType) && usesV4CopyGuardRisk(ti.engine.config) {
		lifecycleGaps, gapErr := ti.store.CopyTrade().ListFilledExecutionIntentsWithLifecycleGap(ti.traderID)
		if gapErr != nil {
			logger.Warnf("⚠️ [%s] 读取成交后保护生命周期缺口失败: %v", ti.traderID, gapErr)
		} else {
			intents = append(intents, lifecycleGaps...)
		}
	}
	provider, supportsLookup := ti.executor.(ClientOrderStatusProvider)
	leaderID := ""
	if ti.engine != nil && ti.engine.config != nil {
		leaderID = ti.engine.config.LeaderID
	}
	for _, intent := range intents {
		if scope, ratio, readErr := ti.store.CopyTrade().LeaderExitRequest(intent.ID); readErr == nil && scope == leaderAccountExitScope {
			dec := &decision.Decision{IsCopyTrade: true, LeaderExitScope: scope, CloseRatio: ratio, ExecutionIntentID: intent.ID, SourceRevision: intent.SourceRevision, LeaderPosID: intent.LeaderPosID, LeaderPosSize: intent.LeaderTargetSize, Symbol: intent.Symbol, Action: intent.Action, CopyTradeAction: "reduce", SourceFillID: intent.SourceFillID, ClientOrderID: intent.ClientOrderID, LeaderReversed: sourceFillMarksLeaderReversal(intent.SourceFillID)}
			if strings.HasPrefix(intent.Action, "close_") {
				dec.CopyTradeAction = "close"
			}
			ti.executionMu.Lock()
			err := ti.executeAccountLeaderExit(dec, !startup)
			ti.executionMu.Unlock()
			if err != nil {
				ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "LEADER_EXIT_PENDING", err.Error())
			}
			continue
		}
		if intent.SourceKind == copyGuardRiskExitSource {
			if err := ti.reconcileRiskExitIntent(intent); err != nil {
				logger.Warnf("[%s] risk exit acknowledgement pending: %v", ti.traderID, err)
			}
			continue
		}
		if intent.SourceKind == store.ExecutionIntentSourceMigrationMarginStop {
			ti.reconcileMigrationMarginStopIntent(intent)
			continue
		}
		if intent.Status == store.ExecutionIntentFailed &&
			intent.SourceKind == "LEADER_TRANSITION" &&
			(intent.Action == "open_long" || intent.Action == "open_short") &&
			strings.HasPrefix(intent.ReasonCode, "CATCHUP_") {
			reasonCode := "CATCHUP_SKIPPED_NO_FILL"
			if intent.FilledQuantity > 0 {
				reasonCode = "CATCHUP_RESIDUAL_SUPERSEDED"
			}
			_, settleErr := ti.store.CopyTrade().SettleOrdinaryCatchupTransition(store.OrdinaryCatchupSettlement{
				IntentID: intent.ID, TraderID: ti.traderID,
				LeaderID: leaderID, ReasonCode: reasonCode,
				Detail: "startup recovery settled historical ordinary catch-up blocker",
			})
			if errors.Is(settleErr, store.ErrOrdinaryCatchupUnsettled) {
				_ = ti.store.CopyTrade().MarkOrdinaryCatchupReconciliationPending(
					intent.ID, ti.traderID, "CATCHUP_RECONCILIATION_PENDING",
					"startup recovery found unresolved exchange side effects")
			}
			if settleErr != nil {
				logger.Warnf("⏳ [%s] 历史普通补仓 revision 尚不能安全结算 | intent=%d: %v",
					ti.traderID, intent.ID, settleErr)
			} else {
				logger.Warnf("🟡 [%s] 已在启动恢复中结算历史普通补仓 revision | intent=%d rev=%d",
					ti.traderID, intent.ID, intent.SourceRevision)
			}
			continue
		}
		if intent.SourceKind == "AI_REENTRY" {
			ti.reconcileAIReentryIntent(intent, provider, supportsLookup, startup)
			continue
		}
		if intent.Status == store.ExecutionIntentPartiallyFilled {
			attempts, attemptsErr := ti.store.CopyTrade().ListExecutionOrderAttempts(intent.ID)
			if attemptsErr != nil {
				ti.recordExecutionReconciliationFailure(intent, "ATTEMPT_READ_FAILED", attemptsErr.Error())
				continue
			}
			if len(attempts) == 0 || (attempts[len(attempts)-1].TerminalAt != nil && !store.ExecutionOrderAttemptNeedsReconciliation(attempts[len(attempts)-1])) {
				if !startup {
					ti.executeOrdinaryCatchup(intent)
				} else {
					logger.Warnf("🟡 [%s] 启动发现普通跟单待补差额 | intent=%d filled=%.8f target=%.8f；启动阶段只对账，不自动下单",
						ti.traderID, intent.ID, intent.FilledQuantity, intent.QuantizedQuantity)
				}
				continue
			}
			if startup {
				logger.Warnf("🟡 [%s] 启动发现普通跟单待补差额 | intent=%d filled=%.8f target=%.8f；启动阶段只对账，不自动下单",
					ti.traderID, intent.ID, intent.FilledQuantity, intent.QuantizedQuantity)
			}
		}
		if !startup && intent.Status != store.ExecutionIntentReconciling &&
			intent.Status != store.ExecutionIntentPartiallyFilled {
			// The foreground consumer owns RESERVED/SUBMITTED intents. Periodic
			// recovery only adopts work explicitly handed to reconciliation,
			// avoiding a double lifecycle commit while the first call is active.
			continue
		}
		if intent.Status == store.ExecutionIntentReconciling && intent.ReasonCode == "SKIPPED_ADD_COMMIT_FAILED" {
			if skipErr := ti.store.CopyTrade().CommitSkippedLeaderTransition(
				intent.ID, ti.traderID, intent.LeaderPosID, intent.SourceRevision,
				intent.LeaderTargetSize, "SKIPPED_ADD_INSUFFICIENT_MARGIN",
			); skipErr != nil {
				ti.recordExecutionReconciliationFailure(intent, "SKIPPED_ADD_COMMIT_FAILED", skipErr.Error())
			} else {
				logger.Warnf("🟡 [%s] 已恢复余额不足加仓的本地跳过提交 | intent=%d posId=%s revision=%d",
					ti.traderID, intent.ID, intent.LeaderPosID, intent.SourceRevision)
			}
			continue
		}
		if intent.SourceKind == "LEADER_TRANSITION" && intent.FilledQuantity > 0 {
			resolved, resolveErr := ti.store.CopyTrade().ResolveAcknowledgedLeaderIntent(intent.ID)
			if resolveErr != nil {
				ti.recordExecutionReconciliationFailure(intent, "SOURCE_FINISH_PENDING", resolveErr.Error())
				continue
			}
			if resolved {
				ti.recoverAcknowledgedProtection(intent)
				continue
			}
		}
		if mapping, mappingErr := ti.store.CopyTrade().GetMappingForReconciliation(ti.traderID, intent.LeaderPosID); mappingErr == nil && mapping != nil && mapping.SourceRevision > intent.SourceRevision {
			ti.recordExecutionReconciliationFailure(intent, "HISTORICAL_FILL_EVIDENCE_PENDING",
				fmt.Sprintf("mapping revision %d advanced beyond intent %d; immutable per-order booking evidence remains incomplete", mapping.SourceRevision, intent.SourceRevision))
			continue
		}
		if intent.Status == store.ExecutionIntentReserved {
			attempts, attemptsErr := ti.store.CopyTrade().ListExecutionOrderAttempts(intent.ID)
			if attemptsErr != nil {
				_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentReconciling, "ATTEMPT_READ_FAILED", attemptsErr.Error(), "", 0, 0, 0)
				continue
			}
			if len(attempts) == 0 {
				// A pre-submit reservation is not proof that the source change is
				// obsolete. Keep it for authoritative snapshot revalidation.
				_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentReconciling, "SOURCE_REVALIDATION_REQUIRED", "reserved before restart; waiting for healthy source snapshot", "", 0, 0, 0)
				continue
			}
			if executionAttemptsProvenPreSubmit(attempts) {
				// PREPARED is local evidence, not an exchange submission. A crash in
				// this narrow window must never turn the client id into uncertain
				// exchange work or block the next authoritative source revision.
				for _, attempt := range attempts {
					if attempt.Status == store.ExecutionOrderAttemptPrepared {
						_ = ti.store.CopyTrade().CompleteExecutionOrderAttempt(intent.ID, attempt.ClientOrderID,
							store.ExecutionOrderAttemptTerminalNoFill, "", "", "restart before exchange submission", 0)
					}
				}
				_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentReconciling,
					"SOURCE_REVALIDATION_REQUIRED", "prepared locally before restart; exchange boundary was never crossed", "", 0, 0, 0)
				continue
			}
		}
		if !supportsLookup {
			ti.recordExecutionReconciliationFailure(intent, "ORDER_LOOKUP_UNAVAILABLE", "execution venue does not support client-order lookup")
			continue
		}
		order, actualClientID, lookupErr := ti.lookupExecutionIntentOrder(provider, intent)
		if lookupErr != nil {
			ti.recordExecutionReconciliationFailure(intent, "ORDER_LOOKUP_FAILED", lookupErr.Error())
			continue
		}
		ti.observeExecutionFillTime(intent.ID, order)
		state := strings.ToUpper(getStringField(order, "status", "state"))
		if intent.ReasonCode == "LEADER_CLOSE_RECONCILIATION_PENDING" &&
			!isTerminalExchangeOrderState(state) {
			canceler, ok := ti.executor.(ClientOrderCanceler)
			if !ok {
				ti.recordExecutionReconciliationFailure(intent, "ORDER_CANCEL_UNAVAILABLE",
					"leader close is waiting for a risk-increasing order but the venue cannot cancel by client id")
				continue
			}
			if cancelErr := canceler.CancelOrderByClientID(intent.Symbol, actualClientID); cancelErr != nil {
				ti.recordExecutionReconciliationFailure(intent, "ORDER_CANCEL_FAILED", cancelErr.Error())
				continue
			}
			// Cancel ACK is provisional. Read back the order and keep the close
			// barrier until the venue reports a terminal state.
			order, actualClientID, lookupErr = ti.lookupExecutionIntentOrder(provider, intent)
			if lookupErr != nil {
				ti.recordExecutionReconciliationFailure(intent, "ORDER_CANCEL_CONFIRMATION_FAILED", lookupErr.Error())
				continue
			}
			state = strings.ToUpper(getStringField(order, "status", "state"))
			if !isTerminalExchangeOrderState(state) {
				_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID,
					store.ExecutionIntentReconciling, "LEADER_CLOSE_RECONCILIATION_PENDING",
					"cancel acknowledged but risk-increasing order is not terminal", "", 0, 0, 0)
				continue
			}
		}
		// Never fall back to the original order quantity here. Several venue
		// responses expose "quantity" as requested size, not executed size;
		// treating it as a fill would strand a confirmed zero-fill cancellation
		// in STOPPING_RECONCILE_REQUIRED forever.
		filled := getFloatField(order, "executedQty", "filled_quantity", "filledQty", "accFillSz")
		orderID := getStringField(order, "orderId", "ordId", "exchange_order_id")
		terminal := isTerminalExchangeOrderState(state)
		if filled <= 0 {
			attemptStatus := store.ExecutionOrderAttemptSubmitted
			nextIntentStatus := store.ExecutionIntentReconciling
			reasonCode := "EXCHANGE_ORDER_PENDING"
			if intent.Status == store.ExecutionIntentPartiallyFilled {
				nextIntentStatus = store.ExecutionIntentPartiallyFilled
			}
			if terminal {
				attemptStatus = store.ExecutionOrderAttemptTerminalNoFill
				if intent.Status != store.ExecutionIntentPartiallyFilled {
					nextIntentStatus = store.ExecutionIntentFailed
					reasonCode = "EXCHANGE_TERMINAL_NO_FILL"
				} else {
					reasonCode = "CATCHUP_PENDING"
				}
			}
			_ = ti.store.CopyTrade().CompleteExecutionOrderAttempt(intent.ID, actualClientID,
				attemptStatus, orderID, state, "", 0)
			_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, nextIntentStatus, reasonCode, state, orderID, 0, 0, 0)
			_ = ti.store.CopyTrade().UpdateExecutionIntentExchangeState(intent.ID, state)
			if terminal && intent.ReasonCode == "LEADER_CLOSE_RECONCILIATION_PENDING" {
				if refreshed, getErr := ti.store.CopyTrade().GetExecutionIntentByID(intent.ID); getErr == nil {
					ti.terminateOrdinaryCatchup(refreshed, "CATCHUP_SUPERSEDED",
						"risk-increasing order canceled and confirmed terminal before leader close")
				}
				continue
			}
			if terminal && nextIntentStatus == store.ExecutionIntentFailed {
				ti.acknowledgeTerminalZeroFill(intent)
			}
			if terminal && nextIntentStatus == store.ExecutionIntentPartiallyFilled && !startup {
				if refreshed, getErr := ti.store.CopyTrade().GetExecutionIntentByID(intent.ID); getErr == nil {
					ti.executeOrdinaryCatchup(refreshed)
				}
			}
			continue
		}
		entry := getFloatField(order, "avgPrice", "fillPx", "price")
		dec := &decision.Decision{Symbol: intent.Symbol, Action: intent.Action, IsCopyTrade: true,
			LeaderPosID: intent.LeaderPosID, LeaderPosSize: intent.LeaderTargetSize, MarginMode: intent.MarginMode,
			LeaderReversed: sourceFillMarksLeaderReversal(intent.SourceFillID),
			SourceFillID:   intent.SourceFillID, SourceRevision: intent.SourceRevision, ExecutionIntentID: intent.ID,
			ClientOrderID: actualClientID, ExchangeOrderID: orderID, EntryPrice: entry, ExchangeOrderState: state, ExchangeFillConfirmed: filled > 0,
			RequestedQuantity: intent.RequestedQuantity, QuantizedQuantity: intent.QuantizedQuantity, FilledQuantity: filled,
			SourceSymbol: intent.Symbol, ExecutionSymbol: intent.Symbol,
			Reasoning: "Copy trading: recovered execution intent after restart"}
		if entry > 0 && filled > 0 {
			dec.PositionSizeUSD = entry * filled
		} else {
			dec.PositionSizeUSD = intent.RequestedNotional
		}
		dec.TargetPositionSizeUSD = targetExecutionNotional(intent, entry)
		ti.adoptVenueMarginMode(dec)
		if commitErr := ti.commitAcknowledgedLeaderExecution(dec); commitErr != nil {
			_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentReconciling, "LOCAL_COMMIT_PENDING", commitErr.Error(), orderID, 0, 0, filled)
			continue
		}
		refreshed, refreshErr := ti.store.CopyTrade().GetExecutionIntentByID(intent.ID)
		if refreshErr != nil {
			ti.recordExecutionReconciliationFailure(intent, "LOCAL_COMMIT_READBACK_FAILED", refreshErr.Error())
			continue
		}
		dec.ExecutionStatus = refreshed.Status
		ti.updatePositionMapping(dec, true)
		ti.queueProtectionRefresh(dec)
		if !terminal {
			logger.Infof("🟡 [%s] 已提交交易所部分成交增量并更新保护 | intent=%d order=%s state=%s filled=%.8f",
				ti.traderID, intent.ID, orderID, state, filled)
			continue
		}
		if refreshed.Status == store.ExecutionIntentPartiallyFilled && !startup {
			ti.executeOrdinaryCatchup(refreshed)
		}
		logger.Warnf("🟡 [%s] 已恢复重启前成交的跟单意图 | intent=%d order=%s %s", ti.traderID, intent.ID, orderID, intent.Symbol)
	}
}

func executionAttemptsProvenPreSubmit(attempts []*store.CopyTradeExecutionOrderAttempt) bool {
	if len(attempts) == 0 {
		return false
	}
	for _, attempt := range attempts {
		if attempt == nil || attempt.SubmittedAt != nil || attempt.ExchangeOrderID != "" || attempt.FilledQuantity > 0 ||
			(attempt.Status != store.ExecutionOrderAttemptPrepared && attempt.Status != store.ExecutionOrderAttemptTerminalNoFill) {
			return false
		}
	}
	return true
}

func (ti *TraderIntegration) executeOrdinaryCatchup(intent *store.CopyTradeExecutionIntent) {
	if intent == nil || ti.engine == nil || ti.engine.config == nil || ti.store == nil {
		return
	}
	ti.executionMu.Lock()
	defer ti.executionMu.Unlock()

	deadline := intent.CreatedAt.Add(time.Duration(ti.engine.config.CopyCatchupWindowSeconds) * time.Second)
	if intent.CatchupDeadlineAt != nil {
		deadline = *intent.CatchupDeadlineAt
	}
	if time.Now().After(deadline) {
		ti.terminateOrdinaryCatchup(intent, "CATCHUP_TIMEOUT", "ordinary proportional catch-up window expired")
		return
	}
	mapping, err := ti.store.CopyTrade().GetMappingForReconciliation(ti.traderID, intent.LeaderPosID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return
	}
	if mapping != nil && mapping.SourceRevision > intent.SourceRevision {
		ti.terminateOrdinaryCatchup(intent, "CATCHUP_SUPERSEDED",
			"leader position changed before catch-up completed")
		return
	}
	leader := ti.engine.buildLeaderPosMap()[intent.LeaderPosID]
	if leader == nil ||
		!strings.EqualFold(string(leader.Side), intent.Side) ||
		math.Abs(leader.Size-intent.LeaderTargetSize) > math.Max(1e-12, math.Abs(intent.LeaderTargetSize)*1e-8) {
		ti.terminateOrdinaryCatchup(intent, "CATCHUP_SUPERSEDED",
			"authoritative leader position changed before catch-up completed")
		return
	}
	targetQty := intent.TargetQuantity
	if targetQty <= 0 {
		targetQty = intent.QuantizedQuantity
	}
	if targetQty <= 0 {
		targetQty = intent.RequestedQuantity
	}
	remainingQty := targetQty - intent.FilledQuantity
	if remainingQty <= math.Max(1e-12, targetQty*1e-8) {
		_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentFilled,
			"CATCHUP_COMPLETE", "", "", 0, 0, intent.FilledQuantity)
		return
	}
	priceProvider, ok := ti.executor.(StopLossManager)
	if !ok {
		return
	}
	price, err := priceProvider.GetMarketPrice(intent.Symbol)
	if err != nil || price <= 0 {
		return
	}
	anchor := intent.CatchupAnchorPrice
	if mapping != nil {
		if anchor <= 0 {
			anchor = mapping.OpenPrice
		}
	}
	if anchor <= 0 && intent.RequestedNotional > 0 && intent.RequestedQuantity > 0 {
		anchor = intent.RequestedNotional / intent.RequestedQuantity
	}
	if anchor <= 0 {
		anchor = leader.EntryPrice
	}
	if anchor <= 0 {
		anchor = price
	}
	maxBPS := ti.engine.config.CopyCatchupMaxAdverseBPS
	isLong, isShort := strings.EqualFold(intent.Side, "long"), strings.EqualFold(intent.Side, "short")
	adverse := anchor > 0 && (isLong || isShort) && !copyPriceWithinTolerance(isLong, price, anchor, maxBPS/100)
	if adverse {
		ti.terminateOrdinaryCatchup(intent, "CATCHUP_PRICE_LIMIT",
			fmt.Sprintf("price %.8f exceeded %.2f bps adverse limit from %.8f", price, maxBPS, anchor))
		return
	}
	attempts, err := ti.store.CopyTrade().ListExecutionOrderAttempts(intent.ID)
	if err != nil {
		return
	}
	side := "long"
	action := "open_long"
	if strings.EqualFold(intent.Side, "short") {
		side, action = "short", "open_short"
	}
	// Same rule as the opening order: a catch-up that ignored SyncLeverage
	// re-levered the whole cross position to the leader's leverage.
	leverage := copyOrderLeverage(ti.engine.config, leader)
	dec := &decision.Decision{
		Symbol: intent.Symbol, Action: action, IsCopyTrade: true, CopyTradeAction: "catchup",
		LeaderPosID: intent.LeaderPosID, LeaderPosSize: intent.LeaderTargetSize,
		SourceRevision: intent.SourceRevision, SourceFillID: intent.SourceFillID,
		ExecutionIntentID: intent.ID, MarginMode: intent.MarginMode, Leverage: leverage,
		PositionSizeUSD: remainingQty * price, TargetPositionSizeUSD: remainingQty * price,
		RequestedQuantity: remainingQty, QuantizedQuantity: remainingQty,
		ClientOrderID: stableClientOrderID(ti.traderID,
			fmt.Sprintf("catchup|%d|%d", intent.ID, len(attempts)+1), action),
		EntryPrice: price,
		Reasoning:  fmt.Sprintf("Copy trading: ordinary proportional catch-up %s", side),
	}
	if mapping != nil {
		dec.SourceSymbol, dec.ExecutionSymbol = mapping.SourceSymbol, mapping.ExecutionSymbol
		dec.ValueCurrency, dec.ExecutionSettleAsset = mapping.SourceQuoteAsset, mapping.ExecutionSettleAsset
	}
	if err = ti.validateCurrentPositionCopy(dec); err != nil {
		if ReasonCodeOf(err) == "SOURCE_SUPERSEDED" {
			ti.terminateOrdinaryCatchup(intent, "CATCHUP_SUPERSEDED", err.Error())
		}
		return
	}
	ti.bindExecutionAttemptRecorder(dec)
	if err = ti.executeDecisionWithRetry(dec); err != nil {
		_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentPartiallyFilled,
			"CATCHUP_WAITING_MARGIN", err.Error(), "", 0, 0, 0)
		return
	}
	if err = ti.confirmExecutionFill(dec); err != nil {
		ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "CATCHUP_RECONCILIATION_PENDING", err.Error())
		return
	}
	if err = ti.commitAcknowledgedLeaderExecution(dec); err != nil {
		ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "LOCAL_COMMIT_PENDING", err.Error())
		return
	}
	ti.updatePositionMapping(dec, true)
	ti.queueProtectionRefresh(dec)
}

func (ti *TraderIntegration) terminateOrdinaryCatchup(intent *store.CopyTradeExecutionIntent, reasonCode, detail string) {
	if intent == nil || ti.store == nil {
		return
	}
	settlementReason := "CATCHUP_SKIPPED_NO_FILL"
	eventStatus := "skipped"
	if intent.FilledQuantity > 0 {
		settlementReason = "CATCHUP_RESIDUAL_SUPERSEDED"
		eventStatus = "completed_partial"
	}
	settlementDetail := detail
	if reasonCode != "" {
		settlementDetail = reasonCode + ": " + detail
	}
	leaderID := ""
	if ti.engine != nil && ti.engine.config != nil {
		leaderID = ti.engine.config.LeaderID
	}
	status, err := ti.store.CopyTrade().SettleOrdinaryCatchupTransition(store.OrdinaryCatchupSettlement{
		IntentID: intent.ID, TraderID: ti.traderID,
		LeaderID: leaderID, ReasonCode: settlementReason, Detail: settlementDetail,
	})
	if errors.Is(err, store.ErrOrdinaryCatchupUnsettled) {
		_ = ti.store.CopyTrade().MarkOrdinaryCatchupReconciliationPending(
			intent.ID, ti.traderID, "CATCHUP_RECONCILIATION_PENDING", settlementDetail)
		logger.Warnf("⏳ [%s] 普通跟单补齐仍有未决交易所副作用，保留对账 | intent=%d reason=%s",
			ti.traderID, intent.ID, reasonCode)
		return
	}
	if err != nil {
		logger.Warnf("⚠️ [%s] 保存普通跟单补齐终态失败 | intent=%d reason=%s: %v",
			ti.traderID, intent.ID, reasonCode, err)
		return
	}
	targetQuantity := intent.TargetQuantity
	if targetQuantity <= 0 {
		targetQuantity = intent.QuantizedQuantity
	}
	if targetQuantity <= 0 {
		targetQuantity = intent.RequestedQuantity
	}
	remaining := math.Max(targetQuantity-intent.FilledQuantity, 0)
	dedup := fmt.Sprintf("%s|%s|%d", strings.ToLower(settlementReason), ti.traderID, intent.ID)
	ti.recordCopyEvent(&store.CopyTradeEvent{
		Category: store.CopyEventCategoryAction, EventType: settlementReason,
		Severity: store.CopyEventSeverityWarn, Symbol: intent.Symbol, Side: intent.Side,
		MarginMode: intent.MarginMode, LeaderPosID: intent.LeaderPosID,
		Status: eventStatus, Quantity: remaining,
		Summary: "普通比例跟单待补差额已终结",
		Detail: map[string]interface{}{
			"intent_id": intent.ID, "target_quantity": targetQuantity,
			"filled_quantity": intent.FilledQuantity, "remaining_quantity": remaining,
			"deadline_at": intent.CatchupDeadlineAt, "anchor_price": intent.CatchupAnchorPrice,
			"reason": detail, "source_reason": reasonCode, "terminal_status": status,
		},
		DedupKey: dedup,
	})
	if ti.engine == nil || ti.engine.config == nil ||
		!store.ShouldSendCopyGuardEmail(ti.engine.config.RiskNotificationLevel, settlementReason) {
		return
	}
	traderName := ti.traderDisplayName()
	notifier.Notify(notifier.Alert{
		Category: "copy_trade", TraderID: ti.traderID, TraderName: traderName,
		Title: fmt.Sprintf("%s | %s 普通跟单补齐未完成", traderName, intent.Symbol),
		Body: fmt.Sprintf("原因: %s\n目标数量: %.8f\n已成交: %.8f\n待补: %.8f\n处理: 不再追价；普通目标、实际成交和保护状态已分别保留。",
			detail, targetQuantity, intent.FilledQuantity, remaining),
		RateKey: dedup, DedupKey: dedup,
	})
}

func mappingStateAcknowledgesIntent(mapping *store.CopyTradePositionMapping, intent *store.CopyTradeExecutionIntent) bool {
	if mapping == nil || intent == nil {
		return false
	}
	switch intent.Action {
	case "open_long":
		return mapping.Status == store.MappingStatusActive && strings.EqualFold(mapping.Side, "long")
	case "open_short":
		return mapping.Status == store.MappingStatusActive && strings.EqualFold(mapping.Side, "short")
	case "reduce_long", "reduce_short":
		return mapping.Status == store.MappingStatusActive
	case "close_long", "close_short":
		return mapping.Status == store.MappingStatusClosed
	default:
		return false
	}
}

func executionIntentHasRemainingGap(intent *store.CopyTradeExecutionIntent) bool {
	if intent == nil || (intent.Action != "open_long" && intent.Action != "open_short") {
		return false
	}
	target := intent.TargetQuantity
	if target <= 0 {
		target = intent.QuantizedQuantity
	}
	if target <= 0 {
		target = intent.RequestedQuantity
	}
	return target > 0 && intent.FilledQuantity+math.Max(1e-12, target*1e-8) < target
}

func targetExecutionNotional(intent *store.CopyTradeExecutionIntent, fillPrice float64) float64 {
	if intent == nil {
		return 0
	}
	target := intent.TargetQuantity
	if target <= 0 {
		target = intent.QuantizedQuantity
	}
	if target <= 0 {
		target = intent.RequestedQuantity
	}
	if target > 0 && fillPrice > 0 {
		return target * fillPrice
	}
	return intent.RequestedNotional
}

func (ti *TraderIntegration) lookupExecutionIntentOrder(provider ClientOrderStatusProvider, intent *store.CopyTradeExecutionIntent) (map[string]interface{}, string, error) {
	attempts, err := ti.store.CopyTrade().ListExecutionOrderAttempts(intent.ID)
	if err != nil {
		return nil, "", err
	}
	clientIDs := make([]string, 0, len(attempts)+1)
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i] != nil && attempts[i].ClientOrderID != "" {
			clientIDs = append(clientIDs, attempts[i].ClientOrderID)
		}
	}
	if intent.ClientOrderID != "" {
		found := false
		for _, id := range clientIDs {
			found = found || id == intent.ClientOrderID
		}
		if !found {
			clientIDs = append(clientIDs, intent.ClientOrderID)
		}
	}
	if len(clientIDs) == 0 {
		return nil, "", fmt.Errorf("execution intent has no durable client order attempt")
	}
	// Attempts are ordered newest first. A newer pending/partial order must
	// never be shadowed by an older terminal fill; otherwise reconciliation can
	// create another catch-up while the latest order is still live.
	order, lookupErr := provider.GetOrderStatusByClientID(intent.Symbol, clientIDs[0])
	return order, clientIDs[0], lookupErr
}

func (ti *TraderIntegration) reconcileAIReentryIntent(intent *store.CopyTradeExecutionIntent, provider ClientOrderStatusProvider, supportsLookup, startup bool) {
	if intent == nil {
		return
	}
	rs := ti.store.ReentryAI()
	if intent.Status == store.ExecutionIntentReserved {
		if startup && ti.canReplayAIEntryLease(intent) {
			// A RESERVED AI intent without a durable order attempt proves that
			// the exchange was never called. Preserve the authoritative ENTER
			// lease and make it explicitly replayable instead of consuming the
			// candidate/risk reservation during restart recovery.
			_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentReconciling, "AI_ENTRY_LEASE_WAITING_PRICE", "AI entry lease recovered before exchange submission", "", 0, 0, 0)
			return
		}
		if startup {
			_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentFailed, "STARTUP_REPLAY_REQUIRED", "AI reentry was reserved but never submitted", "", 0, 0, 0)
			_ = rs.ReleaseCopyGuardRisk(intent.CycleID, intent.AttemptNo)
			if intent.CandidateID > 0 {
				_ = rs.RejectReentryCandidatePreflight(intent.CandidateID, "AI reentry reservation recovered before submission", 5*time.Minute)
			}
		}
		return
	}
	if intent.Status == store.ExecutionIntentReconciling &&
		intent.ReasonCode == "AI_ENTRY_LEASE_WAITING_PRICE" &&
		ti.canReplayAIEntryLease(intent) {
		return
	}
	if !supportsLookup {
		ti.recordExecutionReconciliationFailure(intent, "ORDER_LOOKUP_UNAVAILABLE", "AI reentry requires client-order lookup")
		return
	}
	order, actualClientID, err := ti.lookupExecutionIntentOrder(provider, intent)
	if err != nil {
		ti.recordExecutionReconciliationFailure(intent, "ORDER_LOOKUP_FAILED", err.Error())
		return
	}
	state := strings.ToUpper(getStringField(order, "status", "state"))
	filled := getFloatField(order, "executedQty", "filled_quantity", "quantity")
	orderID := getStringField(order, "orderId", "ordId", "exchange_order_id")
	_ = ti.store.CopyTrade().UpdateExecutionIntentExchangeState(intent.ID, state)
	if filled <= 0 && !isTerminalExchangeOrderState(state) {
		_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentReconciling, "EXCHANGE_ORDER_PENDING", state, orderID, 0, 0, filled)
		return
	}
	if filled <= 0 {
		_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentFailed, "EXCHANGE_TERMINAL_NO_FILL", state, orderID, 0, 0, 0)
		_ = rs.ReleaseCopyGuardRisk(intent.CycleID, intent.AttemptNo)
		if intent.CandidateID > 0 {
			_ = rs.RejectReentryCandidatePreflight(intent.CandidateID, "exchange terminal without fill: "+state, 5*time.Minute)
		}
		return
	}
	entry := getFloatField(order, "avgPrice", "fillPx", "price")
	if entry <= 0 && intent.CandidateID > 0 {
		if candidate, candidateErr := rs.GetReentryCandidate(intent.CandidateID); candidateErr == nil {
			entry = candidate.TriggerPrice
		}
	}
	if entry <= 0 {
		_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentReconciling, "FILL_PRICE_UNAVAILABLE", "filled AI reentry has no average price", orderID, 0, 0, filled)
		return
	}
	dec := &decision.Decision{
		Symbol: intent.Symbol, Action: intent.Action, IsCopyTrade: true, CopyTradeAction: "ai_reentry", LeaderPosID: intent.LeaderPosID,
		LeaderPosSize: intent.LeaderTargetSize, MarginMode: intent.MarginMode, SourceFillID: intent.SourceFillID,
		SourceRevision: intent.SourceRevision, ExecutionIntentID: intent.ID, ClientOrderID: actualClientID,
		ExchangeOrderID: orderID, ExchangeOrderState: state, ExchangeFillConfirmed: true,
		RequestedQuantity: intent.RequestedQuantity, QuantizedQuantity: intent.QuantizedQuantity, FilledQuantity: filled,
		EntryPrice: entry, PositionSizeUSD: entry * filled, Reasoning: "Copy trading: reentry recovered from durable AI execution intent",
	}
	if intent.CandidateID > 0 {
		if candidate, candidateErr := rs.GetReentryCandidate(intent.CandidateID); candidateErr == nil {
			dec.StopLoss = candidate.AIStopPrice
			dec.AIExecutionNotional = intent.RequestedNotional
			if cycle, cycleErr := ti.store.CopyTrade().GetCopyGuardCycle(intent.CycleID); cycleErr == nil {
				cycleConfig := copyGuardLifecycleConfig(cycle, ti.engine.config)
				if attempts, attemptsErr := ti.store.CopyTrade().ListCopyGuardAttempts(cycle.ID); attemptsErr == nil {
					stopped := stoppedAttemptNotional(attempts, intent.AttemptNo-1, cycle.FollowerNotional)
					if cycleConfig != nil {
						dec.AIPlannedNotional = stopped * cycleConfig.RiskReentryRatio * candidate.SizeFactor
						dec.AIConfiguredMinimum = cycleConfig.RiskReentryMinNotional
					}
					if dec.AIExecutionNotional > dec.AIPlannedNotional+math.Max(0.01, dec.AIPlannedNotional*1e-9) {
						dec.AIPromotionReason = "AI_REENTRY_PROMOTED_TO_MINIMUM"
					}
				}
			}
		}
	}
	if err = ti.commitCopyGuardReentryFill(dec); err != nil {
		_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentReconciling, "LOCAL_COMMIT_PENDING", err.Error(), orderID, 0, 0, filled)
		return
	}
	ti.queueProtectionRefresh(dec)
	ti.enforceAIReentryProtection(dec)
}

func validateV4ExecutorCapabilities(executor DecisionExecutor) error {
	checks := []struct {
		name string
		ok   bool
	}{
		{"protective stop management", implements[ProtectiveStopManagerV4](executor)},
		{"fresh positions", implements[FreshPositionsProvider](executor)},
		{"order status", implements[OrderStatusProvider](executor)},
		{"client order status", implements[ClientOrderStatusProvider](executor)},
		{"closed PnL", implements[ClosedPnLProvider](executor)},
		{"live position-mode verification", implements[trader.CopyGuardPositionModeValidator](executor)},
	}
	for _, check := range checks {
		if !check.ok {
			return fmt.Errorf("executor does not support %s", check.name)
		}
	}
	// The interface checks above always pass for *trader.AutoTrader (its
	// protective-stop methods exist at compile time and error only at runtime
	// when the wrapped exchange lacks support). This runtime probe inspects the
	// concrete exchange so a supported data source (e.g. Binance leader) paired
	// with an execution venue that cannot place exchange-managed protective
	// stops fails loudly at start instead of degrading into a retry loop that
	// would eventually force-close positions as unprotectable.
	if checker, ok := executor.(ProtectiveStopCapabilityChecker); ok && !checker.SupportsProtectiveStops() {
		return fmt.Errorf("execution exchange does not support exchange-managed protective stops")
	}
	if validator, ok := executor.(CopyGuardCapabilityValidator); ok {
		if err := validator.ValidateCopyGuardCapabilities(); err != nil {
			return err
		}
	}
	validator := executor.(trader.CopyGuardPositionModeValidator)
	if err := validator.ValidateCopyGuardPositionMode(); err != nil {
		return fmt.Errorf("unsafe Copy Guard account position mode: %w", err)
	}
	return nil
}

func validateLeaderExitCapabilities(executor DecisionExecutor) error {
	if !implements[trader.ScopedPositionCloser](executor) || !implements[FreshPositionsProvider](executor) ||
		!implements[ClientOrderStatusProvider](executor) || !implements[trader.ExecutionInstrumentResolver](executor) {
		return fmt.Errorf("executor requires scoped closes, fresh positions, order lookup and quantity precision")
	}
	if validator, ok := executor.(interface{ ValidateLeaderExitCapabilities() error }); ok {
		return validator.ValidateLeaderExitCapabilities()
	}
	return nil
}

func implements[T any](value interface{}) bool {
	_, ok := value.(T)
	return ok
}

func (ti *TraderIntegration) monitorV4ProtectiveStops() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ti.ctx.Done():
			return
		case <-ti.protectionWake:
		case <-ticker.C:
		}
		ti.drainProtectionRefreshes()
		ti.retryCompletedLeaderExitProtections()
		ti.retryAcknowledgedCloseProtections()
		ti.retryRiskExitGatePersistence()
		ti.retryPendingAIEntryLeases()
		persisted, configErr := ti.store.CopyTrade().GetByTraderID(ti.traderID)
		if configErr != nil {
			// Active lifecycle protection is snapshot-owned and must continue
			// even if the mutable trader template is temporarily unavailable.
			logger.Errorf("❌ [%s] Copy Guard 配置读取失败；仅暂停新周期回填，现有周期继续巡检: %v", ti.traderID, configErr)
		} else if persisted.RiskStopLossEnabled || persisted.RiskLiquidationGuardEnabled {
			ti.backfillV4Cycles()
		}
		ti.pollV4ProtectiveStops()
		ti.recheckPositionMarginSafety()
		ti.reconcilePositionMarginStopPendingExits()
		ti.observePositionMarginStopShadows()
		_ = ti.store.CopyTrade().ResolveInactiveProtectionIncidents(ti.traderID, time.Now())
		ti.retryDegradedV4Protections()
		ti.recoverV4PendingStates()
		ti.reconcileStoppedV4Attempts()
		ti.reconcilePendingV4Accounting()
		ti.notifyReconciledCycleSummaries()
	}
}

const positionMarginSafetyRecheckInterval = 15 * time.Second

// recheckPositionMarginSafety refreshes the venue facts that can invalidate a
// healthy fixed stop without any leader position event. It deliberately shares
// the normal protection planner: the immutable anchor, durable one-way clamp,
// safe replacement and crossed-stop exit all keep one implementation. A single
// fresh account snapshot is reused for every due cycle to avoid multiplying
// exchange traffic by the number of open positions.
func (ti *TraderIntegration) recheckPositionMarginSafety() {
	if ti == nil || ti.store == nil || ti.engine == nil || ti.engine.config == nil {
		return
	}
	now := time.Now()
	if !ti.lastPositionMarginSafetyRecheck.IsZero() && now.Sub(ti.lastPositionMarginSafetyRecheck) < positionMarginSafetyRecheckInterval {
		return
	}
	ti.lastPositionMarginSafetyRecheck = now

	cycles, err := ti.store.CopyTrade().ListOpenCopyGuardCycles(ti.traderID)
	if err != nil {
		return
	}
	fixedCycles := make([]*store.CopyGuardCycle, 0, len(cycles))
	for _, cycle := range cycles {
		if cycle == nil || (cycle.Status != store.CopyGuardFollowing && cycle.Status != store.CopyGuardFollowingReentry) {
			continue
		}
		mode, _ := copyGuardProtectionSettings(cycle, ti.engine.config)
		if mode == store.RiskProtectionModePositionMarginPct || copyGuardLifecycleConfig(cycle, ti.engine.config).RiskLiquidationGuardEnabled {
			fixedCycles = append(fixedCycles, cycle)
		}
	}
	if len(fixedCycles) == 0 {
		return
	}

	ti.protectionMu.Lock()
	defer ti.protectionMu.Unlock()
	positions, positionsErr := ti.getFreshPositions()
	if positionsErr != nil {
		for _, cycle := range fixedCycles {
			ti.recordPositionMarginMarkUnavailable(cycle, cycle.Symbol, "periodic_safety_snapshot", positionsErr)
		}
		return
	}
	for _, cycle := range fixedCycles {
		action := "open_long"
		if strings.EqualFold(cycle.Side, "short") {
			action = "open_short"
		}
		ti.refreshStopLossAfterExecuteLocked(&decision.Decision{
			Symbol: cycle.Symbol, Action: action, IsCopyTrade: true,
			CopyTradeAction: "protection_safety_recheck", LeaderPosID: cycle.LeaderPosID,
			MarginMode: cycle.MarginMode, EntryPrice: cycle.FollowerEntryPrice,
			Reasoning: "Copy Guard fixed-stop periodic safety recheck",
		}, positions, nil)
	}
}

func (ti *TraderIntegration) retryPendingAIEntryLeases() {
	candidates, err := ti.store.ReentryAI().ListPendingEntryLeases(ti.traderID, 20)
	if err != nil {
		logger.Warnf("⚠️ [%s] 读取 AI ENTER 条件租约失败: %v", ti.traderID, err)
		return
	}
	now := time.Now()
	for _, candidate := range candidates {
		if candidate == nil {
			continue
		}
		if candidate.DecisionExpiresAt != nil && !now.Before(*candidate.DecisionExpiresAt) {
			if err := ti.store.ReentryAI().ExpireEntryLease(candidate.ID); err == nil {
				ti.expireAIEntryExecutionLease(candidate)
				_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
					CycleID: candidate.CycleID, TraderID: ti.traderID, Type: "ENTER_WINDOW_EXPIRED",
					Price:    candidate.TriggerPrice,
					Metadata: map[string]interface{}{"candidate_id": candidate.ID, "analysis_id": candidate.LastAnalysisID, "ttl_seconds": candidate.DecisionTTLSeconds},
				})
			}
			continue
		}
		err := ti.ExecuteAIReentry(candidate.ID, candidate.LastAnalysisID)
		if err == nil || errors.Is(err, ErrAIReentryAlreadyReserved) || ReasonCodeOf(err) == "PRICE_OUT_OF_RANGE" {
			continue
		}
		retrySeconds := ti.engine.config.RiskAIMinReviewSeconds
		if cycle, cycleErr := ti.store.CopyTrade().GetCopyGuardCycle(candidate.CycleID); cycleErr == nil {
			if cycleConfig := copyGuardLifecycleConfig(cycle, ti.engine.config); cycleConfig != nil {
				retrySeconds = cycleConfig.RiskAIMinReviewSeconds
			}
		}
		_ = ti.store.ReentryAI().RejectReentryCandidatePreflight(candidate.ID, err.Error(), time.Duration(retrySeconds)*time.Second)
	}
}

// canReplayAIEntryLease proves that an AI execution intent has never reached
// the exchange. Reusing an intent is allowed only for the exact persisted
// candidate/analysis/generation and only while no durable order attempt or
// submitted/exchange identity exists.
func (ti *TraderIntegration) canReplayAIEntryLease(intent *store.CopyTradeExecutionIntent) bool {
	if intent == nil || intent.SourceKind != "AI_REENTRY" || intent.CycleID <= 0 ||
		intent.CandidateID <= 0 || intent.AnalysisID <= 0 || intent.DecisionGeneration <= 0 ||
		intent.SubmittedAt != nil || intent.ExchangeOrderID != "" {
		return false
	}
	attempts, err := ti.store.CopyTrade().ListExecutionOrderAttempts(intent.ID)
	if err != nil || len(attempts) != 0 {
		return false
	}
	candidate, err := ti.store.ReentryAI().GetReentryCandidate(intent.CandidateID)
	if err != nil || candidate.CycleID != intent.CycleID ||
		candidate.LastAnalysisID != intent.AnalysisID ||
		candidate.DecisionGeneration != intent.DecisionGeneration ||
		candidate.Status != store.ReentryCandidateEntryPending {
		return false
	}
	analysis, err := ti.store.ReentryAI().GetReentryAnalysis(intent.AnalysisID)
	if err != nil || analysis.CandidateID != candidate.ID {
		return false
	}
	expired, _ := aiDecisionExpired(analysis, candidate.DecisionTTLSeconds, time.Now())
	return !expired
}

func (ti *TraderIntegration) expireAIEntryExecutionLease(candidate *store.CopyGuardReentryCandidate) {
	if candidate == nil {
		return
	}
	intents, err := ti.store.CopyTrade().ListExecutionIntentsByCycle(candidate.CycleID)
	if err == nil {
		for _, intent := range intents {
			if intent == nil || intent.SourceKind != "AI_REENTRY" ||
				intent.CandidateID != candidate.ID || intent.AnalysisID != candidate.LastAnalysisID ||
				(intent.Status != store.ExecutionIntentReserved && intent.Status != store.ExecutionIntentReconciling) {
				continue
			}
			attempts, attemptErr := ti.store.CopyTrade().ListExecutionOrderAttempts(intent.ID)
			if attemptErr == nil && len(attempts) == 0 && intent.SubmittedAt == nil && intent.ExchangeOrderID == "" {
				_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentFailed, "ENTER_WINDOW_EXPIRED", "AI ENTER execution lease expired before exchange submission", "", 0, 0, 0)
			}
		}
	}
	_ = ti.store.ReentryAI().ReleaseCopyGuardRisk(candidate.CycleID, candidate.ReentryCount+1)
	if cycle, cycleErr := ti.store.CopyTrade().GetCopyGuardCycle(candidate.CycleID); cycleErr == nil && cycle.Status == store.CopyGuardReentryPending {
		_ = ti.store.CopyTrade().UpdateCopyGuardObservation(cycle.ID, store.CopyGuardAIWaiting, cycle.LeaderEntryPrice, cycle.LastObservedPrice, 0)
	}
}

func (ti *TraderIntegration) monitorExecutionIntents() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ti.ctx.Done():
			return
		case <-ticker.C:
			ti.reconcileMappingOwnershipGaps(false)
			ti.reconcileExecutionIntents(false)
			ti.correctProportionalOverweight()
			ti.enforceLeaderExits()
		}
	}
}

const ownershipReconcileEvery = 30 * time.Second

type followerOwnershipSnapshot struct {
	Quantity      float64
	FollowerPosID string
}

func followerPositionForOwnershipGap(positions []map[string]interface{}, gap *store.CopyTradeOwnershipGap) followerOwnershipSnapshot {
	if gap == nil {
		return followerOwnershipSnapshot{}
	}
	symbols := map[string]struct{}{strings.ToUpper(strings.TrimSpace(gap.Symbol)): {}}
	if execution := strings.ToUpper(strings.TrimSpace(gap.ExecutionSymbol)); execution != "" {
		symbols[execution] = struct{}{}
	}
	var out followerOwnershipSnapshot
	for _, pos := range positions {
		symbol := strings.ToUpper(strings.TrimSpace(getStringField(pos, "symbol")))
		if _, ok := symbols[symbol]; !ok {
			continue
		}
		if !strings.EqualFold(getStringField(pos, "side"), gap.Side) {
			continue
		}
		mode := getStringField(pos, "mgnMode", "marginMode")
		if gap.MarginMode != "" && !strings.EqualFold(mode, gap.MarginMode) {
			continue
		}
		quantity := absFloat(getFloatField(pos, "positionAmt", "quantity"))
		if quantity <= 0 {
			continue
		}
		out.Quantity += quantity
		if out.FollowerPosID == "" {
			out.FollowerPosID = getStringField(pos, "posId", "positionId", "position_id")
		}
	}
	return out
}

func leaderPositionForOwnershipGap(positions map[string]*Position, gap *store.CopyTradeOwnershipGap) (*Position, bool) {
	if gap == nil {
		return nil, false
	}
	pos := positions[gap.LeaderPosID]
	if pos == nil || pos.Size <= 0 || !strings.EqualFold(string(pos.Side), gap.Side) || !strings.EqualFold(pos.Symbol, gap.Symbol) {
		return pos, false
	}
	return pos, true
}

// reconcileMappingOwnershipGaps repairs only the historical state where an
// exchange-confirmed Copy Guard entry still owns a live follower position but
// the unique source mapping was left closed. It never adopts a manual position,
// never infers source health, and never submits a business order itself.
func (ti *TraderIntegration) reconcileMappingOwnershipGaps(startup bool) {
	if ti == nil || ti.store == nil || ti.engine == nil || ti.engine.config == nil ||
		!SupportsCopyGuard(ti.engine.config.ProviderType) || ti.engine.config.RiskPolicyVersion < 4 {
		return
	}
	if !startup && !ti.lastOwnershipReconcile.IsZero() && time.Since(ti.lastOwnershipReconcile) < ownershipReconcileEvery {
		return
	}
	ti.lastOwnershipReconcile = time.Now()

	ti.executionMu.Lock()
	defer ti.executionMu.Unlock()

	gaps, err := ti.store.CopyTrade().ListOpenCycleOwnershipGaps(ti.traderID)
	if err != nil {
		logger.Warnf("⚠️ [%s] 读取跟单所有权缺口失败: %v", ti.traderID, err)
		return
	}
	if len(gaps) == 0 {
		return
	}
	leaderPositions, healthy := ti.engine.authoritativeLeaderSnapshot()
	if !healthy {
		for _, gap := range gaps {
			ti.markOwnershipAmbiguous(gap, "SOURCE_SNAPSHOT_UNAVAILABLE", "")
		}
		return
	}
	followerPositions, err := ti.getFreshPositions()
	if err != nil {
		for _, gap := range gaps {
			ti.markOwnershipAmbiguous(gap, store.OwnershipGapFollowerStateUnavailable, err.Error())
		}
		return
	}

	recoveredAny := false
	for _, gap := range gaps {
		follower := followerPositionForOwnershipGap(followerPositions, gap)
		leader, leaderStillOwnsSide := leaderPositionForOwnershipGap(leaderPositions, gap)
		leaderReversed := leader != nil && !leaderStillOwnsSide
		if follower.Quantity <= 0 {
			if !gap.Recoverable {
				ti.markOwnershipAmbiguous(gap, gap.ReasonCode, "ownership evidence is insufficient for flat retirement")
				continue
			}
			if gap.MappingID <= 0 || gap.MappingStatus != store.MappingStatusClosed {
				ti.markOwnershipAmbiguous(gap, gap.ReasonCode, "exact execution identity unavailable for flat retirement")
				continue
			}
			leaderSize := float64(0)
			if leaderStillOwnsSide {
				leaderSize = leader.Size
			}
			if retireErr := ti.retireFlatOwnershipGap(gap, leaderStillOwnsSide, leaderReversed, leaderSize); retireErr != nil {
				ti.markOwnershipAmbiguous(gap, "FLAT_RETIREMENT_PENDING", retireErr.Error())
			} else {
				logger.Warnf("🟡 [%s] 跟单所有权缺口已按交易所实时空仓安全收尾 | cycle=%d posId=%s leader_open=%t",
					ti.traderID, gap.CycleID, gap.LeaderPosID, leaderStillOwnsSide)
			}
			continue
		}
		if !gap.Recoverable {
			ti.markOwnershipAmbiguous(gap, gap.ReasonCode, "")
			continue
		}
		leaderTarget := float64(0)
		if leaderStillOwnsSide {
			leaderTarget = leader.Size
		}
		result, restoreErr := ti.store.CopyTrade().RestoreConfirmedMappingOwnership(store.RestoreMappingOwnershipRequest{
			TraderID: ti.traderID, LeaderPosID: gap.LeaderPosID, CycleID: gap.CycleID,
			EntryIntentID: gap.EntryIntentID, FollowerQuantity: follower.Quantity,
			FollowerPosID: follower.FollowerPosID, CurrentLeaderSize: leaderTarget,
			LeaderStillOpen: leaderStillOwnsSide, LeaderReversed: leaderReversed,
		})
		if restoreErr != nil {
			ti.markOwnershipAmbiguous(gap, "RECOVERY_REVALIDATION_FAILED", restoreErr.Error())
			continue
		}
		recoveredAny = true
		logger.Warnf("✅ [%s] 已恢复跟单仓位所有权 | cycle=%d posId=%s revision=%d follower_qty=%.8f historical_target=%.8f restored_baseline=%.8f pending_reduce=%t superseded=%v leader_open=%t",
			ti.traderID, gap.CycleID, gap.LeaderPosID, result.MappingRevision, follower.Quantity,
			result.HistoricalLeaderTarget, result.RestoredLeaderBaseline, result.PendingRiskReduction,
			result.SupersededIntentIDs, leaderStillOwnsSide)
		ti.notifyOwnershipRecovered(gap, result, follower.Quantity, leaderStillOwnsSide, leaderReversed)
	}
	if recoveredAny {
		// The engine owns polling serialization. Waking that goroutine avoids a
		// second trading path while making an already-missed leader close visible
		// immediately from the restored active mapping.
		ti.engine.requestAuthoritativePoll()
	}
}

func ownershipAmbiguityNotifyKeys(traderID string, cycleID int64, reasonCode string, now time.Time) (string, string) {
	rateKey := fmt.Sprintf("ownership-ambiguous|%s|%d|%s", traderID, cycleID, reasonCode)
	return rateKey, fmt.Sprintf("%s|%d", rateKey, now.Unix()/3600)
}

func (ti *TraderIntegration) markOwnershipAmbiguous(gap *store.CopyTradeOwnershipGap, reasonCode, detail string) {
	if gap == nil {
		return
	}
	changed, err := ti.store.CopyTrade().MarkCopyGuardOwnershipAmbiguous(gap.CycleID, ti.traderID, reasonCode, detail)
	if err != nil {
		logger.Warnf("⚠️ [%s] 保存跟单所有权歧义失败 | cycle=%d: %v", ti.traderID, gap.CycleID, err)
		return
	}
	if changed {
		logger.Errorf("🚨 [%s] 跟单所有权证据不足，保留仓位且禁止自动认领 | cycle=%d posId=%s reason=%s detail=%s",
			ti.traderID, gap.CycleID, gap.LeaderPosID, reasonCode, detail)
	}
	if ti.engine == nil || ti.engine.config == nil ||
		!store.ShouldSendCopyGuardEmail(ti.engine.config.RiskNotificationLevel, "OWNERSHIP_AMBIGUOUS") {
		return
	}
	traderName := ti.traderDisplayName()
	rateKey, dedupKey := ownershipAmbiguityNotifyKeys(ti.traderID, gap.CycleID, reasonCode, time.Now())
	reason := reasonCode
	if strings.TrimSpace(detail) != "" {
		reason += ": " + detail
	}
	notifier.Notify(notifier.Alert{
		Category: "copy_trade", TraderID: ti.traderID, TraderName: traderName,
		Title: fmt.Sprintf("%s | %s 跟单所有权待核验", traderName, gap.Symbol),
		Body: fmt.Sprintf("Cycle: %d\nLeader Pos ID: %s\n方向: %s\n原因: %s\n处理: 未认领、未下单、保留现有保护并等待强证据。",
			gap.CycleID, gap.LeaderPosID, gap.Side, reason),
		RateKey: rateKey, DedupKey: dedupKey,
	})
}

func (ti *TraderIntegration) notifyOwnershipRecovered(gap *store.CopyTradeOwnershipGap, result *store.RestoreMappingOwnershipResult, followerQty float64, leaderOpen, leaderReversed bool) {
	if gap == nil || result == nil {
		return
	}
	if ti.engine == nil || ti.engine.config == nil ||
		!store.ShouldSendCopyGuardEmail(ti.engine.config.RiskNotificationLevel, "MAPPING_OWNERSHIP_RECOVERED") {
		return
	}
	traderName := ti.traderDisplayName()
	action := "领航员仍持仓，已恢复正常比例状态跟踪"
	if !leaderOpen {
		action = "领航员已平仓，已唤醒正常 reduce-only 全平链"
	}
	if leaderReversed {
		action = "领航员已反手，已唤醒旧方向 reduce-only 全平链"
	}
	dedup := fmt.Sprintf("ownership-recovered|%s|%d|%d", ti.traderID, gap.CycleID, result.MappingRevision)
	notifier.Notify(notifier.Alert{
		Category: "copy_trade", TraderID: ti.traderID, TraderName: traderName,
		Title: fmt.Sprintf("%s | %s 跟单所有权已恢复", traderName, gap.Symbol),
		Body: fmt.Sprintf("Cycle: %d\nLeader Pos ID: %s\nFollower Qty: %.8f\nMapping Revision: %d\n历史目标: %.8f\n恢复基线: %.8f\n待补风险降低: %t\nSuperseded Intents: %v\n处理: %s。",
			gap.CycleID, gap.LeaderPosID, followerQty, result.MappingRevision,
			result.HistoricalLeaderTarget, result.RestoredLeaderBaseline, result.PendingRiskReduction,
			result.SupersededIntentIDs, action),
		RateKey: dedup, DedupKey: dedup,
	})
}

func (ti *TraderIntegration) retireFlatOwnershipGap(gap *store.CopyTradeOwnershipGap, leaderOpen, leaderReversed bool, leaderSize float64) error {
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, gap.LeaderPosID)
	if err != nil {
		return err
	}
	order, orderErr := ti.store.CopyTrade().GetCopyGuardProtectiveOrder(cycle.ID)
	switch {
	case orderErr == nil:
		mgr, ok := ti.executor.(ProtectiveStopManagerV4)
		if !ok {
			return fmt.Errorf("executor cannot retire protective order %s", order.AlgoID)
		}
		if err = ti.cancelProtectiveOrderForCycle(mgr, cycle, order); err != nil {
			return err
		}
		if err = ti.store.CopyTrade().UpdateCopyGuardProtectionHealth(cycle.ID, store.CopyGuardProtectionCanceled, 0, "", cycle.FollowerPosID, cycle.EntryOrderID, false); err != nil {
			return err
		}
	case errors.Is(orderErr, sql.ErrNoRows):
	default:
		return orderErr
	}
	if _, err = ti.store.CopyTrade().ResolveConfirmedOwnershipGapFlat(store.ResolveFlatOwnershipGapRequest{
		TraderID: ti.traderID, LeaderPosID: gap.LeaderPosID, CycleID: gap.CycleID,
		EntryIntentID: gap.EntryIntentID, LeaderStillOpen: leaderOpen,
		LeaderReversed: leaderReversed, CurrentLeaderSize: leaderSize,
		ReasonCode: store.OwnershipGapFollowerAlreadyFlat,
	}); err != nil {
		return err
	}
	if leaderOpen {
		return nil
	}
	action := "close_long"
	if strings.EqualFold(gap.Side, "short") {
		action = "close_short"
	}
	dec := &decision.Decision{
		Symbol: gap.Symbol, Action: action, IsCopyTrade: true, LeaderPosID: gap.LeaderPosID,
		MarginMode: gap.MarginMode, SourceSymbol: gap.SourceSymbol, ExecutionSymbol: gap.ExecutionSymbol,
		ValueCurrency: gap.SourceQuoteAsset, ExecutionSettleAsset: gap.ExecutionSettleAsset,
		Reasoning:      "Copy trading: leader closed while recovering flat ownership gap",
		LeaderReversed: leaderReversed,
	}
	ti.finalizeCopyGuardCycle(dec)
	closed, getErr := ti.store.CopyTrade().GetCopyGuardCycle(gap.CycleID)
	if getErr != nil {
		return getErr
	}
	expectedStatus := store.CopyGuardLeaderClosed
	if leaderReversed {
		expectedStatus = store.CopyGuardLeaderReversed
	}
	if closed.ClosedAt == nil || closed.Status != expectedStatus {
		return fmt.Errorf("leader-close lifecycle finalization is still pending")
	}
	return nil
}

// backfillV4CyclesEvery: cadence of the lifecycle backfill sweep. The sweep is
// cheap when nothing is missing (one mapping list + one cycle lookup each).
const backfillV4CyclesEvery = time.Minute

func (ti *TraderIntegration) ensureV4CycleForMapping(mapping *store.CopyTradePositionMapping, positions []map[string]interface{}, reason string) (*store.CopyGuardCycle, bool, error) {
	if mapping == nil || ti.engine == nil || ti.engine.config == nil {
		return nil, false, fmt.Errorf("copy guard lifecycle recovery has no active mapping/config")
	}
	cfg := ti.engine.config
	if !SupportsCopyGuard(cfg.ProviderType) || cfg.RiskPolicyVersion < 4 || !(cfg.RiskStopLossEnabled || cfg.RiskLiquidationGuardEnabled) {
		return nil, false, nil
	}
	if cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, mapping.LeaderPosID); err == nil {
		if bindErr := ti.store.CopyTrade().BindFollowGroupGuard(cycle.ID); bindErr != nil {
			return nil, false, bindErr
		}
		return cycle, false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	if cycle, err := ti.store.CopyTrade().GetFollowGroupProtectionCycle(ti.traderID, mapping.LeaderPosID, mapping.MarginMode); err == nil {
		return cycle, false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	initialIntent, initialIntentAvailable, err := ti.store.CopyTrade().GetConfirmedInitialLeaderExecutionIntent(ti.traderID, mapping.LeaderPosID)
	if err != nil {
		return nil, false, fmt.Errorf("load confirmed initial follower fill: %w", err)
	}
	// A missing lifecycle does not grant ownership over today's same-side
	// position. Prove continuity before backfilling historical protection.
	unownedNet := float64(-1)
	if custody, readErr := ti.store.CopyTrade().GetPositionCustody(ti.traderID, mapping.LeaderPosID); readErr == nil {
		if custody.State == "RELEASED" {
			return nil, false, errCopyPositionEnded
		}
		if _, historyAvailable := ti.executor.(trader.SymbolTradeHistoryProvider); historyAvailable {
			if _, continuityErr := ti.verifyFollowingPosition(mapping, custody); continuityErr != nil {
				return nil, false, continuityErr
			}
		}
	} else if !errors.Is(readErr, sql.ErrNoRows) {
		return nil, false, readErr
	} else {
		// Legacy rows may predate custody. Only an identified, confirmed entry
		// and complete margin-scoped history can establish continuity. A current
		// same-side snapshot alone could belong to a later manual position.
		if !initialIntentAvailable || initialIntent.Symbol != mapping.Symbol ||
			initialIntent.Action != "open_"+strings.ToLower(mapping.Side) ||
			initialIntent.MarginMode == "" || initialIntent.MarginMode != mapping.MarginMode ||
			initialIntent.SourceRevision > mapping.SourceRevision {
			return nil, false, fmt.Errorf("legacy custody requires confirmed initial fill identity for the exact position scope")
		}
		history, ok := ti.executor.(trader.ScopedTradeHistoryProvider)
		if !ok {
			return nil, false, fmt.Errorf("legacy custody requires complete margin-scoped fill history")
		}
		attempts, readErr := ti.store.CopyTrade().ListExecutionOrderAttempts(initialIntent.ID)
		if readErr != nil {
			return nil, false, readErr
		}
		expected := map[string]float64{}
		entryID, expectedTotal := "", float64(0)
		for _, attempt := range attempts {
			if store.ExecutionOrderAttemptNeedsReconciliation(attempt) {
				return nil, false, fmt.Errorf("initial follower order remains unresolved")
			}
			if attempt.FilledQuantity <= 0 {
				continue
			}
			if attempt.ExchangeOrderID == "" {
				return nil, false, fmt.Errorf("initial follower order identity is missing")
			}
			if entryID == "" {
				entryID = attempt.ExchangeOrderID
			}
			expected[attempt.ExchangeOrderID] += attempt.FilledQuantity
			expectedTotal += attempt.FilledQuantity
		}
		if len(attempts) == 0 && initialIntent.ExchangeOrderID != "" {
			entryID, expectedTotal = initialIntent.ExchangeOrderID, initialIntent.FilledQuantity
			expected[entryID] = expectedTotal
		}
		if entryID == "" || expectedTotal <= 0 || math.IsNaN(expectedTotal) || math.IsInf(expectedTotal, 0) ||
			math.Abs(expectedTotal-initialIntent.FilledQuantity) > math.Max(1e-12, initialIntent.FilledQuantity*1e-9) {
			return nil, false, fmt.Errorf("initial follower fill quantity is not fully identified")
		}
		fills, readErr := history.GetTradesForPosition(mapping.Symbol, mapping.MarginMode, initialIntent.CreatedAt.Add(-2*time.Second))
		if readErr != nil {
			return nil, false, fmt.Errorf("legacy custody history unavailable: %w", readErr)
		}
		confirmed, seen, actions := map[string]float64{}, map[string]trader.TradeRecord{}, map[int64]string{}
		var scoped []trader.TradeRecord
		started := false
		unownedNet = 0
		for _, fill := range orderedContinuityFills(fills) {
			if fill.Symbol != mapping.Symbol || (!strings.EqualFold(fill.PositionSide, mapping.Side) && !strings.EqualFold(fill.PositionSide, "BOTH")) {
				continue
			}
			if fill.TradeID == "" || fill.OrderID == "" || fill.Time.IsZero() || fill.MarginMode != mapping.MarginMode ||
				fill.Quantity <= 0 || math.IsNaN(fill.Quantity) || math.IsInf(fill.Quantity, 0) ||
				(!strings.EqualFold(fill.Side, "BUY") && !strings.EqualFold(fill.Side, "SELL")) {
				return nil, false, fmt.Errorf("legacy custody fill identity or scope is incomplete")
			}
			if prior, exists := seen[fill.TradeID]; exists {
				if prior.OrderID != fill.OrderID || prior.Side != fill.Side || prior.Quantity != fill.Quantity || !prior.Time.Equal(fill.Time) {
					return nil, false, fmt.Errorf("legacy custody duplicate fill identity conflicts")
				}
				continue
			}
			seen[fill.TradeID] = fill
			if !started && fill.OrderID == entryID {
				started = true
			}
			if !started {
				continue
			}
			if previous := actions[fill.Time.UnixMilli()]; previous != "" && previous != strings.ToUpper(fill.Side) {
				return nil, false, fmt.Errorf("legacy custody has ambiguous same-millisecond entry/exit order")
			}
			actions[fill.Time.UnixMilli()] = strings.ToUpper(fill.Side)
			increase := strings.EqualFold(fill.Side, "BUY") == strings.EqualFold(mapping.Side, "long")
			if _, isInitial := expected[fill.OrderID]; isInitial {
				if !increase {
					return nil, false, fmt.Errorf("initial follower order has an incompatible fill direction")
				}
				confirmed[fill.OrderID] += fill.Quantity
			}
			if increase {
				unownedNet += fill.Quantity
			} else {
				unownedNet -= fill.Quantity
			}
			scoped = append(scoped, fill)
		}
		for id, quantity := range expected {
			if math.Abs(confirmed[id]-quantity) > math.Max(1e-12, quantity*1e-9) {
				return nil, false, fmt.Errorf("initial follower order fills are incomplete")
			}
		}
		if ended, continuityErr := positionEndedInFills(scoped, entryID, mapping.Symbol, mapping.Side); continuityErr != nil {
			return nil, false, continuityErr
		} else if ended {
			return nil, false, errCopyPositionEnded
		}
		// The mutable intent order id may point at its last catch-up order;
		// freeze the first proved entry for future continuity checks.
		initialIntent.ExchangeOrderID = entryID
		positions = nil // Compare the proved remaining quantity with a fresh read.
	}
	if positions == nil {
		var err error
		positions, err = ti.getFreshPositions()
		if err != nil {
			return nil, false, fmt.Errorf("load fresh follower positions: %w", err)
		}
	}
	entryPrice, qty := 0.0, 0.0
	for _, pos := range positions {
		if getStringField(pos, "symbol") != mapping.Symbol {
			continue
		}
		if !strings.EqualFold(getStringField(pos, "side"), mapping.Side) {
			continue
		}
		mode := getStringField(pos, "mgnMode", "marginMode")
		if unownedNet >= 0 && mode != mapping.MarginMode {
			continue
		}
		if mapping.MarginMode != "" && mode != "" && mode != mapping.MarginMode {
			continue
		}
		if qty > 0 && unownedNet >= 0 {
			return nil, false, fmt.Errorf("legacy custody has multiple indistinguishable follower positions")
		}
		entryPrice = getFloatField(pos, "entryPrice", "entry_price")
		qty = absFloat(getFloatField(pos, "positionAmt", "quantity"))
		if unownedNet < 0 {
			break
		}
	}
	if qty <= 0 || entryPrice <= 0 || math.IsNaN(qty) || math.IsInf(qty, 0) || math.IsNaN(entryPrice) || math.IsInf(entryPrice, 0) {
		return nil, false, fmt.Errorf("fresh follower position is unavailable for %s %s", mapping.Symbol, mapping.Side)
	}
	if unownedNet >= 0 && math.Abs(unownedNet-qty) > math.Max(1e-12, qty*1e-9) {
		return nil, false, fmt.Errorf("legacy custody fill history does not reconcile to the current position")
	}
	leaderEntry := mapping.OpenPrice
	if leaderEntry <= 0 {
		leaderEntry = entryPrice
	}
	policyJSON := ti.policySnapshot
	if strings.TrimSpace(policyJSON) == "" {
		return nil, false, fmt.Errorf("canonical copy guard policy snapshot is unavailable")
	}
	policy, err := store.DecodeCopyGuardPolicySnapshot(policyJSON)
	if err != nil {
		return nil, false, fmt.Errorf("decode canonical Copy Guard recovery policy: %w", err)
	}
	if strings.TrimSpace(reason) == "" {
		reason = "active mapping lifecycle recovery"
	}
	// A missing fixed-mode cycle can never safely recover its initial leverage:
	// the current position leverage may already have changed. New fixed opens are
	// atomic with their lifecycle, so such a row is necessarily legacy and must
	// not manufacture an 80% anchor from today's weighted average.
	if initialIntentAvailable && policy.ProtectionMode != store.RiskProtectionModePositionMarginPct {
		initialEntry := initialIntent.FilledNotional / initialIntent.FilledQuantity
		if initialEntry > 0 && !math.IsNaN(initialEntry) && !math.IsInf(initialEntry, 0) {
			cycle, created, ensureErr := ti.store.CopyTrade().EnsureInitialCopyGuardLifecycle(store.InitialCopyGuardLifecycle{
				IntentID: initialIntent.ID, TraderID: ti.traderID, LeaderID: cfg.LeaderID,
				LeaderPosID: mapping.LeaderPosID, Symbol: mapping.Symbol, Side: mapping.Side,
				MarginMode: mapping.MarginMode, PolicySnapshot: policyJSON,
				LeaderEntryPrice: leaderEntry, FollowerEntry: initialEntry,
				FollowerNotional: initialIntent.FilledNotional, FollowerQuantity: initialIntent.FilledQuantity,
				LeaderSize: initialIntent.LeaderTargetSize, AccountEquity: ti.getEquityFunc()(),
				ATRAtEntry: ti.copyGuardEntryATR(mapping.Symbol, initialEntry), EntryOrderID: initialIntent.ExchangeOrderID,
			})
			if ensureErr != nil {
				return nil, false, ensureErr
			}
			if updateErr := ti.store.CopyTrade().UpdateCopyGuardAttemptPosition(cycle.ID, 0, entryPrice, entryPrice*qty, qty, 0); updateErr != nil {
				return nil, false, fmt.Errorf("update recovered Copy Guard position: %w", updateErr)
			}
			if created {
				_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
					CycleID: cycle.ID, TraderID: ti.traderID, Type: "CYCLE_RECOVERED_FROM_INITIAL_FILL",
					Price: initialEntry, Quantity: initialIntent.FilledQuantity, Notional: initialIntent.FilledNotional,
					Metadata: map[string]interface{}{"reason": reason, "initial_intent_id": initialIntent.ID},
				})
			}
			if bindErr := ti.store.CopyTrade().BindFollowGroupGuard(cycle.ID); bindErr != nil {
				return nil, false, bindErr
			}
			return cycle, created, nil
		}
	}
	legacyReason := reason + "; confirmed initial fill/leverage evidence is insufficient"
	cycle, created, err := ti.store.CopyTrade().EnsureLegacyUnverifiedCopyGuardLifecycle(store.LegacyUnverifiedCopyGuardLifecycle{
		TraderID: ti.traderID, LeaderID: cfg.LeaderID, LeaderPosID: mapping.LeaderPosID,
		Symbol: mapping.Symbol, Side: mapping.Side, MarginMode: mapping.MarginMode,
		PolicySnapshot: policyJSON, LeaderEntryPrice: leaderEntry, FollowerEntry: entryPrice,
		FollowerNotional: entryPrice * qty, FollowerQuantity: qty, LeaderSize: mapping.LastKnownSize,
		AccountEquity: ti.getEquityFunc()(), ATRAtEntry: ti.copyGuardEntryATR(mapping.Symbol, entryPrice),
		Reason: legacyReason,
	})
	if err != nil {
		return nil, false, err
	}
	if created {
		logger.Errorf("🚨 [%s] Copy Guard 历史仓位缺少可信首仓成交证据 | cycle=%d posId=%s %s %s；继续跟随领航员，但禁止 fixed 锚点和影子评分直到本生命周期结束",
			ti.traderID, cycle.ID, mapping.LeaderPosID, mapping.Symbol, mapping.Side)
	}
	if bindErr := ti.store.CopyTrade().BindFollowGroupGuard(cycle.ID); bindErr != nil {
		return nil, false, bindErr
	}
	return cycle, created, nil
}

// backfillV4Cycles creates Copy Guard lifecycles for positions that were
// already being followed before v4 was enabled: their mappings are 'active'
// but no cycle exists, so they had no protection and never appeared in the
// lifecycle UI. Protection attachment is intentionally NOT done here — the new
// cycle starts with protection_status=PENDING, which the existing
// retryDegradedV4Protections channel picks up within one poll tick.
func (ti *TraderIntegration) backfillV4Cycles() {
	if ti.engine == nil || ti.engine.config == nil {
		return
	}
	cfg := ti.engine.config
	if !SupportsCopyGuard(cfg.ProviderType) || cfg.RiskPolicyVersion < 4 || !(cfg.RiskStopLossEnabled || cfg.RiskLiquidationGuardEnabled) {
		return
	}
	if time.Since(ti.lastV4Backfill) < backfillV4CyclesEvery {
		return
	}
	ti.lastV4Backfill = time.Now()
	mappings, err := ti.store.CopyTrade().ListActiveMappings(ti.traderID)
	if err != nil || len(mappings) == 0 {
		return
	}
	var positions []map[string]interface{}
	positionsLoaded := false
	for _, mapping := range mappings {
		if _, cerr := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, mapping.LeaderPosID); cerr == nil {
			continue
		}
		if !positionsLoaded {
			var posErr error
			positions, posErr = ti.getFreshPositions()
			if posErr != nil {
				return
			}
			positionsLoaded = true
		}
		cycle, created, cerr := ti.ensureV4CycleForMapping(mapping, positions, "position followed before Copy Guard v4 was enabled")
		if cerr != nil {
			ti.recordProtectionFollowup(&decision.Decision{LeaderPosID: mapping.LeaderPosID, Symbol: mapping.Symbol, Action: "open_" + mapping.Side}, "COPY_GUARD_CYCLE_RECOVERY_PENDING", cerr)
			continue
		}
		_ = ti.store.CopyTrade().ResolveRuntimeIssue(ti.traderID, "protection", mapping.LeaderPosID)
		if created {
			logger.Infof("📝 [%s] Copy Guard 存量仓位已回填生命周期 | cycle=%d posId=%s %s %s", ti.traderID, cycle.ID, mapping.LeaderPosID, mapping.Symbol, mapping.Side)
		}
	}
}

func (ti *TraderIntegration) reconcilePendingV4Accounting() {
	cycles, err := ti.store.CopyTrade().ListCopyGuardCyclesPendingAccounting(ti.traderID)
	if err != nil {
		logger.Errorf("❌ [%s] failed to list pending Copy Guard accounting: %v", ti.traderID, err)
		return
	}
	for _, cycle := range cycles {
		ti.reconcileV4CycleAccounting(cycle)
	}
}

const cycleSummaryScanEvery = time.Minute

// notifyReconciledCycleSummaries derives one non-critical summary email from
// the canonical CYCLE_CLOSED_SUMMARY event. It runs after persistence and
// reconciliation, outside every trading transaction. Delivery transitions are
// written back as events so restarts do not resend a successfully delivered
// summary and transient SMTP/queue failures remain retryable.
func (ti *TraderIntegration) notifyReconciledCycleSummaries() {
	if !ti.lastCycleSummaryScan.IsZero() && time.Since(ti.lastCycleSummaryScan) < cycleSummaryScanEvery {
		return
	}
	ti.lastCycleSummaryScan = time.Now()
	cycles, err := ti.store.CopyTrade().ListCopyGuardCyclesPendingSummaryEmail(ti.traderID, 25)
	if err != nil {
		logger.Warnf("⚠️ [%s] Copy Guard 周期汇总邮件扫描失败: %v", ti.traderID, err)
		return
	}
	for _, cycle := range cycles {
		ti.notifyCycleClosedSummary(cycle)
	}
}

func (ti *TraderIntegration) notifyCycleClosedSummary(cycle *store.CopyGuardCycle) {
	if cycle == nil || cycle.AccountingStatus != store.CopyGuardAccountingReconciled || cycle.ClosedAt == nil {
		return
	}
	policy, policyErr := store.DecodeCopyGuardPolicySnapshot(cycle.PolicySnapshot)
	if policyErr != nil {
		logger.Warnf("⚠️ [%s] Copy Guard 周期汇总策略快照不可解析 cycle=%d: %v", ti.traderID, cycle.ID, policyErr)
		return
	}
	attemptNo := cycle.ReentryCount
	generation := 0
	key := fmt.Sprintf("CYCLE_CLOSED_SUMMARY|%s|%d|%d|%d", ti.traderID, cycle.ID, attemptNo, generation)
	aiSummary, aiEvaluationErr := copyguardmetrics.EvaluateCycleAIDecisions(ti.store, cycle.ID)
	if aiEvaluationErr != nil {
		logger.Warnf("⚠️ [%s] Copy Guard 周期汇总 AI 后验评价失败 cycle=%d: %v", ti.traderID, cycle.ID, aiEvaluationErr)
	}
	if policy.NotificationLevel == "critical" {
		_ = ti.saveCycleSummaryEmailStatus(cycle, notifier.DeliveryDisabled, key, "notification level is critical")
		return
	}
	if aiEvaluationErr != nil {
		return // keep the summary pending; the next scan retries idempotently
	}
	attempts, err := ti.store.CopyTrade().ListCopyGuardAttempts(cycle.ID)
	if err != nil {
		logger.Warnf("⚠️ [%s] Copy Guard 周期汇总读取 attempt 失败 cycle=%d: %v", ti.traderID, cycle.ID, err)
		return
	}
	stopOnly, first, second, reentry := 0.0, 0.0, 0.0, 0.0
	for _, attempt := range attempts {
		switch attempt.AttemptNo {
		case 0:
			stopOnly = attempt.PnL
		case 1:
			first = attempt.PnL
			reentry += attempt.PnL
		case 2:
			second = attempt.PnL
			reentry += attempt.PnL
		default:
			reentry += attempt.PnL
		}
	}
	traderName := ti.traderDisplayName()
	aiEffect := "本周期没有生产 AI 候选决策"
	if aiSummary != nil && aiSummary.TotalDecisions > 0 {
		aiEffect = fmt.Sprintf("AI 决策: %d 次（可评价 %d / 数据不足 %d）\n最终决策: %s\n最终效果: %s\n错过反转: %d\n正确放弃: %d\n风控避免坏入场: %d\n实际重入盈亏: %+.4f USDT\n评价版本: v%d", aiSummary.TotalDecisions, aiSummary.ScorableDecisions, aiSummary.UnscorableDecisions, aiSummary.FinalDecision, aiSummary.FinalDecisionOutcome, aiSummary.MissedReversals, aiSummary.CorrectAbandons, aiSummary.RiskGateSavedLosses, aiSummary.ActualReentryPnL, aiSummary.EvaluationVersion)
	}
	notifier.Notify(notifier.Alert{
		Category: "copy_trade", TraderID: ti.traderID, TraderName: traderName,
		Title:   fmt.Sprintf("%s | Copy Guard 周期结束汇总 %s %s", traderName, cycle.Symbol, cycle.Side),
		Body:    fmt.Sprintf("Trader Name: %s\nTrader ID: %s\nCycle: %d\nLeader Position: %s\nSymbol / Side: %s / %s\n\n实际 Copy Guard: %+.4f USDT\n无 Copy Guard 基线: %+.4f USDT\n只止损: %+.4f USDT\n第一次重入贡献: %+.4f USDT\n第二次重入贡献: %+.4f USDT\n全部重入贡献: %+.4f USDT\n净保护效果: %+.4f USDT\n手续费: %.4f USDT\n滑点: %.4f USDT\n对账状态: %s\n\n--- AI 决策效果 ---\n%s", traderName, ti.traderID, cycle.ID, cycle.LeaderPosID, cycle.Symbol, cycle.Side, cycle.ActualPnL, cycle.BaselinePnL, stopOnly, first, second, reentry, cycle.NetGuardEffect, cycle.Fees, cycle.Slippage, cycle.AccountingStatus, aiEffect),
		RateKey: key, DedupKey: key,
		Fields: map[string]string{"TraderName": traderName, "CycleID": fmt.Sprint(cycle.ID), "AttemptNo": fmt.Sprint(attemptNo), "Generation": fmt.Sprint(generation), "AccountingStatus": cycle.AccountingStatus},
		StatusHook: func(status notifier.DeliveryStatus, deliveryErr error) {
			if err := ti.saveCycleSummaryEmailStatus(cycle, status, key, errorString(deliveryErr)); err != nil {
				logger.Warnf("⚠️ [%s] Copy Guard 邮件状态落库失败 cycle=%d status=%s: %v", ti.traderID, cycle.ID, status, err)
			}
		},
	})
}

func (ti *TraderIntegration) saveCycleSummaryEmailStatus(cycle *store.CopyGuardCycle, status notifier.DeliveryStatus, key, detail string) error {
	// DEDUPED is an in-process transport detail. Persisting it on every scan
	// created an unbounded event storm while adding no durable delivery state.
	if status == notifier.DeliveryDeduped {
		return nil
	}
	eventType := "CYCLE_SUMMARY_EMAIL_" + strings.ToUpper(string(status))
	return ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: eventType, Metadata: map[string]interface{}{"attempt_no": cycle.ReentryCount, "decision_generation": 0, "dedup_key": key, "delivery_status": status, "detail": detail}})
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// accountingDelayedAfter: a closed cycle still unreconciled after this long is
// flagged DELAYED (OKX data late; automatic retry continues).
// accountingUnrecoverableAfter: after this long the cycle is parked as
// UNRECOVERABLE and leaves the automatic retry queue.
const (
	accountingDelayedAfter       = 10 * time.Minute
	accountingUnrecoverableAfter = 24 * time.Hour
)

func (ti *TraderIntegration) reconcileV4CycleAccounting(cycle *store.CopyGuardCycle) {
	if cycle == nil || cycle.AccountingStatus == store.CopyGuardAccountingReconciled {
		return
	}
	markFailure := func(message string) {
		if cycle.ClosedAt == nil {
			return
		}
		if time.Since(*cycle.ClosedAt) >= accountingUnrecoverableAfter {
			if err := ti.store.CopyTrade().MarkCopyGuardAccountingUnrecoverable(cycle.ID, message); err != nil {
				logger.Errorf("❌ [%s] failed to mark accounting unrecoverable cycle=%d: %v", ti.traderID, cycle.ID, err)
				return
			}
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "ACCOUNTING_UNRECOVERABLE", Metadata: map[string]interface{}{"error": message}})
			ti.notifyProtection(cycle, "Copy Guard 对账数据不可自动恢复", fmt.Sprintf("平仓后超过24小时仍无法从交易所确认最终盈亏，自动对账已停止。\n请查看日志并核对该周期。\n错误: %s", message), "accounting_unrecoverable")
			return
		}
		if time.Since(*cycle.ClosedAt) < accountingDelayedAfter {
			return
		}
		wasPending := cycle.AccountingStatus == store.CopyGuardAccountingPending
		if err := ti.store.CopyTrade().MarkCopyGuardAccountingDelayed(cycle.ID, message); err != nil {
			logger.Errorf("❌ [%s] failed to mark accounting delayed cycle=%d: %v", ti.traderID, cycle.ID, err)
			return
		}
		if wasPending {
			// Delayed is an automatic-retry state: record the event but do not
			// email the user (the old "needs manual review" mail was noise).
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "ACCOUNTING_DELAYED", Metadata: map[string]interface{}{"error": message}})
		}
	}
	followerPosID, exitOrderID := cycle.FollowerPosID, cycle.ExitOrderID
	attemptQty := 0.0
	// notBefore 必须用最后一个 attempt 的开仓时间，不能用 cycle.OpenedAt：
	// OKX 净持仓模式下 posId 跨 attempt 复用，用周期起点做下限会在新平仓记录
	// 尚未生成时误匹配上一个 attempt 的止损平仓记录（实盘 cycle 15：-1.82 被
	// 计了两次）。refTime 保持 nil（取最新记录）：跟随者平仓单延迟成交时记录
	// ExitTime 可能远晚于 ClosedAt，就近窗口会让对账永远失败。
	notBefore := cycle.OpenedAt.Add(-time.Minute)
	if attempts, err := ti.store.CopyTrade().ListCopyGuardAttempts(cycle.ID); err == nil {
		for _, attempt := range attempts {
			if attempt.AttemptNo == cycle.ReentryCount {
				if attempt.FollowerPosID != "" {
					followerPosID = attempt.FollowerPosID
				}
				if attempt.ExitOrderID != "" {
					exitOrderID = attempt.ExitOrderID
				}
				attemptQty = attempt.Quantity
				if !attempt.OpenedAt.IsZero() {
					notBefore = attempt.OpenedAt.Add(-time.Minute)
				}
				break
			}
		}
	}
	if followerPosID == "" && exitOrderID == "" {
		markFailure("missing both follower position id and exit order id")
		return
	}
	exitPrice := 0.0
	if exitOrderID != "" {
		orderProvider, ok := ti.executor.(OrderStatusProvider)
		if !ok {
			markFailure("executor does not support order status")
			return
		}
		order, err := orderProvider.GetOrderStatus(cycle.Symbol, exitOrderID)
		if err != nil {
			markFailure(err.Error())
			return
		}
		if !strings.EqualFold(getStringField(order, "status"), "FILLED") {
			markFailure(fmt.Sprintf("exit order state is %s", getStringField(order, "status")))
			return
		}
		exitPrice = getFloatField(order, "avgPrice")
	}
	matched, err := ti.lookupClosedPnLRecord(cycle.Symbol, cycle.Side, cycle.MarginMode, followerPosID, notBefore, nil, attemptQty)
	if err != nil {
		markFailure(err.Error())
		return
	}
	if matched == nil {
		markFailure("matching OKX position history is not available yet")
		return
	}
	if err := ti.verifyCopyGuardSettlement(cycle, cycle.ReentryCount, matched); err != nil {
		markFailure(err.Error())
		return
	}
	if matched.ExitPrice > 0 {
		exitPrice = matched.ExitPrice
	}
	if err := ti.store.CopyTrade().CompleteCopyGuardAccounting(cycle.ID, cycle.ReentryCount, exitPrice, matched.RealizedPnL, matched.Fee, matched.FundingFee, matched.LiquidationPenalty); err != nil {
		markFailure(err.Error())
		return
	}
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "ACCOUNTING_RECONCILED", Price: exitPrice, Quantity: matched.Quantity, PnL: matched.RealizedPnL, Fee: matched.Fee, Metadata: map[string]interface{}{"follower_pos_id": followerPosID, "exit_order_id": exitOrderID, "funding_fee": matched.FundingFee, "liquidation_penalty": matched.LiquidationPenalty, "match_source": matchSource(followerPosID)}})
}

func matchSource(posID string) string {
	if posID != "" {
		return "pos_id"
	}
	return "fallback_window"
}

// lookupClosedPnLRecord finds the follower's own closed-position record.
// Priority: precise posId query (OKX only) → time-window scan. Without a
// posId the fallback additionally requires margin mode and an approximate
// quantity so a concurrent same-symbol position cannot be mis-attributed.
// refTime selects the record closest to it (within 15 minutes); when nil the
// latest record wins.
func (ti *TraderIntegration) lookupClosedPnLRecord(symbol, side, marginMode, posID string, notBefore time.Time, refTime *time.Time, quantityHint float64) (*trader.ClosedPnLRecord, error) {
	var records []trader.ClosedPnLRecord
	var err error
	if posID != "" {
		if p, ok := ti.executor.(ClosedPnLByPositionProvider); ok {
			records, err = p.GetClosedPnLByPositionID(symbol, posID, 20)
			if err != nil {
				return nil, err
			}
		}
	}
	if records == nil {
		if p, ok := ti.executor.(ClosedPnLBySymbolProvider); ok {
			records, err = p.GetClosedPnLBySymbol(symbol, notBefore, 100)
			if err != nil {
				return nil, err
			}
		}
	}
	if records == nil {
		provider, ok := ti.executor.(ClosedPnLProvider)
		if !ok {
			return nil, fmt.Errorf("executor does not support closed PnL")
		}
		records, err = provider.GetClosedPnL(notBefore, 100)
		if err != nil {
			return nil, err
		}
	}
	var best *trader.ClosedPnLRecord
	bestDistance := 15 * time.Minute
	for i := range records {
		r := &records[i]
		if r.Symbol != symbol || !strings.EqualFold(r.Side, side) || r.ExitTime.Before(notBefore) {
			continue
		}
		if posID != "" && r.ExchangeID != "" && r.ExchangeID != posID {
			continue
		}
		if marginMode != "" && r.MarginMode != "" && r.MarginMode != marginMode {
			continue
		}
		if posID == "" {
			if marginMode != "" && r.MarginMode != "" && r.MarginMode != marginMode {
				continue
			}
			// quantityHint 是币数量；OKX 的 r.Quantity 是合约张数，必须用换算
			// 后的 QuantityCoins 对比，否则会差 ctVal 倍导致误过滤/误匹配。
			recordQty := r.QuantityCoins
			if recordQty <= 0 {
				recordQty = r.Quantity
			}
			if quantityHint > 0 && recordQty > 0 && (recordQty < quantityHint*0.8 || recordQty > quantityHint*1.2) {
				continue
			}
		}
		if refTime != nil {
			distance := r.ExitTime.Sub(*refTime)
			if distance < 0 {
				distance = -distance
			}
			if distance <= bestDistance {
				bestDistance, best = distance, r
			}
		} else if best == nil || r.ExitTime.After(best.ExitTime) {
			best = r
		}
	}
	return best, nil
}

func (ti *TraderIntegration) reconcileStoppedV4Attempts() {
	if _, ok := ti.executor.(ClosedPnLProvider); !ok {
		return
	}
	cycles, err := ti.store.CopyTrade().ListCopyGuardCyclesWithUnreconciledStops(ti.traderID)
	if err != nil {
		return
	}
	for _, cycle := range cycles {
		attempts, attemptErr := ti.store.CopyTrade().ListCopyGuardAttempts(cycle.ID)
		if attemptErr != nil {
			continue
		}
		for _, attempt := range attempts {
			if (attempt.Status != "STOPPED" && attempt.Status != "FORCED_EXIT") || attempt.Reconciled || attempt.ClosedAt == nil {
				continue
			}
			if last := ti.lastAttemptReconcile[attempt.ID]; !last.IsZero() && time.Since(last) < time.Minute {
				continue
			}
			followerPosID := attempt.FollowerPosID
			if followerPosID == "" {
				followerPosID = cycle.FollowerPosID
			}
			ti.lastAttemptReconcile[attempt.ID] = time.Now()
			// posId 缺失时按 symbol+side+marginMode+数量容差+时间窗兜底匹配，
			// 不再直接放弃（旧逻辑导致重入 attempt 永远无法对账）。
			best, historyErr := ti.lookupClosedPnLRecord(cycle.Symbol, cycle.Side, cycle.MarginMode, followerPosID, attempt.OpenedAt.Add(-time.Minute), attempt.ClosedAt, attempt.Quantity)
			if historyErr != nil || best == nil {
				continue
			}
			if err := ti.verifyCopyGuardSettlement(cycle, attempt.AttemptNo, best); err != nil {
				continue
			}
			if reconcileErr := ti.store.CopyTrade().ReconcileCopyGuardAttempt(cycle.ID, attempt.AttemptNo, best.RealizedPnL, best.Fee, best.FundingFee, best.LiquidationPenalty); reconcileErr == nil {
				_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "ATTEMPT_RECONCILED", Price: best.ExitPrice, Quantity: best.Quantity, PnL: best.RealizedPnL, Fee: best.Fee, Metadata: map[string]interface{}{"attempt": attempt.AttemptNo, "follower_pos_id": followerPosID, "funding_fee": best.FundingFee, "liquidation_penalty": best.LiquidationPenalty}})
				if cycle.ClosedAt != nil {
					_ = ti.store.CopyTrade().FinalizeCopyGuardAccountingFromAttempts(cycle.ID)
				}
			}
		}
	}
}

func (ti *TraderIntegration) pollV4ProtectiveStops() {
	ti.protectionMu.Lock()
	defer ti.protectionMu.Unlock()

	mgr, ok := ti.executor.(ProtectiveStopManagerV4)
	if !ok {
		return
	}
	orders, err := ti.store.CopyTrade().ListActiveCopyGuardProtectiveOrders(ti.traderID)
	if err != nil {
		return
	}
	for _, stored := range orders {
		cycle, cycleErr := ti.store.CopyTrade().GetCopyGuardCycle(stored.CycleID)
		if cycleErr != nil {
			continue
		}
		pendingExit := store.CopyGuardRiskExitPending(cycle.Status)
		if !ti.copyGuardOwnsPosition(cycle) && !pendingExit {
			// Orphan: the lifecycle finished but its protective order is still
			// tracked as live. Cancel it on OKX so it cannot fire against a
			// future position; a closed cycle must never raise alerts again.
			if cancelErr := ti.cancelProtectiveOrderForCycle(mgr, cycle, stored); cancelErr != nil {
				logger.Warnf("⚠️ [%s] Copy Guard 孤儿保护单撤销失败(下轮重试) | cycle=%d algoId=%s err=%v", ti.traderID, cycle.ID, stored.AlgoID, cancelErr)
			}
			continue
		}
		if ti.copyGuardOwnsPosition(cycle) {
			if continuityErr := ti.verifyCopyGuardContinuity(cycle); continuityErr != nil && !errors.Is(continuityErr, errCopyPositionEnded) {
				ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "POSITION_CONTINUITY_UNKNOWN", continuityErr, cycle.ProtectionCoverage, false)
				continue
			}
		}
		qty, known := ti.copyGuardFollowerQuantity(cycle, true)
		if known && qty > 0 {
			if err := ti.reconcileManualStop(cycle, qty, stored.QuantityStep); err != nil && !errors.Is(err, errCopyGuardRiskExitGate) {
				ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "MANUAL_STOP_AMBIGUOUS", err, cycle.ProtectionCoverage, false)
				continue
			}
			// A unique manual replacement may have changed the tracked identity.
			if current, readErr := ti.store.CopyTrade().GetCopyGuardProtectiveOrder(cycle.ID); readErr == nil {
				stored = current
			}
		}
		if stored.ReplacementPending && stored.PreviousAlgoID != "" {
			if !ti.retryRetiringProtectiveStop(mgr, cycle, stored) {
				continue
			}
		}
		live, err := ti.resolveProtectiveOrder(mgr, stored.AlgoID, stored.AlgoClientID, stored.Symbol)
		if err != nil {
			// Transient query failure: state unknown. Tolerate a few rounds
			// before alarming so one API hiccup does not flag the cycle.
			ti.protectiveQueryFailures[stored.CycleID]++
			if ti.protectiveQueryFailures[stored.CycleID] >= protectiveQueryFailureThreshold {
				if cycle.ProtectionStatus != store.CopyGuardProtectionUnknown {
					ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_VERIFY_UNKNOWN", err, cycle.ProtectionCoverage, false)
				}
			}
			continue
		}
		delete(ti.protectiveQueryFailures, stored.CycleID)
		if live == nil {
			// Order disappearance is not stop evidence. Freshly confirmed flat
			// positions remain an open, detached lifecycle until the leader exits.
			_ = ti.store.CopyTrade().UpdateCopyGuardProtectiveOrderStatus(stored.CycleID, "invalid")
			if ti.isFollowerPositionFlat(cycle.Symbol, cycle.Side, cycle.MarginMode, cycle.FollowerPosID) {
				ti.confirmCopyGuardFollowerAbsent(cycle)
				continue
			}
			// 仓位仍在但保护单没了：真降级，交给重试链重建。
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionDegraded, "PROTECTION_DEGRADED", fmt.Errorf("protective stop %s no longer exists on OKX", stored.AlgoID), 0, false)
			continue
		}
		state := strings.ToLower(live.State)
		if isProtectiveStopFired(state) {
			ti.observeTrustedProtectiveTrigger(cycle, stored, live)
		} else if !ti.copyGuardOwnsPosition(cycle) {
			_ = ti.cancelProtectiveOrderForCycle(mgr, cycle, stored)
			continue
		}
		observedCoverageMode := live.CoverageMode
		if observedCoverageMode == "" {
			observedCoverageMode = stored.CoverageMode
		}
		if err := ti.store.CopyTrade().ObserveCopyGuardProtectiveOrder(&store.CopyGuardProtectiveOrder{CycleID: cycle.ID, AlgoID: stored.AlgoID, Symbol: live.Symbol, Side: live.PositionSide, MarginMode: live.MarginMode, Quantity: live.Quantity, TriggerPrice: live.TriggerPrice, TriggerType: live.TriggerType, CoverageMode: observedCoverageMode}); err != nil {
			continue
		}
		// Coverage must be judged against the real follower position, not the
		// locally stored quantity: after a failed amend the stored number can
		// match the exchange order while the position has grown.
		// 每 3s 例行覆盖率基准：缓存读即可（fresh=false），避免击穿持仓缓存
		baseQty := stored.Quantity
		posQty, posAttributed := ti.copyGuardFollowerQuantity(cycle, false)
		if known {
			posQty, posAttributed = qty, true
		}
		if posAttributed && posQty <= 0 && !isProtectiveStopFired(state) && ti.confirmCopyGuardFollowerAbsent(cycle) {
			// Even while the exit's accounting is pending, a flat position no
			// longer needs this stop. Retire its exact identity; failures leave
			// the live order visible for the next poll and the new-entry fence.
			if err := ti.cancelProtectiveOrderForCycle(mgr, cycle, stored); err != nil {
				logger.Warnf("[%s] flat position protective order cleanup pending: cycle=%d err=%v", ti.traderID, cycle.ID, err)
			}
			continue
		}
		if posAttributed && (posQty > 0 || state == "live") {
			// A verified zero while the exchange still reports the protective
			// order as live is not a stop fill. Include it in the ownership
			// audit so an external/manual close cannot be promoted into a
			// strategy result or mistaken for a reentry-eligible risk stop.
			ti.auditCopyGuardPositionOwnership(cycle, posQty, stored.QuantityStep)
		}
		if posAttributed && posQty > 0 {
			baseQty = posQty
		} else if !posAttributed {
			// The follower position could not be attributed to this cycle, so there
			// is no trustworthy coverage baseline. Keep the locally stored quantity
			// (below) instead of an account-wide sum: judging coverage against a
			// number that belongs to another cycle can never reconcile, and every
			// poll would feed the re-arm chain. Surface it as a throttled diagnostic
			// that stays out of the retry chain.
			if ti.shouldRecordProtectionEvent(cycle.ID, "PROTECTION_COVERAGE_UNATTRIBUTED", cycle.MarginMode) {
				_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "PROTECTION_COVERAGE_UNATTRIBUTED", Quantity: stored.Quantity, Metadata: map[string]interface{}{"symbol": cycle.Symbol, "side": cycle.Side, "margin_mode": cycle.MarginMode, "follower_pos_id": cycle.FollowerPosID, "fallback_baseline": stored.Quantity}})
			}
		}
		liveCoverageMode := live.CoverageMode
		if liveCoverageMode == "" {
			liveCoverageMode = stored.CoverageMode
		}
		coverage := protectiveOrderCoverage(liveCoverageMode, live.Quantity, baseQty)
		if state == "live" {
			cfg := copyGuardLifecycleConfig(cycle, ti.engine.config)
			if cfg == nil {
				ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_POLICY_UNAVAILABLE", fmt.Errorf("lifecycle policy unavailable"), coverage, false)
				continue
			}
			target := stored.TriggerPrice
			attempts, readErr := ti.store.CopyTrade().ListCopyGuardAttempts(cycle.ID)
			if readErr != nil {
				continue
			}
			for _, attempt := range attempts {
				if attempt.AttemptNo == cycle.ReentryCount && attempt.FinalStopPrice > 0 {
					target = attempt.FinalStopPrice
				}
			}
			if !protectiveTriggerMatches(live, cycle.Symbol, cfg.RiskTriggerPriceType) ||
				!strings.EqualFold(live.PositionSide, cycle.Side) ||
				!protectiveMarginScopeMatches(live, cycle.MarginMode) ||
				liveCoverageMode != stored.CoverageMode || !sameProtectivePrice(live.TriggerPrice, target, 0) {
				ti.markProtectionIssue(cycle, store.CopyGuardProtectionDegraded, "PROTECTION_IDENTITY_MISMATCH", fmt.Errorf("venue protection identity, trigger type or price differs from lifecycle target"), coverage, false)
				continue
			}
			if !protectiveOrderQuantityMatches(liveCoverageMode, live.Quantity, baseQty, stored.QuantityStep) {
				ti.markProtectionIssue(cycle, store.CopyGuardProtectionDegraded, "PROTECTION_COVERAGE_LOW", fmt.Errorf("protective quantity %.8f does not match position quantity %.8f", live.Quantity, baseQty), coverage, false)
			} else if cycle.ProtectionStatus != store.CopyGuardProtectionVerified && cycle.ProtectionStatus != store.CopyGuardProtectionClamped {
				// CLAMPED 也是"已保护"的健康态（保护质量降级但单子有效），
				// 不能被 poll 覆写成 VERIFIED，否则 clamp 提示丢失且反复
				// 触发 PROTECTION_RECOVERED 邮件。
				_ = ti.store.CopyTrade().UpdateCopyGuardProtectionHealth(cycle.ID, store.CopyGuardProtectionVerified, coverage, "", cycle.FollowerPosID, cycle.EntryOrderID, false)
				_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "PROTECTION_RECOVERED", Price: live.TriggerPrice, Quantity: live.Quantity, Metadata: map[string]interface{}{"algo_id": live.AlgoID, "coverage": coverage}})
			}
			if protectiveOrderQuantityMatches(liveCoverageMode, live.Quantity, baseQty, stored.QuantityStep) {
				ti.notifyProtectionForEvent(cycle, "Copy Guard 保护已恢复", "保护单已经重新验证有效。", "recovered", "PROTECTION_RECOVERED")
			}
			// If the exchange protection succeeded but the one-shot candidate
			// completion write failed, retry that audit commit from the normal
			// protection poll. Querying ENTRY_PENDING first avoids repeatedly
			// emitting anomalies for already-completed/missing candidates.
			cycleConfig := copyGuardLifecycleConfig(cycle, ti.engine.config)
			if protectiveOrderQuantityMatches(liveCoverageMode, live.Quantity, baseQty, stored.QuantityStep) && cycleConfig != nil && cycleConfig.RiskReentryDecisionMode == "ai_guarded" && cycle.Status == store.CopyGuardFollowingReentry {
				if candidate, candidateErr := ti.store.ReentryAI().GetReentryCandidateByCycle(cycle.ID); candidateErr == nil && candidate.Status == store.ReentryCandidateEntryPending {
					action := "open_long"
					if cycle.Side == "short" {
						action = "open_short"
					}
					ti.enforceAIReentryProtection(&decision.Decision{LeaderPosID: cycle.LeaderPosID, Symbol: cycle.Symbol, Action: action, MarginMode: cycle.MarginMode, EntryPrice: cycle.FollowerEntryPrice, PositionSizeUSD: cycle.FollowerNotional})
				}
			}
			continue
		}
		if state == "canceled" || state == "order_failed" {
			_ = ti.store.CopyTrade().UpdateCopyGuardProtectiveOrderStatus(cycle.ID, state)
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionDegraded, "PROTECTION_DEGRADED", fmt.Errorf("protective stop state=%s", state), coverage, false)
			continue
		}
		if state != "effective" && state != "triggered" && state != "filled" {
			continue
		}
		ti.observeTrustedProtectiveTrigger(cycle, stored, live)
		mapping, mappingErr := ti.store.CopyTrade().GetMapping(ti.traderID, cycle.LeaderPosID)
		if mappingErr != nil && !errors.Is(mappingErr, sql.ErrNoRows) {
			logger.Errorf("[CopyGuard] trader=%s cycle=%d event=STOP_MAPPING_READ_FAILED reason=%v", ti.traderID, cycle.ID, mappingErr)
			continue
		}
		addCount := 0
		if mapping != nil {
			addCount = mapping.AddCount
		}
		leaderPnL, leaderSize := float64(0), float64(0)
		leader := ti.engine.buildLeaderPosMap()[cycle.LeaderPosID]
		if leader != nil {
			leaderPnL, leaderSize = leader.UnrealizedPnL, leader.Size
		}
		begin := store.CopyGuardRiskExitBegin{
			CycleID: cycle.ID, TraderID: ti.traderID, LeaderPosID: cycle.LeaderPosID,
			AttemptNo: cycle.ReentryCount, TriggerPrice: stored.TriggerPrice, Quantity: stored.Quantity,
			AlgoID: stored.AlgoID, TriggerSource: "exchange_hosted", LeaderPnL: leaderPnL,
			LeaderSize: leaderSize, AddCount: addCount,
			Metadata: map[string]interface{}{"state": state, "actual_order_id": live.ActualOrderID},
		}
		if beginErr := ti.establishRiskExitGate(begin); beginErr != nil {
			logger.Errorf("[CopyGuard] trader=%s cycle=%d attempt=%d event=STOP_BEGIN_FAILED reason=%v", ti.traderID, cycle.ID, cycle.ReentryCount, beginErr)
			continue
		}
		// Crash window: the stop ledger may have committed while the local
		// protective-order row was still "live". Detect the already-closed
		// attempt before changing the cycle back to STOP_PENDING_FLAT.
		alreadyRecorded := false
		if attempts, attemptsErr := ti.store.CopyTrade().ListCopyGuardAttempts(cycle.ID); attemptsErr == nil {
			for _, attempt := range attempts {
				if attempt.AttemptNo == cycle.ReentryCount && attempt.Status == "STOPPED" && (attempt.StopAlgoID == "" || attempt.StopAlgoID == stored.AlgoID) {
					alreadyRecorded = true
					break
				}
			}
		}
		if alreadyRecorded {
			_ = ti.store.CopyTrade().UpdateCopyGuardProtectiveOrderStatus(cycle.ID, state)
			_ = ti.store.CopyTrade().UpdateCopyGuardProtectionHealth(cycle.ID, store.CopyGuardProtectionTriggered, 0, "", cycle.FollowerPosID, cycle.EntryOrderID, false)
			continue
		}
		// 保护单触发不等于仓位已归零。先用 fresh 仓位确认，残仓可交易时
		// reduce-only close-all；只有交易所确认 flat 后才允许进入重入观察。
		remain, exists := ti.copyGuardFollowerQuantity(cycle, true)
		if !exists {
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_VERIFY_UNKNOWN", fmt.Errorf("cannot verify follower is flat after protective stop fired"), cycle.ProtectionCoverage, false)
			continue
		}
		if remain > 0 {
			notional := remain * stored.TriggerPrice
			eventType := "STOP_PARTIAL"
			if notional > 0 && notional < MinOrderValue {
				eventType = "STOP_DUST_RESIDUAL"
			}
			partialChanged, partialErr := ti.store.CopyTrade().MarkCopyGuardRiskExitPartial(cycle.ID, cycle.ReentryCount, remain, stored.TriggerPrice,
				map[string]interface{}{"algo_id": stored.AlgoID, "state": state, "classification": eventType, "notional": notional})
			if partialErr != nil {
				logger.Errorf("[CopyGuard] trader=%s cycle=%d event=STOP_PARTIAL_PERSIST_FAILED reason=%v", ti.traderID, cycle.ID, partialErr)
				continue
			}
			if partialChanged {
				ti.notifyProtection(cycle, "Copy Guard 止损后仍有残仓", fmt.Sprintf("保护止损未完全平仓，剩余数量 %.8f（约 %.2f USDT）。系统将有限次执行 reduce-only 市价退出；归零前禁止重入。", remain, notional), fmt.Sprintf("stop_residual_attempt_%d", cycle.ReentryCount))
			}
			if _, ok := ti.executor.(EmergencyPositionCloser); ok && ti.residualCloseTries[cycle.ID] < 3 && (ti.residualCloseLast[cycle.ID].IsZero() || time.Since(ti.residualCloseLast[cycle.ID]) >= 10*time.Second) {
				ti.residualCloseLast[cycle.ID] = time.Now()
				ti.residualCloseTries[cycle.ID]++
				if orderID, closeErr := ti.closeCopyGuardPosition(cycle); closeErr != nil {
					ti.notifyProtection(cycle, "Copy Guard 止损残仓未平", "保护止损部分成交后仍有残仓，自动 reduce-only 平仓失败: "+closeErr.Error(), "stop_residual_failed")
					_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "GUARD_FORCED_EXIT_FAILED", Price: stored.TriggerPrice, Quantity: remain, Metadata: map[string]interface{}{"error": closeErr.Error(), "reason": "partial_stop_residual"}})
				} else {
					_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "FORCED_EXIT", Price: stored.TriggerPrice, Quantity: remain, Metadata: map[string]interface{}{"order_id": orderID, "reason": "partial_stop_residual"}})
				}
			} else if ti.residualCloseTries[cycle.ID] >= 3 && time.Since(ti.residualCloseLast[cycle.ID]) >= unprotectableRecheckDelay {
				// The protective stop is already proven triggered; this is only
				// residual cleanup. Keep STOP_PARTIAL open and retry a bounded
				// cadence until fresh positions prove flat, then the normal stop
				// settlement below records the real protective-stop evidence.
				// Do not route through "unprotectable" handling: that would
				// relabel an actual stop as a protection-establishment failure.
				ti.residualCloseLast[cycle.ID] = time.Now()
				if _, ok := ti.executor.(EmergencyPositionCloser); ok {
					orderID, closeErr := ti.closeCopyGuardPosition(cycle)
					if closeErr != nil {
						ti.notifyProtection(cycle, "Copy Guard 止损残仓持续未平", fmt.Sprintf("保护止损已触发，但残仓 %.8f 在常规重试后仍未退出；系统将按慢速节奏继续 reduce-only 市价平仓。\n错误: %v", remain, closeErr), "stop_residual_exhausted")
						_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "GUARD_FORCED_EXIT_FAILED", Price: stored.TriggerPrice, Quantity: remain, Metadata: map[string]interface{}{"error": closeErr.Error(), "reason": "partial_stop_residual_slow_retry"}})
					} else {
						_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "FORCED_EXIT", Price: stored.TriggerPrice, Quantity: remain, Metadata: map[string]interface{}{"order_id": orderID, "reason": "partial_stop_residual_slow_retry"}})
					}
				}
			}
			continue
		}
		delete(ti.residualCloseLast, cycle.ID)
		delete(ti.residualCloseTries, cycle.ID)
		cycleConfig := copyGuardLifecycleConfig(cycle, ti.engine.config)
		atr := float64(0)
		if cycleConfig != nil && cycleConfig.RiskProtectionMode != store.RiskProtectionModePositionMarginPct {
			atr, _ = market.GetOKXATRWithMaxAge(cycle.Symbol, cycleConfig.RiskATRTimeframe, cycleConfig.RiskATRPeriod, riskATRCacheMaxAge(cycleConfig))
		}
		fillPrice, fee := stored.TriggerPrice, float64(0)
		if live.ActualOrderID != "" {
			if p, ok := ti.executor.(OrderStatusProvider); ok {
				if status, e := p.GetOrderStatus(stored.Symbol, live.ActualOrderID); e == nil {
					fillPrice = getFloatField(status, "avgPrice")
					fee = getFloatField(status, "commission")
					if fillPrice <= 0 {
						fillPrice = stored.TriggerPrice
					}
				}
			}
		}
		move := float64(0)
		if cycle.FollowerEntryPrice > 0 {
			move = (fillPrice - cycle.FollowerEntryPrice) / cycle.FollowerEntryPrice
			if cycle.Side == "short" {
				move = -move
			}
		}
		slippage := cycle.FollowerNotional * math.Abs(fillPrice-stored.TriggerPrice) / stored.TriggerPrice
		stopPnL := cycle.FollowerNotional*move - fee
		finalize := store.CopyGuardRiskExitFinalize{
			CopyGuardRiskExitBegin: begin, ATR: atr, ExitPrice: fillPrice, PnL: stopPnL,
			Fee: fee, Slippage: slippage, ActualOrderID: live.ActualOrderID, VenueState: state,
		}
		if _, recordErr := ti.store.CopyTrade().FinalizeCopyGuardRiskExit(finalize); recordErr != nil {
			logger.Errorf("[CopyGuard] trader=%s cycle=%d attempt=%d event=STOP_PERSIST_FAILED reason=%v", ti.traderID, cycle.ID, cycle.ReentryCount, recordErr)
			ti.notifyProtection(cycle, "Copy Guard 止损状态落库失败", "交易所已触发止损，但本地状态落库失败；系统保留保护单记录并继续重试，归零确认前禁止重入。错误: "+recordErr.Error(), fmt.Sprintf("stop_persist_failed_%d", cycle.ReentryCount))
			continue
		}
		if mode, configuredPct := copyGuardProtectionSettings(cycle, ti.engine.config); mode == store.RiskProtectionModePositionMarginPct {
			metadata := map[string]interface{}{
				"source": "exchange_hosted", "trigger_type": "mark", "algo_id": stored.AlgoID,
				"actual_order_id": live.ActualOrderID, "configured_margin_loss_pct": configuredPct,
				"trigger_price": stored.TriggerPrice, "fill_price": fillPrice,
				"quantity": stored.Quantity, "slippage": slippage, "fee": fee,
			}
			if attempts, attemptsErr := ti.store.CopyTrade().ListCopyGuardAttempts(cycle.ID); attemptsErr == nil {
				for _, attempt := range attempts {
					if attempt.AttemptNo != cycle.ReentryCount {
						continue
					}
					metadata["stop_anchor_entry_price"] = attempt.StopAnchorEntryPrice
					metadata["stop_anchor_leverage"] = attempt.StopAnchorLeverage
					metadata["stop_anchor_initial_margin"] = attempt.StopAnchorInitialMargin
					metadata["stop_anchor_price"] = attempt.StopAnchorPrice
					metadata["current_entry_price"] = attempt.EntryPrice
					metadata["current_quantity"] = attempt.Quantity
					metadata["current_leverage"] = attempt.ActualLeverage
					metadata["current_effective_margin_loss_pct"] = attempt.ExpectedPositionLossPct
					break
				}
			}
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
				CycleID: cycle.ID, TraderID: ti.traderID, Type: "POSITION_MARGIN_STOP_TRIGGERED",
				Price: fillPrice, Quantity: stored.Quantity, Notional: stored.Quantity * fillPrice,
				Fee: fee, PnL: stopPnL, Metadata: metadata,
			})
		}
		// 快照止损时的领航员均价，供重入保守锚点使用（领航员数据不可得时跳过，
		// checkReentryConditions 会退回实时均价）
		if leader != nil && leader.EntryPrice > 0 {
			_ = ti.store.CopyTrade().SnapshotCopyGuardLeaderEntryAtStop(cycle.ID, leader.EntryPrice)
		}
	}
}

func protectionCoverage(protected, position float64) float64 {
	r := protectionRatio(protected, position)
	if r > 1 {
		return 1
	}
	if r < 0 {
		return 0
	}
	return r
}

func protectiveOrderCoverage(coverageMode string, protected, position float64) float64 {
	if coverageMode == trader.ProtectiveStopCoverageCloseAll {
		return 1
	}
	return protectionCoverage(protected, position)
}

func protectiveOrderQuantityMatches(coverageMode string, protected, position, quantityStep float64) bool {
	if coverageMode == trader.ProtectiveStopCoverageCloseAll {
		return true
	}
	return protectionQuantityMatches(protected, position, quantityStep)
}

// auditCopyGuardPositionOwnership compares the exchange position with the
// quantity reconstructed from durable, cycle-bound execution intents. It only
// classifies a mismatch when that ledger is complete and quiescent. Protection
// continues against the real exchange quantity; only evaluation eligibility is
// revoked because mixed ownership makes PnL attribution unknowable.
func (ti *TraderIntegration) auditCopyGuardPositionOwnership(cycle *store.CopyGuardCycle, actualQuantity, quantityStep float64) {
	if ti == nil || ti.store == nil || cycle == nil || actualQuantity < 0 {
		return
	}
	expected, err := ti.store.CopyTrade().GetCopyGuardPositionOwnershipExpectation(cycle.ID)
	if err != nil {
		logger.Warnf("⚠️ [%s] Copy Guard 仓位归属审计读取失败 | cycle=%d: %v", ti.traderID, cycle.ID, err)
		return
	}
	if !expected.Reliable || expected.InFlight {
		return
	}
	// A just-committed fill and the first protection refresh share a transaction
	// boundary but not a process mutex. This short grace avoids declaring an
	// anomaly while the foreground goroutine is about to refresh venue position
	// state; stable external mutations remain visible on later polls.
	if !expected.LastIntentUpdated.IsZero() && time.Since(expected.LastIntentUpdated) < 15*time.Second {
		return
	}
	tolerance := math.Max(quantityStep, math.Max(expected.ExpectedQuantity, actualQuantity)*1e-8)
	if math.Abs(expected.ExpectedQuantity-actualQuantity) <= tolerance+1e-12 {
		return
	}
	changed, markErr := ti.store.CopyTrade().MarkCopyGuardPositionOwnershipAnomaly(
		cycle.ID, ti.traderID, expected.ExpectedQuantity, actualQuantity, tolerance, expected.ContributingIntents,
	)
	if markErr != nil {
		logger.Errorf("❌ [%s] Copy Guard 仓位归属异常持久化失败 | cycle=%d: %v", ti.traderID, cycle.ID, markErr)
		return
	}
	if !changed {
		return
	}
	logger.Errorf("🚨 [%s] Copy Guard 检测到非本程序可解释的仓位变化 | cycle=%d %s %s expected=%.8f actual=%.8f",
		ti.traderID, cycle.ID, cycle.Symbol, cycle.Side, expected.ExpectedQuantity, actualQuantity)
	ti.notifyProtection(cycle, "Copy Guard 检测到执行账户仓位归属异常",
		fmt.Sprintf("%s %s 的实际仓位 %.8f 无法由本程序成交记录 %.8f 解释。跟单和全仓保护继续运行，但本周期不再进入策略评分；请勿手工或由其他程序操作该执行账户。", cycle.Symbol, cycle.Side, actualQuantity, expected.ExpectedQuantity),
		fmt.Sprintf("position_ownership_anomaly_%d", cycle.ID))
}

func protectionRatio(protected, position float64) float64 {
	if position <= 0 {
		return 0
	}
	return protected / position
}

// protectionQuantityMatches accepts the exchange rounding difference of one
// base-quantity lot. New v7 orders persist lotSz*ctVal as quantityStep so this
// remains deterministic after restart. Old rows have step=0 and retain the
// legacy 0.1% tolerance until their protection is next rebuilt.
func protectionQuantityMatches(protected, position, quantityStep float64) bool {
	if protected <= 0 || position <= 0 {
		return false
	}
	tolerance := quantityStep
	if tolerance <= 0 {
		tolerance = math.Max(position*0.001, 1e-8)
	}
	epsilon := math.Max(math.Max(math.Abs(protected), math.Abs(position))*1e-12, 1e-12)
	return math.Abs(protected-position) <= tolerance+epsilon
}

func protectionRetryDelay(retries int) time.Duration {
	delays := []time.Duration{0, time.Second, 3 * time.Second, 10 * time.Second, 30 * time.Second}
	if retries < len(delays) {
		return delays[retries]
	}
	return time.Minute
}

// protectiveQueryFailureThreshold: consecutive protective-stop lookup failures
// (3s poll → ~9s) tolerated before the cycle is flagged UNKNOWN.
const protectiveQueryFailureThreshold = 3

// protectionMissingEscalationAfter: when a position has lacked full protection
// for this long, send one escalated alert per cycle (automatic retries keep
// running; this is the safety valve replacing silent indefinite retrying).
const protectionMissingEscalationAfter = 10 * time.Minute

// protectionRetryMaxAttempts (v5): 重试退避封顶。PENDING/DEGRADED（确认无有效
// 保护）连续重试到此次数后不再无限重挂，转入 GUARD_UNPROTECTABLE 处置：
// 普通跟单按 warn/close 配置，AI 重入始终强制离场。周期 65/66 曾在保护单
// 反复被拒时空转 110 次重试、仓位全程裸跑，这里是对应的结构性修复。
// UNKNOWN（状态未知，可能已有保护）不受封顶影响——状态未知时强制平仓
// 比裸跑更危险。
const protectionRetryMaxAttempts = 10

// unprotectableRecheckDelay limits retries while a forced exit or protection
// terminal state is still being reconciled.
const unprotectableRecheckDelay = 5 * time.Minute

const (
	// protectionRearmWindow / protectionRearmWindowMax bound how many times one
	// cycle may re-arm its protective stop before the chain is treated as
	// oscillating rather than recovering. protection_retries deliberately resets on
	// a healthy status (so unrelated transient faults cannot accumulate into a
	// forced exit), which leaves "arm succeeds → verification fails → arm again"
	// running at poll cadence forever. Production spent 38 minutes at 3s intervals
	// this way, writing ~110k events.
	protectionRearmWindow    = 10 * time.Minute
	protectionRearmWindowMax = 12

	// protectionRearmThrottleDelay is the cadence adopted once oscillation is
	// detected. Retrying continues (the position may still be under-protected) but
	// slowly, and the operator is told once instead of every poll.
	protectionRearmThrottleDelay = 5 * time.Minute
)

// noteProtectionRearm records one re-arm for the cycle and reports whether the
// cycle is now in the throttled (slow) cadence. Alerting happens exactly once per
// window, on the transition into throttling.
func (ti *TraderIntegration) noteProtectionRearm(cycle *store.CopyGuardCycle) bool {
	if cycle == nil {
		return false
	}
	now := time.Now()
	tracker := ti.protectionRearms[cycle.ID]
	if tracker == nil || now.Sub(tracker.windowStart) >= protectionRearmWindow {
		ti.protectionRearms[cycle.ID] = &protectionRearmTracker{windowStart: now, count: 1}
		// Bound the map across long uptimes; closed cycles never come back.
		if len(ti.protectionRearms) > 512 {
			for id, t := range ti.protectionRearms {
				if now.Sub(t.windowStart) >= 2*protectionRearmWindow {
					delete(ti.protectionRearms, id)
				}
			}
		}
		return false
	}
	tracker.count++
	if tracker.count < protectionRearmWindowMax {
		return false
	}
	if !tracker.throttled {
		tracker.throttled = true
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "PROTECTION_RETRY_THROTTLED", Metadata: map[string]interface{}{"rearms": tracker.count, "window_minutes": protectionRearmWindow.Minutes(), "next_interval_minutes": protectionRearmThrottleDelay.Minutes(), "protection_status": cycle.ProtectionStatus, "last_error": cycle.ProtectionError}})
		logger.Warnf("⚠️ [%s] Copy Guard 保护单重挂震荡，转入慢速重试 | cycle=%d rearms=%d/%.0fmin status=%s err=%s",
			ti.traderID, cycle.ID, tracker.count, protectionRearmWindow.Minutes(), cycle.ProtectionStatus, cycle.ProtectionError)
		ti.notifyProtectionForEvent(cycle, "Copy Guard 保护单反复重挂",
			fmt.Sprintf("该仓位的止损保护在 %.0f 分钟内重挂了 %d 次仍未稳定验证，系统已转为每 %.0f 分钟重试一次以停止刷屏。\n保护状态尚未稳定验证，建议人工核对交易所仓位、止损单及其数量。\n当前状态: %s\n最近错误: %s",
				protectionRearmWindow.Minutes(), tracker.count, protectionRearmThrottleDelay.Minutes(), cycle.ProtectionStatus, cycle.ProtectionError),
			"rearm_throttled", "PROTECTION_RETRY_THROTTLED")
	}
	return true
}

// protectionRearmThrottled reports whether the cycle is currently in the slow
// cadence, without recording a new re-arm.
func (ti *TraderIntegration) protectionRearmThrottled(cycleID int64) bool {
	tracker := ti.protectionRearms[cycleID]
	if tracker == nil || time.Since(tracker.windowStart) >= protectionRearmWindow {
		return false
	}
	return tracker.throttled
}

func (ti *TraderIntegration) retryDegradedV4Protections() {
	if ti.engine == nil || ti.engine.config == nil {
		return
	}
	cycles, err := ti.store.CopyTrade().ListOpenCopyGuardCycles(ti.traderID)
	if err != nil {
		return
	}
	for _, cycle := range cycles {
		if cycle.Status != store.CopyGuardFollowing && cycle.Status != store.CopyGuardFollowingReentry {
			continue
		}
		switch cycle.ProtectionStatus {
		case store.CopyGuardProtectionPending, store.CopyGuardProtectionUnknown, store.CopyGuardProtectionDegraded, store.CopyGuardProtectionUnprotectable, store.CopyGuardProtectionUnprotectedWarning, store.CopyGuardProtectionForcedExitPending, store.CopyGuardProtectionFlatReconciling:
		default:
			continue
		}
		if ti.confirmCopyGuardFollowerAbsent(cycle) {
			continue
		}
		if cycle.ProtectionMissingAt != nil && time.Since(*cycle.ProtectionMissingAt) >= protectionMissingEscalationAfter {
			ti.notifyProtection(cycle, "Copy Guard 保护缺失超时", fmt.Sprintf("该仓位已连续 %.0f 分钟没有完整有效的止损保护，系统仍在自动重试。\n建议人工检查执行交易所，必要时手动挂止损或平仓。\n当前状态: %s\n最近错误: %s", time.Since(*cycle.ProtectionMissingAt).Minutes(), cycle.ProtectionStatus, cycle.ProtectionError), "missing_escalation")
		}
		retryDelay := protectionRetryDelay(cycle.ProtectionRetries)
		if cycle.ProtectionStatus == store.CopyGuardProtectionUnprotectable ||
			cycle.ProtectionStatus == store.CopyGuardProtectionUnprotectedWarning ||
			cycle.ProtectionStatus == store.CopyGuardProtectionForcedExitPending {
			retryDelay = unprotectableRecheckDelay
		} else if ti.protectionRearmThrottled(cycle.ID) && retryDelay < protectionRearmThrottleDelay {
			// Oscillating cycle: keep retrying, but stop doing it at poll cadence.
			retryDelay = protectionRearmThrottleDelay
		}
		if cycle.ProtectionLastRetryAt != nil && time.Since(*cycle.ProtectionLastRetryAt) < retryDelay {
			continue
		}
		recordRetryEvent := ti.shouldRecordProtectionEvent(cycle.ID, "PROTECTION_RETRY", cycle.ProtectionStatus+"|"+cycle.ProtectionError)
		claimed, claimErr := ti.store.CopyTrade().BeginCopyGuardProtectionRetry(cycle, retryDelay, recordRetryEvent)
		if claimErr != nil {
			logger.Errorf("❌ [%s] failed to persist Copy Guard protection retry: %v", ti.traderID, claimErr)
			continue
		}
		if !claimed {
			continue
		}
		if cycle.ProtectionStatus == store.CopyGuardProtectionForcedExitPending {
			remaining, known := ti.copyGuardFollowerQuantity(cycle, true)
			if known && remaining <= 1e-12 {
				ti.finalizeUnprotectedMarketExit(cycle, cycle.ProtectionError)
				continue
			}
			detail := "fresh follower position is unavailable"
			if known {
				detail = fmt.Sprintf("follower position still has %.8f remaining", remaining)
			}
			ti.handleUnprotectableCycle(cycle, fmt.Errorf("forced exit pending: %s", detail), true)
			continue
		}
		// v5 重试退避封顶：确认无有效保护且重试用尽 → GUARD_UNPROTECTABLE 处置
		if cycle.ProtectionRetries >= protectionRetryMaxAttempts &&
			(cycle.ProtectionStatus == store.CopyGuardProtectionPending || cycle.ProtectionStatus == store.CopyGuardProtectionDegraded) {
			ti.handleUnprotectableCycle(cycle,
				fmt.Errorf("%w (%d attempts): %s", errUnprotectableRetriesExhausted, cycle.ProtectionRetries, cycle.ProtectionError),
				requiresUnprotectedForcedExit(cycle))
			continue
		}
		ti.noteProtectionRearm(cycle)
		action := "open_long"
		if cycle.Side == "short" {
			action = "open_short"
		}
		dec := &decision.Decision{Symbol: cycle.Symbol, Action: action, LeaderPosID: cycle.LeaderPosID, MarginMode: cycle.MarginMode, EntryPrice: cycle.LeaderEntryPrice, Reasoning: "Copy Guard protection retry"}
		ti.queueProtectionRefresh(dec)
	}
}

func requiresUnprotectedForcedExit(cycle *store.CopyGuardCycle) bool {
	return cycle != nil &&
		(cycle.Status == store.CopyGuardFollowingReentry || cycle.ReentryCount > 0)
}

// Unprotectable causes carry a machine-readable reason so operators can tell
// the three failure modes apart in events and alerts. They mean very different
// things: a structural-noise position is one the risk policy deliberately
// declines to protect, while retry exhaustion is an execution fault worth
// investigating. Without the distinction every GUARD_UNPROTECTABLE looks like
// the same incident.
//
// The reason travels wrapped inside the cause rather than as a parameter, so
// the ~14 existing call sites that have no specific reason keep compiling and
// simply report UNSPECIFIED.
var (
	errUnprotectableStructuralNoise   = errors.New("stop distance falls inside the market noise band")
	errUnprotectableLiquidationBuffer = errors.New("stop price sits inside the liquidation safety buffer")
	errUnprotectableRetriesExhausted  = errors.New("protection retries exhausted")
	errUnprotectableStopCrossed       = errors.New("stop trigger is already crossed by the market")
)

func unprotectableReason(cause error) string {
	switch {
	case errors.Is(cause, errUnprotectableStructuralNoise):
		return "STRUCTURAL_NOISE"
	case errors.Is(cause, errUnprotectableLiquidationBuffer):
		return "LIQUIDATION_BUFFER"
	case errors.Is(cause, errUnprotectableRetriesExhausted):
		return "RETRIES_EXHAUSTED"
	case errors.Is(cause, errUnprotectableStopCrossed):
		return "STOP_ALREADY_CROSSED"
	default:
		return "UNSPECIFIED"
	}
}

// cycleFullyProtected reports whether a live protective stop currently covers
// the whole position. CLAMPED counts as protected: the trigger is tighter than
// the policy would like, but it exists and will fire.
func cycleFullyProtected(cycle *store.CopyGuardCycle) bool {
	if cycle == nil {
		return false
	}
	return (cycle.ProtectionStatus == store.CopyGuardProtectionVerified ||
		cycle.ProtectionStatus == store.CopyGuardProtectionClamped) &&
		cycle.ProtectionCoverage >= 0.999
}

// cycleProtectionVerdictReached reports whether Copy Guard has already decided
// how to handle a position it cannot protect. These three states are policy
// outcomes, not gaps: UNPROTECTED_WARNING is the user-configured "keep
// following the leader under an alert" disposition, and FORCED_EXIT_PENDING
// already has an exit in flight. Any other subsystem that force-closes such a
// position is overriding a decision the risk policy deliberately made.
func cycleProtectionVerdictReached(cycle *store.CopyGuardCycle) bool {
	if cycle == nil {
		return false
	}
	switch cycle.ProtectionStatus {
	case store.CopyGuardProtectionUnprotectedWarning,
		store.CopyGuardProtectionUnprotectable,
		store.CopyGuardProtectionForcedExitPending:
		return true
	}
	return false
}

// handlePositionMarginStopCrossed handles the narrow race where the immutable
// trigger (or a liquidation-safety tightening) is already crossed before the
// venue can arm/amend it. This is a real policy stop, not an "unprotectable"
// configuration failure: exit is idempotent, then the normal stopped_by_risk
// lifecycle suppresses all signals until the leader fully closes.
func (ti *TraderIntegration) handlePositionMarginStopCrossed(dec *decision.Decision, cycle *store.CopyGuardCycle, side string, quantity, currentPrice float64, evaluation *PositionMarginStopEvaluation) {
	if !ti.copyGuardOwnsPosition(cycle) {
		return
	}
	if dec == nil || cycle == nil || evaluation == nil {
		return
	}
	// Install the submission gate before any best-effort audit or mapping read.
	_ = ti.establishRiskExitGate(store.CopyGuardRiskExitBegin{
		CycleID: cycle.ID, TraderID: ti.traderID, LeaderPosID: cycle.LeaderPosID,
		AttemptNo: cycle.ReentryCount, TriggerPrice: evaluation.StopPrice, Quantity: quantity,
		TriggerSource: "verified_mark_crossing", Metadata: map[string]interface{}{"mark_price": currentPrice},
	})
	reason := fmt.Sprintf("fixed position-margin stop %.8f crossed by mark %.8f", evaluation.StopPrice, currentPrice)
	key := fmt.Sprintf("%d|%d", cycle.ReentryCount, protectionSignatureBucket(evaluation.StopPrice))
	if ti.shouldRecordProtectionEvent(cycle.ID, "POSITION_MARGIN_STOP_TRIGGERED", key) {
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
			CycleID: cycle.ID, TraderID: ti.traderID, Type: "POSITION_MARGIN_STOP_TRIGGERED",
			Price: currentPrice, Quantity: quantity, Notional: currentPrice * quantity,
			Metadata: map[string]interface{}{
				"attempt_no": cycle.ReentryCount, "stop_price": evaluation.StopPrice,
				"current_effective_margin_loss_pct": evaluation.CurrentEffectiveMarginLossPct,
				"current_risk_usd":                  evaluation.CurrentRiskUSD, "clamped": evaluation.Clamped,
				"trigger_type": "mark", "reason": reason,
			},
		})
	}
	leaderPnL, leaderSize, addCount := float64(0), float64(0), 0
	if ti.engine != nil {
		if leader := ti.engine.buildLeaderPosMap()[cycle.LeaderPosID]; leader != nil {
			leaderPnL, leaderSize = leader.UnrealizedPnL, leader.Size
		}
	}
	if mapping, mappingErr := ti.store.CopyTrade().GetMapping(ti.traderID, cycle.LeaderPosID); mappingErr == nil && mapping != nil {
		addCount = mapping.AddCount
	}
	begin := store.CopyGuardRiskExitBegin{
		CycleID: cycle.ID, TraderID: ti.traderID, LeaderPosID: cycle.LeaderPosID,
		AttemptNo: cycle.ReentryCount, TriggerPrice: evaluation.StopPrice, Quantity: quantity,
		TriggerSource: "verified_mark_crossing", LeaderPnL: leaderPnL, LeaderSize: leaderSize,
		AddCount: addCount, Metadata: map[string]interface{}{"mark_price": currentPrice, "reason": reason},
	}
	if err := ti.establishRiskExitGate(begin); err != nil {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "POSITION_MARGIN_STOP_BEGIN_FAILED", err, cycle.ProtectionCoverage, true)
		ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "POSITION_MARGIN_STOP_BEGIN_PENDING", reason)
		return
	}
	_, ok := ti.executor.(EmergencyPositionCloser)
	if !ok {
		err := fmt.Errorf("executor cannot market-close an already-crossed fixed stop")
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "POSITION_MARGIN_STOP_EXIT_FAILED", err, cycle.ProtectionCoverage, true)
		return
	}
	orderID, err := ti.closeCopyGuardPosition(cycle)
	if err != nil && !ti.isBenignCloseError(&decision.Decision{Action: "close_" + side, Symbol: cycle.Symbol, MarginMode: cycle.MarginMode}, err) {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "POSITION_MARGIN_STOP_EXIT_FAILED", err, cycle.ProtectionCoverage, true)
		return
	}
	if orderID != "" {
		_ = ti.store.CopyTrade().UpdateCopyGuardAttemptIdentity(cycle.ID, cycle.ReentryCount, "", "", orderID)
	}
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "POSITION_MARGIN_STOP_EXIT_SUBMITTED", Price: currentPrice, Quantity: quantity, Metadata: map[string]interface{}{"order_id": orderID, "stop_price": evaluation.StopPrice, "reason": reason}})
	remaining, known := ti.copyGuardFollowerQuantity(cycle, true)
	if !known || remaining > 1e-12 {
		ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "POSITION_MARGIN_STOP_PENDING_FLAT", reason)
		return
	}
	if !ti.finalizePositionMarginStopExit(cycle, currentPrice) {
		ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "POSITION_MARGIN_STOP_FINALIZE_PENDING", reason)
		return
	}
	ti.transitionExecutionIntent(dec, store.ExecutionIntentFilled, "POSITION_MARGIN_STOP_FLAT_CONFIRMED", reason)
}

// reconcilePositionMarginStopPendingExits closes the acknowledgement gap of a
// reduce-only market exit. A submission is not proof of a fill, and the process
// may restart while the exchange is still settling it. Fixed-stop cycles remain
// durably pending until a fresh position read proves flat and stale protection
// has been canceled; residual quantity is retried at a bounded cadence.
func (ti *TraderIntegration) reconcilePositionMarginStopPendingExits() {
	ti.protectionMu.Lock()
	defer ti.protectionMu.Unlock()

	cycles, err := ti.store.CopyTrade().ListOpenCopyGuardCycles(ti.traderID)
	if err != nil {
		return
	}
	for _, cycle := range cycles {
		mode, _ := copyGuardProtectionSettings(cycle, ti.engine.config)
		if (mode != store.RiskProtectionModePositionMarginPct && !copyGuardLifecycleConfig(cycle, ti.engine.config).RiskLiquidationGuardEnabled) ||
			(cycle.Status != store.CopyGuardStopPendingFlat && cycle.Status != store.CopyGuardStopPartial) {
			continue
		}
		remaining, known := ti.copyGuardFollowerQuantity(cycle, true)
		if !known {
			if ti.shouldRecordProtectionEvent(cycle.ID, "POSITION_MARGIN_STOP_FLAT_UNKNOWN", cycle.FollowerPosID) {
				ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "POSITION_MARGIN_STOP_FLAT_UNKNOWN", fmt.Errorf("fresh follower position cannot be attributed"), cycle.ProtectionCoverage, false)
			}
			continue
		}
		markPrice, _ := ti.fixedStopReferencePrice(cycle.Symbol, 0)
		if remaining <= 1e-12 {
			if ti.finalizePositionMarginStopExit(cycle, markPrice) {
				delete(ti.residualCloseLast, cycle.ID)
				delete(ti.residualCloseTries, cycle.ID)
			}
			continue
		}
		_, _ = ti.store.CopyTrade().MarkCopyGuardRiskExitPartial(cycle.ID, cycle.ReentryCount, remaining, markPrice,
			map[string]interface{}{"trigger_source": "verified_mark_crossing", "phase": "residual_reconcile"})
		if last := ti.residualCloseLast[cycle.ID]; !last.IsZero() && time.Since(last) < 10*time.Second {
			continue
		}
		ti.residualCloseLast[cycle.ID] = time.Now()
		ti.residualCloseTries[cycle.ID]++
		_, ok := ti.executor.(EmergencyPositionCloser)
		if !ok {
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "POSITION_MARGIN_STOP_EXIT_FAILED", fmt.Errorf("executor cannot market-close fixed-stop residual"), cycle.ProtectionCoverage, false)
			continue
		}
		orderID, closeErr := ti.closeCopyGuardPosition(cycle)
		if closeErr != nil && !ti.isBenignCloseError(&decision.Decision{Action: "close_" + cycle.Side, Symbol: cycle.Symbol, MarginMode: cycle.MarginMode}, closeErr) {
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "POSITION_MARGIN_STOP_EXIT_FAILED", closeErr, cycle.ProtectionCoverage, true)
			continue
		}
		if orderID != "" {
			_ = ti.store.CopyTrade().UpdateCopyGuardAttemptIdentity(cycle.ID, cycle.ReentryCount, "", "", orderID)
		}
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
			CycleID: cycle.ID, TraderID: ti.traderID, Type: "POSITION_MARGIN_STOP_RESIDUAL_EXIT_SUBMITTED",
			Price: markPrice, Quantity: remaining, Notional: markPrice * remaining,
			Metadata: map[string]interface{}{"order_id": orderID, "attempt": ti.residualCloseTries[cycle.ID], "remaining_quantity": remaining},
		})
	}
}

// positionMarginAnchorInitializationAllowed is the crash/retry boundary for a
// missing immutable anchor. A later add, reduce or catch-up must never promote
// the then-current weighted average into a counterfeit first fill. Recovered
// initial executions have no CopyTradeAction, so the durable mapping counters
// are the secondary proof that no position transition has happened yet.
func positionMarginAnchorInitializationAllowed(dec *decision.Decision, mapping *store.CopyTradePositionMapping, reentryCount int) bool {
	if dec == nil || mapping == nil || dec.ExecutionIntentID <= 0 || reentryCount != 0 ||
		(dec.Action != "open_long" && dec.Action != "open_short") ||
		mapping.Status != store.MappingStatusActive || mapping.AddCount != 0 || mapping.ReduceCount != 0 {
		return false
	}
	action := strings.ToLower(strings.TrimSpace(dec.CopyTradeAction))
	switch action {
	case "open":
		return true
	case "add", "reduce", "catchup", "ai_reentry", "protection_reprice":
		return false
	case "":
		return !strings.Contains(strings.ToLower(dec.Reasoning), "add") &&
			!strings.Contains(strings.ToLower(dec.Reasoning), "reduce") &&
			!strings.Contains(strings.ToLower(dec.Reasoning), "reentry")
	default:
		return false
	}
}

func (ti *TraderIntegration) checkpointPositionMarginShadowMark(cycleID int64, effectiveStop, markPrice float64, force bool) (bool, error) {
	if ti == nil || ti.store == nil || cycleID <= 0 || effectiveStop <= 0 || markPrice <= 0 {
		return false, nil
	}
	now := time.Now().UTC()
	ti.shadowMarkMu.Lock()
	defer ti.shadowMarkMu.Unlock()
	if ti.shadowMarks == nil {
		ti.shadowMarks = make(map[int64]*shadowMarkAccumulator)
	}
	acc := ti.shadowMarks[cycleID]
	if acc == nil {
		acc = &shadowMarkAccumulator{bucketAt: now.Truncate(time.Minute), firstObservedAt: now}
		ti.shadowMarks[cycleID] = acc
	}
	if !acc.lastObservedAt.IsZero() {
		delta := now.Sub(acc.lastObservedAt).Seconds()
		if delta > 0 {
			if delta <= 15 {
				acc.coveredSeconds += delta
			} else {
				acc.gapSeconds += delta
			}
		}
	}
	acc.lastObservedAt = now
	if acc.observationCount > 0 {
		acc.minimumMark = math.Min(acc.minimumMark, markPrice)
		acc.maximumMark = math.Max(acc.maximumMark, markPrice)
	} else {
		acc.minimumMark, acc.maximumMark = markPrice, markPrice
	}
	acc.lastMark = markPrice
	acc.observationCount++
	if !force && now.Sub(acc.firstObservedAt) < time.Minute {
		return false, nil
	}
	return ti.persistPositionMarginShadowAccumulatorLocked(cycleID, effectiveStop, acc)
}

// persistPositionMarginShadowAccumulatorLocked writes one minute/event bucket.
// The caller holds shadowMarkMu across the database commit so a concurrent
// lifecycle close cannot discard observations appended during the flush.
func (ti *TraderIntegration) persistPositionMarginShadowAccumulatorLocked(cycleID int64, effectiveStop float64, acc *shadowMarkAccumulator) (bool, error) {
	if acc == nil || acc.observationCount <= 0 {
		return false, nil
	}
	cp := store.CopyGuardShadowMarkCheckpoint{
		Key:      fmt.Sprintf("live:%d:%d:%d", acc.firstObservedAt.UnixNano(), acc.lastObservedAt.UnixNano(), acc.observationCount),
		BucketAt: acc.bucketAt, MinimumMark: acc.minimumMark, MaximumMark: acc.maximumMark,
		LastMark: acc.lastMark, ObservationCount: acc.observationCount,
		CoveredSeconds: acc.coveredSeconds, GapSeconds: acc.gapSeconds,
		ObservedAt: acc.lastObservedAt, Source: "LIVE_MARK",
	}
	crossed, err := ti.store.CopyTrade().CheckpointCopyGuardPositionMarginShadowV2(cycleID, cp, effectiveStop)
	if err == nil && ti.shadowMarks[cycleID] == acc {
		// Preserve the last covered instant across minute/event buckets. Dropping
		// the accumulator here made the interval to the next live sample vanish
		// from both covered_seconds and gap_seconds, which could overstate mark
		// coverage after every flush.
		ti.shadowMarks[cycleID] = &shadowMarkAccumulator{
			bucketAt:        acc.lastObservedAt.Truncate(time.Minute),
			firstObservedAt: acc.lastObservedAt,
			lastObservedAt:  acc.lastObservedAt,
		}
	}
	return crossed, err
}

func (ti *TraderIntegration) flushPositionMarginShadowMarks(cycleID int64, effectiveStop float64) error {
	if ti == nil || ti.store == nil || cycleID <= 0 || effectiveStop <= 0 {
		return nil
	}
	ti.shadowMarkMu.Lock()
	defer ti.shadowMarkMu.Unlock()
	_, err := ti.persistPositionMarginShadowAccumulatorLocked(cycleID, effectiveStop, ti.shadowMarks[cycleID])
	return err
}

// finalizeCopyGuardPositionMarginShadow is the lifecycle-event checkpoint. It
// persists the incomplete current minute before the v2 ledger is frozen, then
// delegates to the existing idempotent v1/v2 finalizer.
func (ti *TraderIntegration) finalizeCopyGuardPositionMarginShadow(cycleID int64, closePrice float64) error {
	if !store.CopyGuardShadowRuntimeEnabled {
		return nil
	}
	if ti == nil || ti.store == nil {
		return fmt.Errorf("copy guard store is unavailable")
	}
	if shadow, err := ti.store.CopyTrade().GetCopyGuardPositionMarginShadowV2(cycleID); err == nil {
		if flushErr := ti.flushPositionMarginShadowMarks(cycleID, shadow.EffectiveStopPrice); flushErr != nil {
			return flushErr
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	err := ti.store.CopyTrade().FinalizeCopyGuardPositionMarginShadow(cycleID, closePrice)
	if err == nil {
		ti.shadowMarkMu.Lock()
		delete(ti.shadowMarks, cycleID)
		ti.shadowMarkMu.Unlock()
	}
	return err
}

func (ti *TraderIntegration) seedPositionMarginShadowMarkClock(cycleID int64, previous time.Time) {
	if previous.IsZero() {
		return
	}
	now := time.Now().UTC()
	ti.shadowMarkMu.Lock()
	defer ti.shadowMarkMu.Unlock()
	if ti.shadowMarks == nil {
		ti.shadowMarks = make(map[int64]*shadowMarkAccumulator)
	}
	if ti.shadowMarks[cycleID] == nil {
		ti.shadowMarks[cycleID] = &shadowMarkAccumulator{
			bucketAt: now.Truncate(time.Minute), firstObservedAt: now,
			lastObservedAt: previous.UTC(),
		}
	}
}

func (ti *TraderIntegration) resetPositionMarginShadowMarkClock(cycleID int64, previous time.Time) {
	if previous.IsZero() {
		return
	}
	now := time.Now().UTC()
	ti.shadowMarkMu.Lock()
	defer ti.shadowMarkMu.Unlock()
	if ti.shadowMarks == nil {
		ti.shadowMarks = make(map[int64]*shadowMarkAccumulator)
	}
	// Completed history is authoritative for the overlap accumulated since a
	// restart. Discard that in-memory overlap and continue from the last repaired
	// candle so coverage seconds cannot be double-counted.
	ti.shadowMarks[cycleID] = &shadowMarkAccumulator{
		bucketAt: now.Truncate(time.Minute), firstObservedAt: now,
		lastObservedAt: previous.UTC(),
	}
}

// backfillPositionMarginShadowMarks repairs restart/disconnect gaps with the
// execution venue's completed one-minute mark candles. It returns the latest
// covered instant so the next live sample accounts only for any still-missing
// tail. Failed or incomplete history remains an explicit gap and therefore
// cannot satisfy the 95% promotion gate.
func (ti *TraderIntegration) backfillPositionMarginShadowMarks(cycle *store.CopyGuardCycle, shadow *store.CopyGuardPositionMarginShadowV2, effectiveStop float64) (bool, time.Time) {
	if cycle == nil || shadow == nil {
		return false, time.Time{}
	}
	resumeAt := cycle.OpenedAt.UTC()
	if shadow.LastMarkAt != nil {
		resumeAt = shadow.LastMarkAt.UTC()
	}
	if resumeAt.IsZero() {
		return false, time.Time{}
	}
	now := time.Now().UTC()
	if now.Sub(resumeAt) <= 75*time.Second {
		return false, resumeAt
	}
	provider, ok := ti.executor.(trader.MarkPriceHistoryProvider)
	if !ok {
		return false, resumeAt
	}
	candles, err := provider.GetMarkPriceHistory(cycle.Symbol, resumeAt, now)
	if err != nil {
		logger.Warnf("⚠️ [%s] 80%% 影子 mark 历史补洞失败 | cycle=%d: %v", ti.traderID, cycle.ID, err)
		return false, resumeAt
	}
	crossedAny := false
	cursor := resumeAt
	for _, candle := range candles {
		start, end := candle.OpenTime.UTC(), candle.CloseTime.UTC()
		if start.Before(resumeAt) {
			start = resumeAt
		}
		if end.After(now) {
			end = now
		}
		if !start.Before(end) || candle.Low <= 0 || candle.High <= 0 || candle.Close <= 0 {
			continue
		}
		gap := float64(0)
		if start.After(cursor) {
			gap = start.Sub(cursor).Seconds()
		}
		cp := store.CopyGuardShadowMarkCheckpoint{
			Key:      fmt.Sprintf("history:%d", candle.OpenTime.UTC().UnixMilli()),
			BucketAt: candle.OpenTime.UTC().Truncate(time.Minute), MinimumMark: candle.Low,
			MaximumMark: candle.High, LastMark: candle.Close, ObservationCount: 1,
			CoveredSeconds: end.Sub(start).Seconds(), GapSeconds: gap,
			ObservedAt: end, Source: "HISTORY_MARK_1M",
		}
		crossed, checkpointErr := ti.store.CopyTrade().CheckpointCopyGuardPositionMarginShadowV2(cycle.ID, cp, effectiveStop)
		if checkpointErr != nil {
			logger.Warnf("⚠️ [%s] 80%% 影子 mark 补洞落库失败 | cycle=%d: %v", ti.traderID, cycle.ID, checkpointErr)
			return crossedAny, cursor
		}
		crossedAny = crossedAny || crossed
		if end.After(cursor) {
			cursor = end
		}
	}
	return crossedAny, cursor
}

func (ti *TraderIntegration) syncPositionMarginStopShadow(dec *decision.Decision, cycle *store.CopyGuardCycle, side SideType, entryPrice, quantity float64, leverage int, tickSize, quantityStep, positionMarkPrice float64) {
	if !store.CopyGuardShadowRuntimeEnabled {
		return
	}
	if dec == nil || cycle == nil || side == "" || entryPrice <= 0 || quantity <= 0 || leverage <= 0 || tickSize <= 0 || quantityStep <= 0 {
		return
	}
	existing, existingErr := ti.store.CopyTrade().GetCopyGuardPositionMarginShadow(cycle.ID)
	if existingErr != nil && !errors.Is(existingErr, sql.ErrNoRows) {
		logger.Warnf("⚠️ [%s] 读取 80%% 影子止损失败 | cycle=%d: %v", ti.traderID, cycle.ID, existingErr)
		return
	}
	if errors.Is(existingErr, sql.ErrNoRows) {
		mapping, mappingErr := ti.store.CopyTrade().GetMapping(ti.traderID, cycle.LeaderPosID)
		if mappingErr != nil || cycle.InitialIntentID <= 0 || dec.ExecutionIntentID != cycle.InitialIntentID ||
			!positionMarginAnchorInitializationAllowed(dec, mapping, cycle.ReentryCount) {
			// An old/recovered ATR lifecycle has no trustworthy first follower
			// fill. Starting from a later weighted average would manufacture a
			// false "first-entry" backtest, so leave it explicitly unscored.
			return
		}
		plan, planErr := BuildPositionMarginStopAnchor(side, entryPrice, quantity, float64(leverage), store.DefaultRiskPositionMarginStopPct, tickSize)
		if planErr != nil {
			logger.Warnf("⚠️ [%s] 生成 80%% 影子止损失败 | cycle=%d: %v", ti.traderID, cycle.ID, planErr)
			return
		}
		createdShadow, created, createErr := ti.store.CopyTrade().InitializeCopyGuardPositionMarginShadow(&store.CopyGuardPositionMarginShadow{
			CycleID: cycle.ID, TraderID: ti.traderID, Side: string(side),
			AnchorEntryPrice: plan.EntryPrice, AnchorLeverage: plan.Leverage,
			AnchorInitialMargin: plan.InitialMargin, AnchorStopPrice: plan.StopPrice,
			ConfiguredMarginLossPct: plan.ConfiguredMarginLossPct,
			PriceTickSize:           tickSize, QuantityStep: quantityStep,
			InitialQuantity: quantity, CurrentEntryPrice: entryPrice,
			CurrentQuantity: quantity, CurrentLeverage: float64(leverage),
			EffectiveStopPrice: plan.StopPrice, LastLeaderSize: dec.LeaderPosSize,
		})
		if createErr != nil {
			logger.Warnf("⚠️ [%s] 固化 80%% 影子止损失败 | cycle=%d: %v", ti.traderID, cycle.ID, createErr)
			return
		}
		existing = createdShadow
		if created {
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
				CycleID: cycle.ID, TraderID: ti.traderID, Type: "SHADOW_POSITION_MARGIN_ANCHOR_FROZEN",
				Price: plan.StopPrice, Quantity: quantity, Notional: entryPrice * quantity,
				Metadata: map[string]interface{}{
					"policy":             store.CopyGuardShadowFirstEntryPositionMargin80,
					"anchor_entry_price": plan.EntryPrice, "anchor_leverage": plan.Leverage,
					"anchor_initial_margin": plan.InitialMargin, "anchor_stop_price": plan.StopPrice,
					"configured_margin_loss_pct": plan.ConfiguredMarginLossPct,
					"orders_placed":              false, "fees_funding_slippage_excluded": true,
				},
			})
		}
	}
	if existing == nil || existing.Status != store.CopyGuardPositionMarginShadowActive {
		return
	}
	if _, v2Err := ti.store.CopyTrade().GetCopyGuardPositionMarginShadowV2(cycle.ID); errors.Is(v2Err, sql.ErrNoRows) {
		mapping, mappingErr := ti.store.CopyTrade().GetMapping(ti.traderID, cycle.LeaderPosID)
		if mappingErr == nil && cycle.InitialIntentID > 0 && dec.ExecutionIntentID == cycle.InitialIntentID &&
			positionMarginAnchorInitializationAllowed(dec, mapping, cycle.ReentryCount) {
			costBPS := float64(0)
			if policy, policyErr := store.DecodeCopyGuardPolicySnapshot(cycle.PolicySnapshot); policyErr == nil {
				costBPS = math.Max(0, policy.RoundTripFeeBPS) + math.Max(0, policy.SlippageBufferBPS)
			}
			_, _, v2Err = ti.store.CopyTrade().InitializeCopyGuardPositionMarginShadowV2(&store.CopyGuardPositionMarginShadowV2{
				CycleID: cycle.ID, TraderID: ti.traderID, Side: string(side),
				AnchorEntryPrice: existing.AnchorEntryPrice, AnchorLeverage: existing.AnchorLeverage,
				AnchorInitialMargin: existing.AnchorInitialMargin, AnchorStopPrice: existing.AnchorStopPrice,
				ConfiguredMarginLossPct: existing.ConfiguredMarginLossPct,
				PriceTickSize:           tickSize, QuantityStep: quantityStep, InitialQuantity: existing.InitialQuantity,
				CurrentEntryPrice: entryPrice, CurrentQuantity: quantity, CurrentLeverage: float64(leverage),
				EffectiveStopPrice: existing.EffectiveStopPrice, LastLeaderSize: dec.LeaderPosSize,
				ConfiguredCostBPS: costBPS,
			})
			if v2Err != nil {
				logger.Warnf("⚠️ [%s] 初始化 80%% 影子账本 v2 失败 | cycle=%d: %v", ti.traderID, cycle.ID, v2Err)
			}
		}
	} else if v2Err != nil {
		logger.Warnf("⚠️ [%s] 读取 80%% 影子账本 v2 失败 | cycle=%d: %v", ti.traderID, cycle.ID, v2Err)
	}
	changed, updateErr := ti.store.CopyTrade().UpdateCopyGuardPositionMarginShadowPosition(cycle.ID, entryPrice, quantity, float64(leverage), dec.LeaderPosSize)
	if updateErr != nil {
		logger.Warnf("⚠️ [%s] 更新 80%% 影子仓位失败 | cycle=%d: %v", ti.traderID, cycle.ID, updateErr)
		return
	}
	v2Changed, v2Err := ti.store.CopyTrade().SyncCopyGuardPositionMarginShadowV2(cycle.ID, entryPrice, quantity, float64(leverage), dec.LeaderPosSize, dec.EntryPrice)
	if v2Err != nil {
		logger.Warnf("⚠️ [%s] 更新 80%% 影子账本 v2 失败 | cycle=%d: %v", ti.traderID, cycle.ID, v2Err)
	}
	if changed || v2Changed {
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
			CycleID: cycle.ID, TraderID: ti.traderID, Type: "SHADOW_POSITION_MARGIN_QUANTITY_SYNCED",
			Price: existing.EffectiveStopPrice, Quantity: quantity, Notional: entryPrice * quantity,
			Metadata: map[string]interface{}{"current_entry_price": entryPrice, "current_leverage": leverage, "leader_size": dec.LeaderPosSize, "orders_placed": false},
		})
	}
	// Initial fills and every confirmed add/reduce are lifecycle checkpoints.
	// Persist the execution venue's authoritative mark immediately so a crash or
	// leader close inside the current minute cannot leave an optimistic gap.
	if markPrice, _ := ti.stopTriggerReferencePriceForType(dec.Symbol, positionMarkPrice, "mark"); markPrice > 0 {
		if _, checkpointErr := ti.checkpointPositionMarginShadowMark(cycle.ID, existing.EffectiveStopPrice, markPrice, true); checkpointErr != nil {
			logger.Warnf("⚠️ [%s] 保存 80%% 影子生命周期 mark 检查点失败 | cycle=%d: %v", ti.traderID, cycle.ID, checkpointErr)
		}
	}
}

// observePositionMarginStopShadows reads prices on the normal three-second
// protection cadence but writes only on a one-way clamp or the first crossing.
// It is a passive evaluator and never submits, amends or cancels an order.
func (ti *TraderIntegration) observePositionMarginStopShadows() {
	if !store.CopyGuardShadowRuntimeEnabled {
		return
	}
	shadows, err := ti.store.CopyTrade().ListActiveCopyGuardPositionMarginShadows(ti.traderID)
	if err != nil || len(shadows) == 0 {
		return
	}
	// GetPositions may be backed by the normal 15-second account snapshot.
	// Reusing that value on this three-second evaluator cadence would count the
	// same cached mark as five independent observations and can miss an
	// intra-cache stop crossing. Query the venue's dedicated mark endpoint once
	// per symbol for this observation pass, falling back only to the
	// exchange-provided position mark when the endpoint is unavailable. Last
	// trade price is never a valid substitute for a mark-triggered stop.
	dedicatedMarkFetched := make(map[string]bool)
	dedicatedMarks := make(map[string]float64)
	leaderPositions := map[string]*Position{}
	if ti.engine != nil {
		leaderPositions = ti.engine.buildLeaderPosMap()
	}
	positions, positionsErr := ti.executor.GetPositions()
	for _, shadow := range shadows {
		cycle, cycleErr := ti.store.CopyTrade().GetCopyGuardCycle(shadow.CycleID)
		if cycleErr != nil {
			continue
		}
		if cycle.ClosedAt != nil {
			// Closing paths normally finalize before closing the cycle. If that
			// write failed or the process stopped in the middle, keep retrying the
			// idempotent upsert instead of leaving an ACTIVE shadow forever.
			_ = ti.finalizeCopyGuardPositionMarginShadow(cycle.ID, cycle.LastObservedPrice)
			continue
		}
		entryPrice, quantity, leverage := shadow.CurrentEntryPrice, shadow.CurrentQuantity, shadow.CurrentLeverage
		markPrice, liquidationPrice := float64(0), float64(0)
		priceSource := ""
		followerPositionFound := false
		if positionsErr == nil {
			for _, pos := range positions {
				if getStringField(pos, "symbol") != cycle.Symbol || !strings.EqualFold(getStringField(pos, "side"), cycle.Side) {
					continue
				}
				mode := getStringField(pos, "marginMode", "mgnMode")
				if cycle.MarginMode != "" && mode != "" && mode != cycle.MarginMode {
					continue
				}
				followerPositionFound = true
				if v := getFloatField(pos, "entryPrice", "entry_price"); v > 0 {
					entryPrice = v
				}
				if v := absFloat(getFloatField(pos, "positionAmt", "quantity")); v > 0 {
					quantity = v
				}
				if v := getIntOrFloatField(pos, "leverage"); v > 0 {
					leverage = float64(v)
				}
				markPrice = getFloatField(pos, "markPrice", "mark_price")
				liquidationPrice = getFloatField(pos, "liquidationPrice", "liquidation_price")
				priceSource = "follower_mark"
				break
			}
		}
		markKey := strings.ToUpper(strings.TrimSpace(cycle.Symbol))
		if !dedicatedMarkFetched[markKey] {
			dedicatedMarkFetched[markKey] = true
			dedicatedMarks[markKey], _ = ti.stopTriggerReferencePriceForType(cycle.Symbol, 0, "mark")
		}
		if dedicatedMark := dedicatedMarks[markKey]; dedicatedMark > 0 {
			markPrice = dedicatedMark
			priceSource = "mark_endpoint"
		} else if markPrice > 0 {
			priceSource = "follower_mark"
		}
		// Once the real ATR path has stopped, there is deliberately no follower
		// position to read. Keep the passive fixed-80% comparison aligned with
		// later leader adds/reductions even when reentry is disabled. A healthy
		// empty follower snapshot and an execution-venue mark are both required:
		// leader marks (and especially leader entry prices) are not valid virtual
		// fill prices on the follower exchange.
		if positionsErr == nil && !followerPositionFound && cycle.StoppedAt != nil {
			leader := leaderPositions[cycle.LeaderPosID]
			if leader != nil && leader.Size > 0 && strings.EqualFold(string(leader.Side), cycle.Side) {
				if markPrice > 0 {
					changed, shadowErr := ti.store.CopyTrade().AdvanceCopyGuardPositionMarginShadowByLeader(cycle.ID, leader.Size, markPrice)
					if shadowErr != nil {
						logger.Warnf("⚠️ [%s] 80%% 影子仓位同步失败: %v | cycle=%d", ti.traderID, shadowErr, cycle.ID)
					}
					v2Changed, v2Err := ti.store.CopyTrade().AdvanceCopyGuardPositionMarginShadowV2ByLeader(cycle.ID, leader.Size, markPrice, shadow.CurrentLeverage)
					if v2Err != nil {
						logger.Warnf("⚠️ [%s] 80%% 影子仓位 v2 同步失败: %v | cycle=%d", ti.traderID, v2Err, cycle.ID)
					}
					if changed || v2Changed {
						_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "SHADOW_POSITION_MARGIN_QUANTITY_SYNCED", Price: markPrice, Metadata: map[string]interface{}{"leader_size": leader.Size, "phase": "after_real_stop", "price_source": priceSource, "orders_placed": false}})
						if refreshed, refreshErr := ti.store.CopyTrade().GetCopyGuardPositionMarginShadow(cycle.ID); refreshErr == nil {
							shadow = refreshed
							entryPrice, quantity, leverage = shadow.CurrentEntryPrice, shadow.CurrentQuantity, shadow.CurrentLeverage
						}
					}
				} else if math.Abs(leader.Size-shadow.LastLeaderSize) > 1e-12 {
					reason := "execution mark unavailable for post-stop leader position transition"
					if markErr := ti.store.CopyTrade().MarkCopyGuardPositionMarginShadowV2Unscorable(cycle.ID, reason); markErr != nil {
						logger.Warnf("⚠️ [%s] 标记 80%% 影子账本不可评分失败 | cycle=%d: %v", ti.traderID, cycle.ID, markErr)
					} else {
						logger.Warnf("⚠️ [%s] %s | cycle=%d", ti.traderID, reason, cycle.ID)
					}
				}
			}
		}
		if entryPrice <= 0 || quantity <= 0 || leverage <= 0 || markPrice <= 0 {
			continue
		}
		evaluation, evalErr := EvaluatePositionMarginStop(PositionMarginStopEvaluationInput{
			Side: SideType(shadow.Side), CurrentEntryPrice: entryPrice,
			CurrentQuantity: quantity, CurrentLeverage: leverage,
			AnchorStopPrice: shadow.AnchorStopPrice, ExistingStopPrice: shadow.EffectiveStopPrice,
			MarkPrice: markPrice, LiquidationPrice: liquidationPrice,
			PriceTickSize: shadow.PriceTickSize, BaseQuantityStep: shadow.QuantityStep,
			ATRValue: cycle.ATRAtEntry, LiquidationBufferATR: copyGuardLiquidationBufferATR(cycle, ti.engine.config),
		})
		if evalErr != nil {
			continue
		}
		historyCrossed := false
		if shadowV2, shadowV2Err := ti.store.CopyTrade().GetCopyGuardPositionMarginShadowV2(cycle.ID); shadowV2Err == nil {
			previousPersisted := cycle.OpenedAt.UTC()
			if shadowV2.LastMarkAt != nil {
				previousPersisted = shadowV2.LastMarkAt.UTC()
			}
			var resumeAt time.Time
			historyCrossed, resumeAt = ti.backfillPositionMarginShadowMarks(cycle, shadowV2, evaluation.StopPrice)
			if resumeAt.IsZero() && shadowV2.LastMarkAt != nil {
				resumeAt = *shadowV2.LastMarkAt
			}
			if !previousPersisted.IsZero() && resumeAt.After(previousPersisted) {
				ti.resetPositionMarginShadowMarkClock(cycle.ID, resumeAt)
			} else {
				ti.seedPositionMarginShadowMarkClock(cycle.ID, resumeAt)
			}
		}
		crossed, tightened, observeErr := ti.store.CopyTrade().ObserveCopyGuardPositionMarginShadow(
			cycle.ID, evaluation.StopPrice, markPrice, entryPrice, quantity, leverage)
		if observeErr != nil {
			logger.Warnf("⚠️ [%s] 观察 80%% 影子止损失败 | cycle=%d: %v", ti.traderID, cycle.ID, observeErr)
			continue
		}
		v2Crossed, checkpointErr := ti.checkpointPositionMarginShadowMark(cycle.ID, evaluation.StopPrice, markPrice, tightened || crossed || historyCrossed)
		if checkpointErr != nil {
			logger.Warnf("⚠️ [%s] 保存 80%% 影子 mark 检查点失败 | cycle=%d: %v", ti.traderID, cycle.ID, checkpointErr)
		}
		if tightened {
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "SHADOW_POSITION_MARGIN_LIQUIDATION_TIGHTENED", Price: evaluation.StopPrice, Quantity: quantity, Metadata: map[string]interface{}{"anchor_stop_price": shadow.AnchorStopPrice, "liquidation_price": liquidationPrice, "orders_placed": false}})
		}
		if crossed || v2Crossed || historyCrossed {
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
				CycleID: cycle.ID, TraderID: ti.traderID, Type: "SHADOW_POSITION_MARGIN_STOP_CROSSED",
				Price: markPrice, Quantity: quantity, Notional: markPrice * quantity,
				Metadata: map[string]interface{}{
					"policy":               store.CopyGuardShadowFirstEntryPositionMargin80,
					"effective_stop_price": evaluation.StopPrice, "price_source": priceSource,
					"history_crossing":    historyCrossed,
					"current_entry_price": entryPrice, "current_leverage": leverage,
					"current_effective_margin_loss_pct": evaluation.CurrentEffectiveMarginLossPct,
					"orders_placed":                     false, "fees_funding_slippage_excluded": true,
				},
			})
		}
	}
}

func (ti *TraderIntegration) finalizePositionMarginStopExit(cycle *store.CopyGuardCycle, observedPrice float64) bool {
	if cycle == nil {
		return false
	}
	remaining, known := ti.copyGuardFollowerQuantity(cycle, true)
	if !known || remaining > 1e-12 {
		return false
	}
	if order, orderErr := ti.store.CopyTrade().GetCopyGuardProtectiveOrder(cycle.ID); orderErr == nil {
		mgr, managerOK := ti.executor.(ProtectiveStopManagerV4)
		if !managerOK {
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "PROTECTION_CANCEL_UNCONFIRMED", fmt.Errorf("executor cannot cancel stale protective order"), cycle.ProtectionCoverage, false)
			return false
		}
		if cancelErr := ti.cancelProtectiveOrderForCycle(mgr, cycle, order); cancelErr != nil {
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "PROTECTION_CANCEL_UNCONFIRMED", cancelErr, cycle.ProtectionCoverage, false)
			return false
		}
	} else if !errors.Is(orderErr, sql.ErrNoRows) {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "PROTECTION_QUERY_UNCONFIRMED", orderErr, cycle.ProtectionCoverage, false)
		return false
	}
	attempts, attemptErr := ti.store.CopyTrade().ListCopyGuardAttempts(cycle.ID)
	if attemptErr != nil {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "POSITION_MARGIN_STOP_ATTEMPT_UNAVAILABLE", attemptErr, 0, false)
		return false
	}
	var attempt *store.CopyGuardAttempt
	for _, candidate := range attempts {
		if candidate.AttemptNo == cycle.ReentryCount {
			attempt = candidate
			break
		}
	}
	if attempt == nil {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "POSITION_MARGIN_STOP_ATTEMPT_UNAVAILABLE", fmt.Errorf("attempt %d not found", cycle.ReentryCount), 0, false)
		return false
	}
	stopPrice := attempt.StopTriggerPrice
	if stopPrice <= 0 {
		stopPrice = attempt.FinalStopPrice
	}
	if stopPrice <= 0 {
		stopPrice = attempt.StopAnchorPrice
	}
	fillPrice, fee := observedPrice, float64(0)
	if attempt.ExitOrderID != "" {
		if provider, ok := ti.executor.(OrderStatusProvider); ok {
			if status, statusErr := provider.GetOrderStatus(cycle.Symbol, attempt.ExitOrderID); statusErr == nil {
				if price := getFloatField(status, "avgPrice"); price > 0 {
					fillPrice = price
				}
				fee = getFloatField(status, "commission")
			}
		}
	}
	if fillPrice <= 0 {
		fillPrice = stopPrice
	}
	if fillPrice <= 0 {
		fillPrice = cycle.FollowerEntryPrice
	}
	addCount := 0
	leaderPnL, leaderSize := float64(0), float64(0)
	if ti.engine != nil {
		if leader := ti.engine.buildLeaderPosMap()[cycle.LeaderPosID]; leader != nil {
			leaderPnL, leaderSize = leader.UnrealizedPnL, leader.Size
		}
	}
	if mapping, mappingErr := ti.store.CopyTrade().GetMapping(ti.traderID, cycle.LeaderPosID); mappingErr == nil && mapping != nil {
		addCount = mapping.AddCount
	}
	metadata := map[string]interface{}{
		"confirmation": "position_margin_stop_crossed", "quantity": attempt.Quantity,
		"trigger_price": stopPrice, "mark_price": observedPrice,
		"actual_order_id": attempt.ExitOrderID, "fee_observed": fee,
		"configured_margin_loss_pct":        attempt.StopConfiguredMarginLossPct,
		"current_effective_margin_loss_pct": attempt.ExpectedPositionLossPct,
	}
	begin := store.CopyGuardRiskExitBegin{
		CycleID: cycle.ID, TraderID: ti.traderID, LeaderPosID: cycle.LeaderPosID,
		AttemptNo: cycle.ReentryCount, TriggerPrice: stopPrice, Quantity: attempt.Quantity,
		TriggerSource: "verified_mark_crossing", LeaderPnL: leaderPnL, LeaderSize: leaderSize,
		AddCount: addCount, Metadata: metadata,
	}
	if err := ti.establishRiskExitGate(begin); err != nil {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "POSITION_MARGIN_STOP_BEGIN_FAILED", err, 0, false)
		return false
	}
	if _, err := ti.store.CopyTrade().FinalizeCopyGuardRiskExit(store.CopyGuardRiskExitFinalize{
		CopyGuardRiskExitBegin: begin, ExitPrice: fillPrice, Fee: fee,
		ActualOrderID: attempt.ExitOrderID, Observed: true, PreserveProtectiveOrderState: true,
	}); err != nil {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "POSITION_MARGIN_STOP_PERSIST_FAILED", err, 0, false)
		return false
	}
	return true
}

// handleUnprotectableForDecision 决策路径进入 GUARD_UNPROTECTABLE 处置
// （calcStopLossPrice 判定 clamp 后仍不可保护 / 开仓即触发）。
func (ti *TraderIntegration) handleUnprotectableForDecision(dec *decision.Decision, side string, quantity, entryPrice float64, cause error) {
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if err != nil {
		logger.Errorf("❌ [%s] Copy Guard 不可保护但生命周期缺失 | %s %s: %v (cause=%v)", ti.traderID, dec.Symbol, side, err, cause)
		return
	}
	outcome := ti.handleUnprotectableCycle(cycle, cause, isAIReentryDecision(dec))
	message := "protection cannot be established"
	if cause != nil {
		message = cause.Error()
	}
	if outcome == "warn" {
		if !isAIReentryDecision(dec) {
			return
		}
		ti.transitionExecutionIntent(dec, store.ExecutionIntentFilled, "GUARD_UNPROTECTED_WARNING", message)
		return
	}
	if outcome == "close_confirmed" {
		ti.transitionExecutionIntent(dec, store.ExecutionIntentFailed, "GUARD_UNPROTECTABLE_EXITED", message)
		return
	}
	ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "GUARD_FORCED_EXIT_PENDING", message)
}

func (ti *TraderIntegration) unprotectableDisposition(cycle *store.CopyGuardCycle) string {
	// Ordinary leader execution is independent of protection availability.
	// AI reentry retains its explicit forceClose execution contract.
	return "warn"
}

// finalizeUnprotectedMarketExit commits the forced-exit lifecycle only after a
// fresh exchange position read has confirmed flat. A submission ACK alone is
// not evidence of execution and must leave mapping/cycle state untouched.
func (ti *TraderIntegration) finalizeUnprotectedMarketExit(cycle *store.CopyGuardCycle, message string) string {
	if cycle == nil {
		return "close_pending"
	}
	if strings.TrimSpace(message) == "" {
		message = "protection cannot be established"
	}
	order, orderErr := ti.store.CopyTrade().GetCopyGuardProtectiveOrder(cycle.ID)
	switch {
	case orderErr == nil:
		mgr, ok := ti.executor.(ProtectiveStopManagerV4)
		if !ok {
			cancelErr := fmt.Errorf("executor cannot cancel and confirm protective order %s", order.AlgoID)
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "PROTECTION_CANCEL_UNCONFIRMED", cancelErr, cycle.ProtectionCoverage, false)
			return "close_pending"
		}
		if cancelErr := ti.cancelProtectiveOrderForCycle(mgr, cycle, order); cancelErr != nil {
			logger.Warnf("⚠️ [%s] Copy Guard 强平后撤保护单失败（巡检将继续重试）: %v", ti.traderID, cancelErr)
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "PROTECTION_CANCEL_UNCONFIRMED", cancelErr, cycle.ProtectionCoverage, false)
			return "close_pending"
		}
	case errors.Is(orderErr, sql.ErrNoRows):
		// No persisted protective order exists for this cycle.
	default:
		queryErr := fmt.Errorf("query protective order before forced-exit finalization: %w", orderErr)
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionForcedExitPending, "PROTECTION_QUERY_UNCONFIRMED", queryErr, cycle.ProtectionCoverage, false)
		return "close_pending"
	}
	price := float64(0)
	if slMgr, ok := ti.executor.(StopLossManager); ok {
		if p, pErr := slMgr.GetMarketPrice(cycle.Symbol); pErr == nil {
			price = p
		}
	}
	if price <= 0 {
		price = cycle.FollowerEntryPrice
	}
	quantity := float64(0)
	if cycle.FollowerEntryPrice > 0 {
		quantity = cycle.FollowerNotional / cycle.FollowerEntryPrice
	}
	if recordErr := ti.store.CopyTrade().RecordCopyGuardUnprotectedExit(
		cycle.ID, ti.traderID, cycle.LeaderPosID, cycle.ReentryCount, price, quantity, message,
	); recordErr != nil {
		logger.Errorf("[CopyGuard] trader=%s cycle=%d attempt=%d event=FORCED_EXIT_PERSIST_FAILED reason=%v", ti.traderID, cycle.ID, cycle.ReentryCount, recordErr)
		ti.notifyProtection(cycle, "Copy Guard 已退出但账本落库失败", "仓位已确认退出，但本地止损账本提交失败；系统保持禁止重入并将在仓位缺失检测中重试。错误: "+recordErr.Error(), fmt.Sprintf("forced_exit_persist_%d", cycle.ReentryCount))
		return "close_pending"
	}
	_ = ti.store.ReentryAI().ConsumeCopyGuardRisk(cycle.ID, cycle.ReentryCount)
	logger.Warnf("🛑 [%s] Copy Guard 强制离场已确认（不可保护） | cycle=%d %s %s price≈%.4f", ti.traderID, cycle.ID, cycle.Symbol, cycle.Side, price)
	ti.notifyProtection(cycle, "Copy Guard 强制离场（仓位不可保护）", fmt.Sprintf("该仓位无法建立任何有效止损保护（含极紧 clamp 止损），已按处置模式 close 市价平仓并确认空仓。\n原因: %s\n本次不是保护止损成交，周期不会触发 AI 二次入场；仅继续跟踪领航员最终平仓。", message), "forced_exit")
	return "close_confirmed"
}

// handleUnprotectableCycle applies the configured terminal protection policy:
//   - warn (default for ordinary copy): keep the position, record a high-risk
//     unprotected state and continue bounded protection retries;
//   - close: market-exit into PROTECTION_EXITED without fabricating a stop
//     event or AI-reentry eligibility.
//
// AI reentry passes forceClose=true because leaving a newly-created reentry
// position naked would violate its execution contract even when ordinary-copy
// policy is warn.
func (ti *TraderIntegration) handleUnprotectableCycle(cycle *store.CopyGuardCycle, cause error, forceClose bool) string {
	message := "protection cannot be established"
	if cause != nil {
		message = cause.Error()
	}
	action := ti.unprotectableDisposition(cycle)
	if forceClose {
		action = "close"
	}
	reason := unprotectableReason(cause)
	logger.Errorf("🚨 [%s] Copy Guard 仓位不可保护 | cycle=%d %s %s | 处置=%s 原因=%s | %s", ti.traderID, cycle.ID, cycle.Symbol, cycle.Side, action, reason, message)
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "GUARD_UNPROTECTABLE", Metadata: map[string]interface{}{
		"action": action, "reason": reason, "forced": forceClose, "error": message, "leader_pos_id": cycle.LeaderPosID, "symbol": cycle.Symbol, "side": cycle.Side, "retries": cycle.ProtectionRetries,
	}})
	if action == "warn" {
		if err := ti.store.CopyTrade().UpdateCopyGuardProtectionHealth(cycle.ID, store.CopyGuardProtectionUnprotectedWarning, 0, message, cycle.FollowerPosID, cycle.EntryOrderID, false); err != nil {
			logger.Errorf("❌ [%s] Copy Guard 无保护警告状态落库失败 | cycle=%d: %v", ti.traderID, cycle.ID, err)
			return "state_error"
		}
		if err := ti.store.CopyTrade().UpdateCopyGuardAttemptProtection(cycle.ID, cycle.ReentryCount, 0, "", store.CopyGuardProtectionUnprotectedWarning, 0); err != nil {
			logger.Errorf("❌ [%s] Copy Guard 无保护 attempt 状态落库失败 | cycle=%d attempt=%d: %v", ti.traderID, cycle.ID, cycle.ReentryCount, err)
			return "state_error"
		}
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "GUARD_UNPROTECTED_WARNING", Metadata: map[string]interface{}{
			"error": message, "leader_pos_id": cycle.LeaderPosID, "retries": cycle.ProtectionRetries,
		}})
		logger.Warnf("⚠️ [%s] Copy Guard 无保护继续跟随 | cycle=%d %s %s（系统继续重试保护单）", ti.traderID, cycle.ID, cycle.Symbol, cycle.Side)
		ti.notifyProtection(cycle, "Copy Guard 无法建立保护单", fmt.Sprintf("当前普通跟单仓位按配置继续持有，系统将持续重试建立保护并保留高危告警。\n原因: %s\n可在交易所核对实际仓位，手动设置止损或平仓。普通保护挂单失败不会改变跟单成交结果。", message), "unprotected_warning")
		return "warn"
	}
	if err := ti.store.CopyTrade().UpdateCopyGuardProtectionHealth(cycle.ID, store.CopyGuardProtectionForcedExitPending, 0, message, cycle.FollowerPosID, cycle.EntryOrderID, false); err != nil {
		logger.Errorf("❌ [%s] Copy Guard 强制离场前状态落库失败，未提交市价平仓 | cycle=%d: %v", ti.traderID, cycle.ID, err)
		return "state_error"
	}
	if err := ti.store.CopyTrade().UpdateCopyGuardAttemptProtection(cycle.ID, cycle.ReentryCount, 0, "", store.CopyGuardProtectionForcedExitPending, 0); err != nil {
		logger.Errorf("❌ [%s] Copy Guard 强制离场前 attempt 状态落库失败，未提交市价平仓 | cycle=%d attempt=%d: %v", ti.traderID, cycle.ID, cycle.ReentryCount, err)
		return "state_error"
	}

	// close 模式：强制离场。保护单在市价平仓确认前保持 live，避免撤单
	// 与平仓之间出现无保护窗口；平仓成功后再精确清理本周期的保护单。
	closeAction := "close_long"
	if cycle.Side == "short" {
		closeAction = "close_short"
	}
	dec := &decision.Decision{Symbol: cycle.Symbol, Action: closeAction, MarginMode: cycle.MarginMode, LeaderPosID: cycle.LeaderPosID, Reasoning: "Copy Guard forced exit: position unprotectable"}
	ti.captureV4FollowerBeforeClose(dec)
	_, ok := ti.executor.(EmergencyPositionCloser)
	if !ok {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionDegraded, "GUARD_FORCED_EXIT_FAILED", fmt.Errorf("executor does not support preserving emergency close"), 0, false)
		return "close_failed"
	}
	exitOrderID, execErr := ti.closeCopyGuardPosition(cycle)
	if execErr != nil {
		// 平仓失败：标 DEGRADED 留在重试链里（下一轮到封顶仍会再次进入本处置）
		logger.Errorf("❌ [%s] Copy Guard 强制离场失败 | cycle=%d %s: %v", ti.traderID, cycle.ID, cycle.Symbol, execErr)
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionDegraded, "GUARD_FORCED_EXIT_FAILED", execErr, 0, false)
		return "close_failed"
	}
	if exitOrderID != "" {
		if err := ti.store.CopyTrade().UpdateCopyGuardAttemptIdentity(cycle.ID, cycle.ReentryCount, "", "", exitOrderID); err != nil {
			// The reduce-only close has already been accepted, so it cannot be
			// rolled back. Keep the durable cycle in FORCED_EXIT_PENDING and
			// recover from fresh position state rather than pretending the
			// exit identity was persisted.
			logger.Errorf("❌ [%s] Copy Guard 强制离场订单身份落库失败 | cycle=%d attempt=%d order=%s: %v",
				ti.traderID, cycle.ID, cycle.ReentryCount, exitOrderID, err)
		}
	}
	remaining, known := ti.copyGuardFollowerQuantity(cycle, true)
	if !known || remaining > 1e-12 {
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
			CycleID: cycle.ID, TraderID: ti.traderID, Type: "GUARD_FORCED_EXIT_SUBMITTED",
			Quantity: remaining,
			Metadata: map[string]interface{}{
				"leader_pos_id":  cycle.LeaderPosID,
				"position_known": known,
				"remaining_qty":  remaining,
				"exit_order_id":  exitOrderID,
				"reason":         message,
			},
		})
		logger.Warnf("⏳ [%s] Copy Guard 强制离场已提交、等待空仓确认 | cycle=%d %s %s known=%v remaining=%.8f",
			ti.traderID, cycle.ID, cycle.Symbol, cycle.Side, known, remaining)
		return "close_pending"
	}
	return ti.finalizeUnprotectedMarketExit(cycle, message)
}

func (ti *TraderIntegration) recoverV4PendingStates() {
	cycles, err := ti.store.CopyTrade().ListOpenCopyGuardCycles(ti.traderID)
	if err != nil {
		return
	}
	for _, cycle := range cycles {
		if cycle.Status == store.CopyGuardReentryPending {
			if !cycle.UpdatedAt.IsZero() && time.Since(cycle.UpdatedAt) < 10*time.Second {
				continue
			}
			if cycle.EntryOrderID == "" {
				_ = ti.store.CopyTrade().UpdateCopyGuardObservation(cycle.ID, store.CopyGuardStoppedWatching, cycle.LeaderEntryPrice, cycle.LastObservedPrice, 0)
				_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_RECOVERED_AFTER_RESTART", Metadata: map[string]interface{}{"result": "returned_to_watching", "reason": "legacy pending order identity unavailable"}})
				// v5.1：人工确认后决策入队但重启丢失（尚未落 entry_order_id）→
				// 回写孤儿 EXECUTING 信号为 FAILED，避免前端永久卡在"执行中…"。
				// 周期已回退 STOPPED_WATCHING，下轮观察会重新生成 PENDING 信号。
				ti.markManualReentryOutcome(cycle.ID, store.ManualReentryStatusFailed, "重启后未确认下单，已回退观察期")
				continue
			}
			provider, ok := ti.executor.(ClientOrderStatusProvider)
			if !ok {
				_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_RECOVERY_PENDING", Metadata: map[string]interface{}{"client_order_id": cycle.EntryOrderID, "error": "client order lookup unsupported"}})
				ti.notifyProtection(cycle, "Copy Guard 重入状态待确认", "重启后无法确认重入订单状态，系统不会重复下单，请人工检查执行交易所。", "reentry-recovery")
				continue
			}
			_ = ti.store.CopyTrade().UpdateCopyGuardPendingOrder(cycle.ID, cycle.EntryOrderID)
			order, queryErr := provider.GetOrderStatusByClientID(cycle.Symbol, cycle.EntryOrderID)
			if queryErr != nil {
				_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_RECOVERY_PENDING", Metadata: map[string]interface{}{"client_order_id": cycle.EntryOrderID, "error": queryErr.Error()}})
				continue
			}
			state := strings.ToUpper(getStringField(order, "status"))
			executedQty := getFloatField(order, "executedQty")
			// A canceled market order may still contain a partial fill. Any
			// non-zero exchange quantity is a real position and must enter the
			// protection barrier instead of being treated as a harmless failure.
			if executedQty > 0 {
				if recoverErr := ti.recoverFilledReentry(cycle, order); recoverErr != nil {
					_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_RECOVERY_PENDING", Metadata: map[string]interface{}{"client_order_id": cycle.EntryOrderID, "state": state, "executed_quantity": executedQty, "error": recoverErr.Error()}})
					ti.notifyProtection(cycle, "Copy Guard 重入成交恢复失败", "交易所确认已有成交，但恢复保护链失败，系统不会重复下单。错误: "+recoverErr.Error(), fmt.Sprintf("reentry-recovery-fill-%d", cycle.ReentryCount+1))
				}
				continue
			}
			switch state {
			case "FILLED":
				// A filled order without an executed quantity is not enough evidence
				// to size protection. Keep it pending and escalate.
				_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_RECOVERY_PENDING", Metadata: map[string]interface{}{"client_order_id": cycle.EntryOrderID, "state": state, "error": "filled order missing executed quantity"}})
			case "CANCELED", "REJECTED", "FAILED":
				attemptNo := cycle.ReentryCount + 1
				_ = ti.store.ReentryAI().ReleaseCopyGuardRisk(cycle.ID, attemptNo)
				status := store.CopyGuardStoppedWatching
				if candidate, candidateErr := ti.store.ReentryAI().GetReentryCandidateByCycle(cycle.ID); candidateErr == nil && candidate.Status == store.ReentryCandidateEntryPending {
					retry := ti.engine.config.RiskAIMinReviewSeconds
					if cycleConfig := copyGuardLifecycleConfig(cycle, ti.engine.config); cycleConfig != nil {
						retry = cycleConfig.RiskAIMinReviewSeconds
					}
					if retry < 300 {
						retry = 300
					}
					_ = ti.store.ReentryAI().RejectReentryCandidatePreflight(candidate.ID, "exchange confirmed "+state, time.Duration(retry)*time.Second)
					status = store.CopyGuardAIWaiting
				}
				_ = ti.store.CopyTrade().UpdateCopyGuardObservation(cycle.ID, status, cycle.LeaderEntryPrice, cycle.LastObservedPrice, 0)
				_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_RECOVERED_AFTER_RESTART", Metadata: map[string]interface{}{"result": "failed", "state": state, "client_order_id": cycle.EntryOrderID}})
				// v5.1：重启期间人工重入订单被取消/拒绝 → 回写信号 FAILED
				ti.markManualReentryOutcome(cycle.ID, store.ManualReentryStatusFailed, "重启后确认订单为"+state)
			}
		}
	}
}

// recoverFilledReentry converts an exchange-authoritative client-order lookup
// into the normal lifecycle and immediately rebuilds/verifies protection. It is
// used both after restart and after an ambiguous submit response.
func (ti *TraderIntegration) recoverFilledReentry(cycle *store.CopyGuardCycle, order map[string]interface{}) error {
	if cycle == nil || cycle.Status != store.CopyGuardReentryPending {
		return fmt.Errorf("reentry cycle is no longer pending")
	}
	entry := getFloatField(order, "avgPrice")
	executedQuantity := math.Abs(getFloatField(order, "executedQty"))
	// executedQty is historical order evidence, not proof that the position is
	// still open after a restart. A user/forced close in the crash window must
	// not be resurrected into an active lifecycle. Protect the authoritative
	// current position quantity (which may also be smaller after a partial exit).
	// This is a newly acknowledged AI attempt, not the released prior attempt.
	// Its own entry fills must prove continuity before custody can be rebound.
	orderID := getStringField(order, "orderId")
	if history, ok := ti.executor.(trader.SymbolTradeHistoryProvider); ok {
		start := cycle.UpdatedAt.Add(-2 * time.Second)
		if cycle.PendingSince != nil {
			start = cycle.PendingSince.Add(-2 * time.Second)
		}
		var fills []trader.TradeRecord
		var historyErr error
		if scoped, yes := ti.executor.(trader.ScopedTradeHistoryProvider); yes {
			fills, historyErr = scoped.GetTradesForPosition(cycle.Symbol, cycle.MarginMode, start)
		} else {
			fills, historyErr = history.GetTradesForSymbol(cycle.Symbol, start, 100)
		}
		if historyErr != nil {
			return historyErr
		}
		ended, proofErr := positionEndedInFills(fills, orderID, cycle.Symbol, cycle.Side)
		if proofErr != nil {
			return proofErr
		}
		if ended {
			return fmt.Errorf("reentry position has already ended")
		}
	}
	quantity, positionKnown := ti.followerPositionQuantity(cycle.Symbol, cycle.Side, cycle.MarginMode, cycle.FollowerPosID, true)
	if !positionKnown {
		return fmt.Errorf("exchange fill exists but current follower position is unavailable")
	}
	if quantity <= 0 {
		return fmt.Errorf("exchange fill quantity %.8f exists but current follower position is flat", executedQuantity)
	}
	if entry <= 0 {
		if mgr, ok := ti.executor.(StopLossManager); ok {
			entry, _ = mgr.GetMarketPrice(cycle.Symbol)
		}
	}
	if entry <= 0 || quantity <= 0 {
		return fmt.Errorf("exchange fill lacks a usable price or quantity")
	}
	notional := entry * quantity
	leaderSize := float64(0)
	if ti.engine != nil {
		if leader := ti.engine.buildLeaderPosMap()[cycle.LeaderPosID]; leader != nil {
			leaderSize = leader.Size
		}
	}
	if err := ti.store.CopyTrade().RecordCopyGuardReentryFilled(cycle, entry, notional, quantity, 0, map[string]interface{}{
		"result":                  "filled",
		"client_order_id":         cycle.EntryOrderID,
		"exchange_order_id":       orderID,
		"recovered_after_restart": true,
		"activate_mapping":        true,
		"leader_size":             leaderSize,
	}); err != nil {
		return err
	}
	ti.markManualReentryOutcome(cycle.ID, store.ManualReentryStatusExecuted, "")
	action := "open_long"
	if cycle.Side == "short" {
		action = "open_short"
	}
	dec := &decision.Decision{Symbol: cycle.Symbol, Action: action, IsCopyTrade: true, CopyTradeAction: "ai_reentry", PositionSizeUSD: notional, MarginMode: cycle.MarginMode, Reasoning: "Copy trading reentry recovered", EntryPrice: entry, LeaderPosID: cycle.LeaderPosID, LeaderPosSize: leaderSize, ClientOrderID: cycle.EntryOrderID, ExchangeOrderID: orderID}
	ti.queueProtectionRefresh(dec)
	if cycleConfig := copyGuardLifecycleConfig(cycle, ti.engine.config); cycleConfig != nil && cycleConfig.RiskReentryDecisionMode == "ai_guarded" {
		ti.enforceAIReentryProtection(dec)
	}
	return nil
}

// Stop 停止跟单
func (ti *TraderIntegration) Stop() {
	ti.cancel()

	if ti.engine != nil {
		ti.engine.Stop()
	}

	ti.running.Store(false)
	ti.wg.Wait()
	logger.Infof("🛑 [%s] 跟单集成已停止", ti.traderID)
}

// IsRunning 检查是否运行中
func (ti *TraderIntegration) IsRunning() bool {
	return ti.running.Load() && ti.lifecycleRunning()
}

// GetStats 获取统计信息
func (ti *TraderIntegration) GetStats() *EngineStats {
	if ti.engine == nil {
		return nil
	}
	return ti.engine.GetStats()
}

// consumeDecisions 消费跟单引擎产生的决策
func (ti *TraderIntegration) consumeDecisions() {
	decisionCh := ti.engine.GetDecisionChannel()

	for {
		select {
		case <-ti.ctx.Done():
			return
		case fullDec, ok := <-decisionCh:
			if !ok {
				return
			}
			if !ti.lifecycleRunning() {
				return
			}
			ti.executeFullDecision(fullDec)
		}
	}
}

// executeFullDecision 执行完整决策
func (ti *TraderIntegration) executeFullDecision(fullDec *decision.FullDecision) {
	if !ti.lifecycleRunning() {
		return
	}
	ti.executionMu.Lock()
	defer ti.executionMu.Unlock()

	ti.cycleNumber++

	// 构建决策记录
	decisionActions := make([]store.DecisionAction, 0, len(fullDec.Decisions))
	executionLogs := make([]string, 0)
	// A blocked instruction replays every poll; only its first record (per
	// pendingRecordInterval) is kept so the dashboard is not flooded.
	repeatedPending := false

	for i := range fullDec.Decisions {
		dec := &fullDec.Decisions[i]
		if accountLeaderExit(dec) {
			action, log := ti.recordAccountLeaderExit(dec)
			decisionActions = append(decisionActions, action)
			executionLogs = append(executionLogs, log)
			continue
		}
		if ti.engine.config.RiskPolicyVersion >= 4 && isAIReentryDecision(dec) {
			if cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID); err == nil {
				if dec.ClientOrderID == "" {
					dec.ClientOrderID = fmt.Sprintf("cgr%da%d", cycle.ID, cycle.ReentryCount+1)
				}
				_ = ti.store.CopyTrade().UpdateCopyGuardPendingOrder(cycle.ID, dec.ClientOrderID)
			}
		}

		// 记录决策日志
		ti.logDecision(fullDec, dec)

		ti.captureV4FollowerBeforeClose(dec)

		// 执行交易（瞬态错误有界重试：限流/读失败等"保证未下单"错误不再一次定死）
		startTime := time.Now()
		var err error
		if ti.riskExitGateActive(dec) {
			err = errCopyGuardRiskExitGate
		}
		if err == nil && ti.manualStopGateActive(dec) {
			err = errManualStopFollowGate
		}
		if err == nil {
			err = ti.supersedeOlderOrdinaryCatchup(dec)
		}
		if err == nil {
			err = ti.rejectPositionMarginReentryBeforeOrder(dec)
		}
		if err == nil && ti.usesAIGuardedLifecycle(dec) {
			err = ti.validateAIReentryImmediatelyBeforeOrder(dec)
		}
		if err == nil {
			err = ti.validateCurrentPositionCopy(dec)
		}
		if err == nil {
			err = ti.preflightSmartMoneyExecutionInstrument(dec)
		}
		if err == nil {
			err = ti.preflightLeaderCopyQuantity(dec)
		}
		if err == nil {
			ti.bindExecutionAttemptRecorder(dec)
			err = ti.executeDecisionWithRetry(dec)
			if err == nil {
				err = ti.confirmExecutionFill(dec)
			}
		}

		// 构建决策动作记录
		action := store.DecisionAction{
			Action:    dec.Action,
			Symbol:    dec.Symbol,
			Leverage:  dec.Leverage,
			Price:     dec.EntryPrice, // 使用领航员成交价格作为入场价
			Reasoning: dec.Reasoning,
			Timestamp: time.Now(),
		}

		if err != nil {
			err = preservePreSubmitExecutionFailure(dec, err)
			action.Error = err.Error()
			pendingReconciliation := errors.Is(err, ErrExecutionReconciliationPending)
			reentryExecution := ti.engine.config.RiskPolicyVersion >= 4 && isAIReentryDecision(dec)
			deferredAIPriceLease := reentryExecution &&
				errors.Is(err, errAIReentryOrderPreflight) &&
				ReasonCodeOf(err) == "PRICE_OUT_OF_RANGE" &&
				ti.deferAIEntryLeaseForPrice(dec, err)
			fixedReentryBlocked := reentryExecution && ReasonCodeOf(err) == "POSITION_MARGIN_REENTRY_BLOCKED"
			ambiguousReentry := reentryExecution && isAmbiguousReentryExecutionError(err)
			if !pendingReconciliation && reentryExecution && !deferredAIPriceLease && !fixedReentryBlocked {
				if cycle, cerr := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID); cerr == nil {
					ti.handleReentryExecutionFailure(cycle, err)
					// v5.1：人工重入执行失败 → 信号回写 FAILED（周期无 EXECUTING
					// 信号时为 no-op，自动重入路径零影响）
					ti.markManualReentryOutcome(cycle.ID, store.ManualReentryStatusFailed, err.Error())
				}
			}
			// 🔑 良性失败识别：close/reduce 类决策遇到"本地无对应仓位"错误时，
			// 说明跟随者本地仓位已经通过其他途径消失（手动平、强平、历史 mapping 残留等）。
			// 这种情况下：
			//   1. 主动关闭 mapping，避免引擎下个轮询又生成同样的 close 信号 → 死循环
			//   2. 不发邮件告警（不是真正的错误，是数据自愈）
			//   3. 状态记 silent_close 区分于真正的 failed
			// 开仓/加仓 (open_*/reduce_*) 永远不会进入这里。
			if errors.Is(err, errCopyGuardRiskExitGate) {
				ti.finishGatedSource(dec, store.SourceConsumeNoFill, "STOPPED_BY_RISK", err)
				ti.recordRiskExitSignalIgnored(dec)
				executionLogs = append(executionLogs, fmt.Sprintf("🛑 %s %s 已由 Copy Guard 风控退出 gate 忽略", dec.Action, dec.Symbol))
				ti.saveSignalLog(dec, "skipped", err.Error())
			} else if errors.Is(err, errManualStopFollowGate) {
				ti.finishGatedSource(dec, store.SourceSupersedeNoFill, "MANUAL_STOP_FOLLOW", err)
				executionLogs = append(executionLogs, fmt.Sprintf("🖐️ %s %s 该仓位已手动停止跟单，忽略在途跟随动作", dec.Action, dec.Symbol))
				ti.saveSignalLog(dec, "skipped", err.Error())
			} else if ReasonCodeOf(err) == "CUSTODY_CHECK_PENDING" || ReasonCodeOf(err) == "OLD_PROTECTION_RETIRING" {
				ti.deferSourceTransitionRevalidation(dec, ReasonCodeOf(err), err)
				ti.saveSignalLog(dec, "reconciling", err.Error())
				executionLogs = append(executionLogs, "⏳ 原仓归属待核实，保留跟单指令等待重试")
				repeatedPending = ti.pendingRecordedRecently(dec.ExecutionIntentID)
			} else if ReasonCodeOf(err) == "INDEPENDENT_POSITION_CONFLICT" {
				if commitErr := ti.commitIgnoredOpenLeaderTransition(dec, "INDEPENDENT_POSITION_CONFLICT"); commitErr != nil {
					ti.deferSourceTransitionRevalidation(dec, "INDEPENDENT_POSITION_CONFLICT", commitErr)
				} else {
					dec.ExecutionStatus = store.ExecutionIntentSkipped
					dec.ExecutionReasonCode = "INDEPENDENT_POSITION_CONFLICT"
				}
				ti.saveSignalLog(dec, "skipped", err.Error())
				executionLogs = append(executionLogs, "🖐️ 同范围已有独立手动仓，本轮不接管")
			} else if ReasonCodeOf(err) == "POSITION_CUSTODY_RELEASED" {
				if commitErr := ti.store.CopyTrade().CommitDetachedLeaderTransition(dec.ExecutionIntentID, ti.traderID, dec.LeaderPosID, dec.SourceRevision, dec.LeaderPosSize, "POSITION_CUSTODY_RELEASED"); commitErr != nil {
					ti.deferSourceTransitionRevalidation(dec, "POSITION_CUSTODY_RELEASED", commitErr)
				} else {
					dec.ExecutionStatus, dec.ExecutionReasonCode = store.ExecutionIntentSkipped, "POSITION_CUSTODY_RELEASED"
				}
				if c, e := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID); e == nil {
					// A source member losing custody does not prove that its
					// shared physical protection scope is flat.
					if continuityErr := ti.verifyCopyGuardContinuity(c); errors.Is(continuityErr, errCopyPositionEnded) {
						_ = ti.store.CopyTrade().MarkCopyGuardFollowerAbsent(c.ID, ti.traderID, dec.LeaderPosID)
					} else if continuityErr != nil {
						ti.recordProtectionFollowup(dec, "PROTECTION_CONTINUITY_PENDING", continuityErr)
					}
				}
				ti.saveSignalLog(dec, "skipped", err.Error())
				executionLogs = append(executionLogs, "🖐️ 原跟单仓已结束，忽略旧周期指令")
			} else if fixedReentryBlocked {
				ti.transitionExecutionIntent(dec, store.ExecutionIntentSkipped, "POSITION_MARGIN_REENTRY_BLOCKED", err.Error())
				if cycle, cycleErr := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID); cycleErr == nil {
					_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
						CycleID: cycle.ID, TraderID: ti.traderID, Type: "POSITION_MARGIN_REENTRY_BLOCKED",
						Metadata: map[string]interface{}{"attempt_no": cycle.ReentryCount, "execution_intent_id": dec.ExecutionIntentID, "reason": err.Error()},
					})
				}
				executionLogs = append(executionLogs, fmt.Sprintf("🛑 %s %s 固定仓位止损周期禁止二次进场", dec.Action, dec.Symbol))
				ti.saveSignalLog(dec, "skipped", err.Error())
			} else if deferredAIPriceLease {
				executionLogs = append(executionLogs, fmt.Sprintf("⏳ %s %s 暂离 AI 入场区间，保留同一 ENTER 租约继续观察", dec.Action, dec.Symbol))
				ti.saveSignalLog(dec, "reconciling", err.Error())
			} else if pendingReconciliation {
				ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "EXCHANGE_ORDER_PENDING", err.Error())
				executionLogs = append(executionLogs, fmt.Sprintf("⏳ %s %s 已提交，等待交易所成交对账", dec.Action, dec.Symbol))
				ti.saveSignalLog(dec, "reconciling", err.Error())
			} else if ambiguousReentry {
				ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "TRANSPORT_AMBIGUOUS", err.Error())
				executionLogs = append(executionLogs, fmt.Sprintf("⏳ %s %s 订单结果不确定，保留幂等标识等待对账", dec.Action, dec.Symbol))
				ti.saveSignalLog(dec, "reconciling", err.Error())
			} else if reentryExecution {
				reasonCode := classifyAIReentryExecutionError(err)
				ti.transitionExecutionIntent(dec, store.ExecutionIntentFailed, reasonCode, err.Error())
				executionLogs = append(executionLogs, fmt.Sprintf("❌ %s %s AI 重入未成交: %v", dec.Action, dec.Symbol, err))
				ti.saveSignalLog(dec, "failed", err.Error())
			} else if errors.Is(err, trader.ErrExecutionInstrumentUnsupported) && (dec.Action == "open_long" || dec.Action == "open_short") {
				reasonCode := "EXECUTION_INSTRUMENT_UNSUPPORTED"
				commitErr := ti.commitUnsupportedExecutionTransition(dec, reasonCode)
				if commitErr != nil {
					ti.deferSourceTransitionRevalidation(dec, reasonCode, commitErr)
					ti.handleUnsupportedExecutionInstrument(dec, err, "reconciling")
					executionLogs = append(executionLogs, fmt.Sprintf("⏳ %s %s 不支持合约跳过提交失败，等待重放/对账: %v", dec.Action, dec.Symbol, commitErr))
					ti.saveSignalLog(dec, "reconciling", commitErr.Error())
				} else {
					dec.ExecutionStatus, dec.ExecutionReasonCode = store.ExecutionIntentSkipped, reasonCode
					ti.handleUnsupportedExecutionInstrument(dec, err, "skipped")
					executionLogs = append(executionLogs, fmt.Sprintf("⏭️ %s %s 跳过（执行交易所无精确合约）: %v", dec.Action, dec.Symbol, err))
					ti.saveSignalLog(dec, "skipped", err.Error())
				}
			} else if errors.Is(err, trader.ErrExecutionInstrumentUnsupported) {
				ti.transitionExecutionIntent(dec, store.ExecutionIntentFailed, "EXECUTION_INSTRUMENT_UNSUPPORTED", err.Error())
				// A stored active mapping already identifies the exact execution
				// contract. Catalog/precision failures may block new risk, but must
				// never consume a reduce/close signal or close its mapping locally.
				executionLogs = append(executionLogs, fmt.Sprintf("❌ %s %s 风险降低待重试: %v", dec.Action, dec.Symbol, err))
				ti.handleRiskReductionRetry(dec, err, "未消费该信号、未关闭映射；系统将使用活动映射中的精确合约继续重试。")
			} else if errors.Is(err, trader.ErrQuantityBelowMinimum) &&
				ordinaryLeaderRiskIncreaseKind(dec) != "" {
				ti.deferOrdinaryLeaderCatchup(dec, err)
				executionLogs = append(executionLogs,
					fmt.Sprintf("⏳ %s %s 当前可执行量低于交易所最小量，保留比例差额等待补齐", dec.Action, dec.Symbol))
				ti.saveSignalLog(dec, "partially_filled", err.Error())
			} else if errors.Is(err, trader.ErrPartialCloseSkipped) {
				// 减仓被边界约束跳过（未下单）：不是失败也不是成功。
				// 微量减仓用独立的“无成交提交”推进 source revision 和
				// lastKnownSize，但绝不增加 reduce_count、累计比例或伪造成交；
				// 因此不会跨轮累积，也不会反复重放相同源状态。
				logger.Infof("⏭️ [%s] 跟单减仓跳过（未下单） | %s %s | %v",
					ti.traderID, dec.Action, dec.Symbol, err)
				executionLogs = append(executionLogs,
					fmt.Sprintf("⏭️ %s %s 跳过（未下单）: %v", dec.Action, dec.Symbol, err))
				reasonCode := ""
				switch {
				case errors.Is(err, trader.ErrFollowerPositionMissing):
					reasonCode = "FOLLOWER_POSITION_MISSING"
					if dec.ExecutionIntentID > 0 {
						if updateErr := ti.store.CopyTrade().CommitDetachedLeaderTransition(
							dec.ExecutionIntentID, ti.traderID, dec.LeaderPosID, dec.SourceRevision,
							dec.LeaderPosSize, reasonCode,
						); updateErr != nil {
							ti.deferSourceTransitionRevalidation(dec, reasonCode, updateErr)
							reasonCode = "SOURCE_REVALIDATION_REQUIRED"
							logger.Errorf("❌ [%s] 跟随仓位缺失后的脱离提交失败: %v", ti.traderID, updateErr)
						} else {
							dec.ExecutionStatus = store.ExecutionIntentSkipped
							dec.ExecutionReasonCode = "FOLLOWER_POSITION_MISSING"
						}
					}
				case errors.Is(err, trader.ErrPartialCloseSubLot):
					reasonCode = "SKIPPED_SUBLOT"
				case errors.Is(err, trader.ErrPartialCloseWouldFlatten):
					reasonCode = "SKIPPED_PARTIAL_WOULD_FLATTEN"
				case errors.Is(err, trader.ErrPartialCloseBelowMinimum):
					reasonCode = "SKIPPED_REDUCE_BELOW_EXCHANGE_MINIMUM"
				default:
					// Unknown skip categories are not source acknowledgements.
					// Preserve the transition for a healthy replay instead of
					// silently advancing the mapping on an untyped error.
					reasonCode = "PARTIAL_CLOSE_REVALIDATION_REQUIRED"
					ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, reasonCode, err.Error())
					if ti.engine != nil {
						ti.engine.UnmarkDecisionSources(dec)
					}
				}
				if reasonCode != "" && dec.ExecutionStatus != store.ExecutionIntentSkipped &&
					reasonCode != "PARTIAL_CLOSE_REVALIDATION_REQUIRED" && reasonCode != "SOURCE_REVALIDATION_REQUIRED" {
					if dec.ExecutionIntentID > 0 {
						if updateErr := ti.store.CopyTrade().CommitSkippedLeaderTransition(
							dec.ExecutionIntentID, ti.traderID, dec.LeaderPosID, dec.SourceRevision,
							dec.LeaderPosSize, reasonCode,
						); updateErr != nil {
							skipReasonCode := reasonCode
							ti.deferSourceTransitionRevalidation(dec, skipReasonCode, updateErr)
							reasonCode = "SOURCE_REVALIDATION_REQUIRED"
							logger.Errorf("❌ [%s] 无成交减仓原子推进失败: %v", ti.traderID, updateErr)
						} else {
							dec.ExecutionStatus = store.ExecutionIntentSkipped
							dec.ExecutionReasonCode = reasonCode
						}
					}
				}
				signalStatus := "skipped"
				if dec.ExecutionStatus == store.ExecutionIntentReconciling {
					signalStatus = "reconciling"
				}
				ti.saveSignalLog(dec, signalStatus, err.Error())
			} else if errors.Is(err, errCopyGuardRiskPreflight) {
				// Price/catalog/database failures are not a source
				// acknowledgement. Keep the canonical pre-submit intent
				// reclaimable and release the snapshot de-dup key so the next
				// healthy poll can retry the same transition.
				reasonCode := ReasonCodeOf(err)
				if reasonCode == "" {
					reasonCode = "PRECHECK_INFRASTRUCTURE"
				}
				ti.transitionExecutionIntent(dec, store.ExecutionIntentFailed, reasonCode, err.Error())
				if ti.engine != nil {
					ti.engine.UnmarkDecisionSources(dec)
				}
				if dec.CurrentPositionTaskID > 0 && reasonCode == "SOURCE_SUPERSEDED" {
					// A one-shot current-position authorization is never replayed.
					executionLogs = append(executionLogs, fmt.Sprintf("⏹ %s %s 本次复制授权已结束，未下单（该仓位下次可重新勾选）: %v", dec.Action, dec.Symbol, err))
				} else {
					executionLogs = append(executionLogs, fmt.Sprintf("⏳ %s %s 下单前置条件暂不可用，保留源变化等待重放: %v", dec.Action, dec.Symbol, err))
				}
				ti.saveSignalLog(dec, "reconciling", err.Error())
			} else if ti.shouldReplayPreSubmitFailure(dec, err) {
				// The adapter was never called because durable attempt
				// preparation failed. Keep the source transition replayable
				// and do not count it as a venue/mapping circuit-breaker
				// failure.
				ti.transitionExecutionIntent(dec, store.ExecutionIntentFailed, "PRE_SUBMIT", err.Error())
				if ti.engine != nil {
					ti.engine.UnmarkDecisionSources(dec)
				}
				executionLogs = append(executionLogs, fmt.Sprintf("⏳ %s %s 下单记录暂不可用，未触达交易所并等待源变化重放: %v", dec.Action, dec.Symbol, err))
				ti.saveSignalLog(dec, "reconciling", err.Error())
			} else if ti.isBenignCloseError(dec, err) {
				if ti.benignCloseConfirmedFlat(dec) {
					if ti.handleBenignCloseFailure(dec, err) {
						ti.transitionExecutionIntent(dec, store.ExecutionIntentSkipped, "POSITION_ALREADY_FLAT", err.Error())
						executionLogs = append(executionLogs,
							fmt.Sprintf("🟡 %s %s silent_close (本地仓位已不存在，自动回收映射): %v",
								dec.Action, dec.Symbol, err))
					} else {
						executionLogs = append(executionLogs,
							fmt.Sprintf("⏳ %s %s 空仓已确认，但本地周期收尾未完成并等待重试: %v",
								dec.Action, dec.Symbol, err))
					}
				} else {
					ti.transitionExecutionIntent(dec, store.ExecutionIntentFailed, "FLATNESS_NOT_CONFIRMED", err.Error())
					executionLogs = append(executionLogs,
						fmt.Sprintf("❌ %s %s 无仓错误未通过实时空仓确认，风险降低待重试: %v",
							dec.Action, dec.Symbol, err))
					ti.handleRiskReductionRetry(dec, err, "交易所实时仓位查询未确认空仓；未消费信号、未关闭映射，等待下一轮重试。")
				}
			} else if ti.reconcileExistingCopyPosition(dec, err) {
				if dec.ExecutionStatus == store.ExecutionIntentFilled || dec.ExecutionStatus == store.ExecutionIntentProtected {
					action.Success = true
					action.Error = ""
					executionLogs = append(executionLogs, fmt.Sprintf("🟡 %s %s 已通过交易所订单/仓位对账恢复", dec.Action, dec.Symbol))
					ti.saveSignalLog(dec, "executed", "reconciled existing position")
				} else {
					action.Success = false
					action.Error = "exchange reconciliation pending"
					executionLogs = append(executionLogs, fmt.Sprintf("⏳ %s %s 已有同向仓位，等待规范订单对账", dec.Action, dec.Symbol))
					ti.saveSignalLog(dec, "reconciling", action.Error)
				}
			} else if classifyExecutionFailure(err) == "INSUFFICIENT_MARGIN" &&
				!isRetryableExecutionError(err) &&
				ordinaryLeaderRiskIncreaseKind(dec) != "" {
				ti.deferOrdinaryLeaderCatchup(dec, err)
				executionLogs = append(executionLogs, fmt.Sprintf("⏳ %s %s 保证金不足，保留普通比例差额等待限时补齐", dec.Action, dec.Symbol))
				ti.saveSignalLog(dec, "partially_filled", err.Error())
			} else {
				// 瞬态错误（限流/读阶段失败，保证订单未进交易所）重试耗尽：
				// 释放引擎侧 fill 去重标记，让下轮 poll 重放该信号
				// （fill 仍在回看窗口内时可恢复；非瞬态错误不重放，避免死循环）。
				if isRetryableExecutionError(err) && ti.engine != nil {
					ti.engine.UnmarkDecisionSources(dec)
					logger.Warnf("🔁 [%s] 瞬态失败重试耗尽，已释放去重标记等待重放 | %s %s fillID=%s",
						ti.traderID, dec.Action, dec.Symbol, dec.SourceFillID)
				}
				sourceHandled := ti.finishFailedLeaderSource(dec, err)
				if !sourceHandled {
					ti.transitionExecutionIntent(dec, store.ExecutionIntentFailed, classifyExecutionFailure(err), err.Error())
				}
				traderName := ti.traderDisplayName()
				logger.Errorf("❌ [%s/%s] 跟单执行失败 | %s %s | error=%v",
					traderName, ti.traderID, dec.Action, dec.Symbol, err)
				executionLogs = append(executionLogs, fmt.Sprintf("❌ %s %s 失败: %v", dec.Action, dec.Symbol, err))
				ti.saveSignalLog(dec, "failed", err.Error())
				alertKey := ti.execFailureDedupKey(dec, err)

				// 异步发送邮件告警（未启用通知器时为 no-op，零阻塞、零副作用）
				notifier.Notify(notifier.Alert{
					Category:   "copy_trade",
					TraderID:   ti.traderID,
					TraderName: traderName,
					Title:      fmt.Sprintf("%s | %s %s 失败", traderName, dec.Action, dec.Symbol),
					Body:       ti.buildExecFailureAlertBody(dec, err, traderName),
					RateKey:    alertKey,
					DedupKey:   alertKey,
					Fields: map[string]string{
						"TraderName":  traderName,
						"Provider":    string(ti.engine.config.ProviderType),
						"Leader":      ti.engine.config.LeaderID,
						"Action":      dec.Action,
						"Symbol":      dec.Symbol,
						"EntryPrice":  fmt.Sprintf("%.4f", dec.EntryPrice),
						"PositionUSD": fmt.Sprintf("%.2f", dec.PositionSizeUSD),
						"Leverage":    fmt.Sprintf("%dx", dec.Leverage),
						"MarginMode":  dec.MarginMode,
						"LeaderPosID": dec.LeaderPosID,
						"Reason":      err.Error(),
					},
				})

				// 🔧 连续失败熔断（防御兜底）：
				// 同一 leaderPosID 连续失败 ≥ 阈值 → 主动 CloseMapping 并发熔断告警，
				// 避免良性错误关键字未覆盖的新错误形态导致死循环。
				if !sourceHandled {
					ti.checkAndTripMappingCircuit(dec, err)
				}
			}
		} else {
			action.Success = true
			duration := time.Since(startTime).Milliseconds()
			logger.Infof("🟡 [%s] 交易所成交已确认，正在提交本地生命周期 | %s %s | 耗时=%dms",
				ti.traderID, dec.Action, dec.Symbol, duration)
			// 执行成功后更新仓位映射。Copy Guard 重入必须把 mapping、cycle
			// 和新 attempt 原子提交；提交失败时绝不能继续按一个错误 attempt
			// 编号挂保护单，也不能把该成交伪装为完整成功。
			postFillCommitted := true
			if ti.engine.config.RiskPolicyVersion >= 4 && strings.Contains(dec.Reasoning, "reentry") {
				if commitErr := ti.commitCopyGuardReentryFill(dec); commitErr != nil {
					postFillCommitted = false
					action.Success = false
					action.Error = commitErr.Error()
					ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "LOCAL_COMMIT_PENDING", commitErr.Error())
					ti.handleReentryLifecycleCommitFailure(dec, commitErr)
				}
			} else if dec.ExecutionIntentID > 0 {
				ti.adoptVenueMarginMode(dec)
				if commitErr := ti.commitAcknowledgedLeaderExecution(dec); commitErr != nil {
					postFillCommitted = false
					action.Success = false
					action.Error = commitErr.Error()
					ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "LOCAL_COMMIT_PENDING", commitErr.Error())
					logger.Errorf("❌ [%s] 交易所已成交但本地 mapping/intent 原子提交失败 | intent=%d: %v", ti.traderID, dec.ExecutionIntentID, commitErr)
				} else {
					refreshed, refreshErr := ti.store.CopyTrade().GetExecutionIntentByID(dec.ExecutionIntentID)
					if refreshErr != nil {
						postFillCommitted = false
						action.Success = false
						action.Error = refreshErr.Error()
						ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "LOCAL_COMMIT_READBACK_FAILED", refreshErr.Error())
					} else {
						dec.ExecutionStatus = refreshed.Status
					}
					if postFillCommitted && dec.ExecutionStatus == store.ExecutionIntentPartiallyFilled {
						dec.ExecutionReasonCode = "CATCHUP_PENDING"
						ti.transitionExecutionIntent(dec, store.ExecutionIntentPartiallyFilled, "CATCHUP_PENDING", "")
					}
					if postFillCommitted {
						ti.updatePositionMapping(dec, true)
					}
				}
			} else {
				ti.updatePositionMapping(dec)
				ti.transitionExecutionIntent(dec, store.ExecutionIntentFilled, "", "")
			}

			if postFillCommitted {
				logger.Infof("✅ [%s] 跟单生命周期提交成功 | %s %s | 耗时=%dms", ti.traderID, dec.Action, dec.Symbol, duration)
				executionLogs = append(executionLogs, fmt.Sprintf("✅ %s %s 成功 (耗时 %dms)", dec.Action, dec.Symbol, duration))
				signalStatus := "executed"
				if dec.ExecutionStatus == store.ExecutionIntentPartiallyFilled {
					signalStatus = "partially_filled"
				}
				ti.saveSignalLog(dec, signalStatus, "")
				// 🛑 v3 风控：开仓/加仓/部分减仓 → 用实际成交均价精确重挂 SL
				// 平仓不重挂（仓位已经全清空）
				// 设计：放在 mapping 更新后，保证后续 SL 触发对账能找到正确的 active mapping
				ti.queueProtectionRefresh(dec)
				// Ordinary leader protection is independent from the configured
				// AI decision mode. Only a real AI reentry needs the additional
				// candidate/protection commit barrier.
				if strings.EqualFold(dec.CopyTradeAction, "ai_reentry") ||
					(dec.CopyTradeAction == "" && strings.Contains(strings.ToLower(dec.Reasoning), "reentry")) {
					ti.enforceAIReentryProtection(dec)
				}
			} else {
				executionLogs = append(executionLogs, fmt.Sprintf("🟡 %s %s 已成交但本地终态待对账", dec.Action, dec.Symbol))
				ti.saveSignalLog(dec, "reconciling", action.Error)
			}

			// 🔧 成功一次即清零连续失败计数；下次再失败重新累计
			if postFillCommitted && ti.store != nil && dec.LeaderPosID != "" {
				if rerr := ti.store.CopyTrade().ResetMappingFailure(ti.traderID, dec.LeaderPosID); rerr != nil {
					logger.Debugf("[%s] 清零失败计数失败（不影响主流程）: %v", ti.traderID, rerr)
				}
			}

			// 📨 Binance 跟单成功动作邮件通知（PR-Notify-1）
			//
			// 触发条件（同时满足）：
			//   1. 跟单数据源 = Binance（OKX / Hyperliquid 不发，作用域隔离）
			//   2. NOTIFY_BINANCE_COPY_ACTION_ENABLED=true（全局 env 开关，默认关）
			//   3. 全局 notifier 已启用（NOTIFY_EMAIL_ENABLED=true + SMTP 完整）
			//
			// 限流粒度（L1 精修）：<traderID>|<symbol>|<action>
			//   - 同动作 60s 内最多 1 封（避免领航员高频加仓邮件爆量）
			//   - 不同动作（如 open_long 与 close_long）互不压制
			//
			// 与失败/熔断/凭证告警互斥共存：成功路径走这里，失败路径走上面的告警分支。
			if postFillCommitted && ti.engine.config.ProviderType == ProviderBinance && notifier.CopyTradeActionEnabled() {
				ti.sendCopyActionAlert(dec, duration)
			}
		}
		if err != nil && !dec.ExchangeFillConfirmed && dec.FilledQuantity <= 0 &&
			(dec.ExecutionStatus == store.ExecutionIntentFailed || dec.ExecutionStatus == store.ExecutionIntentSkipped) {
			_ = ti.store.ReentryAI().ReleaseCopyGuardIntentRisk(dec.ExecutionIntentID)
		}

		action.ExecutionIntentID = dec.ExecutionIntentID
		action.SourceFillID = dec.SourceFillID
		action.LeaderPosID = dec.LeaderPosID
		action.SourceRevision = dec.SourceRevision
		action.RequestedQuantity = dec.RequestedQuantity
		action.QuantizedQuantity = dec.QuantizedQuantity
		action.FilledQuantity = dec.FilledQuantity
		action.ClientOrderID = dec.ClientOrderID
		action.ExchangeOrderID = dec.ExchangeOrderID
		action.ExchangeOrderState = dec.ExchangeOrderState
		action.ExecutionStatus = dec.ExecutionStatus
		action.ExecutionReasonCode = dec.ExecutionReasonCode
		if dec.LeaderPosID != "" {
			if cycle, cycleErr := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID); cycleErr == nil && cycle != nil {
				action.ProtectionStatus = cycle.ProtectionStatus
				action.ProtectionCoverage = cycle.ProtectionCoverage
			}
		}
		if action.Success && dec.ExecutionIntentID > 0 {
			switch dec.ExecutionStatus {
			case store.ExecutionIntentProtected, store.ExecutionIntentFilled, store.ExecutionIntentSkipped:
			default:
				action.Success = false
				if action.Error == "" {
					action.Error = dec.ExecutionReasonCode
				}
			}
		}
		if dec.FilledQuantity > 0 {
			action.Quantity = dec.FilledQuantity
		} else if dec.QuantizedQuantity > 0 {
			action.Quantity = dec.QuantizedQuantity
		}
		decisionActions = append(decisionActions, action)
	}

	if repeatedPending && len(fullDec.Decisions) == 1 {
		logger.Debugf("📝 [%s] 待核实指令重放，%s 内已记录过，跳过重复决策记录", ti.traderID, pendingRecordInterval)
		return
	}
	// 保存到 decision_records 表，复用现有日志系统
	ti.saveDecisionRecord(fullDec, decisionActions, executionLogs)
}

const pendingRecordInterval = 10 * time.Minute

// pendingRecordedRecently reports whether this blocked intent already had a
// decision record within pendingRecordInterval, and remembers this one if not.
func (ti *TraderIntegration) pendingRecordedRecently(intentID int64) bool {
	if intentID <= 0 {
		return false
	}
	ti.pendingRecordMu.Lock()
	defer ti.pendingRecordMu.Unlock()
	if ti.pendingRecordAt == nil {
		ti.pendingRecordAt = make(map[int64]time.Time)
	}
	if last, ok := ti.pendingRecordAt[intentID]; ok && time.Since(last) < pendingRecordInterval {
		return true
	}
	for id, at := range ti.pendingRecordAt {
		if time.Since(at) > time.Hour {
			delete(ti.pendingRecordAt, id)
		}
	}
	ti.pendingRecordAt[intentID] = time.Now()
	return false
}

// preservePreSubmitExecutionFailure adds durable phase evidence to errors
// raised after the recorder was bound but before its callback successfully
// prepared an order attempt. At that point the adapter cannot have been called,
// so the canonical source transition is safe to replay. Once the callback sets
// SUBMITTED, every later error keeps its original classification and must use
// exchange reconciliation/idempotency instead.
func preservePreSubmitExecutionFailure(dec *decision.Decision, err error) error {
	if err == nil || dec == nil || dec.ExecutionIntentID <= 0 || dec.BeforeOrderSubmit == nil ||
		(dec.ExecutionStatus != "" && dec.ExecutionStatus != store.ExecutionIntentReserved) ||
		ReasonCodeOf(err) != "" {
		return err
	}
	return &ReasonCodedError{Code: "PRE_SUBMIT", Cause: err}
}

func (ti *TraderIntegration) recordAIReentrySubmitted(dec *decision.Decision) {
	if dec == nil || ti.store == nil || ti.engine == nil || ti.engine.config == nil || !strings.Contains(dec.Reasoning, "reentry") {
		return
	}
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if err != nil {
		return
	}
	if cfg := copyGuardLifecycleConfig(cycle, ti.engine.config); cfg == nil || cfg.RiskReentryDecisionMode != "ai_guarded" {
		return
	}
	metadata := map[string]interface{}{"attempt_no": cycle.ReentryCount + 1, "intent_id": dec.ExecutionIntentID, "client_order_id": dec.ClientOrderID}
	if candidate, candidateErr := ti.store.ReentryAI().GetReentryCandidateByCycle(cycle.ID); candidateErr == nil {
		metadata["candidate_id"] = candidate.ID
		metadata["analysis_id"] = candidate.LastAnalysisID
		metadata["decision_generation"] = candidate.DecisionGeneration
	}
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_SUBMITTED", Price: dec.EntryPrice, Notional: dec.PositionSizeUSD, Metadata: metadata})
}

func (ti *TraderIntegration) preflightSmartMoneyExecutionInstrument(dec *decision.Decision) error {
	if ti.engine == nil || !ti.engine.isSmartMoneyMode() || dec == nil {
		return nil
	}
	if dec.Action != "open_long" && dec.Action != "open_short" {
		return nil
	}
	resolver, ok := ti.executor.(trader.ExecutionInstrumentResolver)
	if !ok {
		return fmt.Errorf("%w: execution venue has no exact instrument resolver", trader.ErrExecutionInstrumentUnsupported)
	}
	inst, err := resolver.ResolveExecutionInstrument(dec.Symbol)
	if err != nil {
		return fmt.Errorf("%w: %v", trader.ErrExecutionInstrumentUnsupported, err)
	}
	if ti.store != nil && dec.LeaderPosID != "" {
		_ = ti.store.CopyTrade().ClearUnsupportedExecutionInstrument(ti.traderID, dec.LeaderPosID)
	}
	dec.SourceSymbol = inst.SourceSymbol
	dec.ExecutionSymbol = inst.NativeSymbol
	dec.ExecutionSettleAsset = inst.SettleAsset
	return nil
}

// preflightLeaderCopyQuantity is the final venue-price quantity boundary for a
// normal leader open/add. Copy Guard does not resize these source transitions:
// initial open alone may be promoted to the venue's exact minimum, while an
// independently sub-minimum add is acknowledged and skipped.
func (ti *TraderIntegration) preflightLeaderCopyQuantity(dec *decision.Decision) error {
	if dec == nil || ti.engine == nil || ti.engine.config == nil ||
		!dec.IsCopyTrade ||
		(dec.Action != "open_long" && dec.Action != "open_short") ||
		strings.EqualFold(dec.CopyTradeAction, "ai_reentry") ||
		strings.Contains(strings.ToLower(dec.Reasoning), "reentry") {
		return nil
	}
	priceProvider, ok := ti.executor.(StopLossManager)
	if !ok {
		return leaderCopyPreflightError("PRECHECK_PRICE_UNAVAILABLE", "fresh execution price provider unavailable")
	}
	price, err := priceProvider.GetMarketPrice(dec.Symbol)
	if err != nil || price <= 0 {
		return leaderCopyPreflightError("PRECHECK_PRICE_UNAVAILABLE", "fresh execution price unavailable: %v", err)
	}
	resolver, ok := ti.executor.(trader.ExecutionInstrumentResolver)
	if !ok {
		return leaderCopyPreflightError("PRECHECK_INSTRUMENT_UNAVAILABLE", "execution quantity resolver unavailable")
	}
	inst, err := resolver.ResolveExecutionInstrument(dec.Symbol)
	if err != nil || inst == nil {
		if err != nil {
			return &ReasonCodedError{Code: "PRECHECK_INSTRUMENT_UNAVAILABLE", Cause: fmt.Errorf("%w: resolve execution quantity: %w", errCopyGuardRiskPreflight, err)}
		}
		return leaderCopyPreflightError("PRECHECK_INSTRUMENT_UNAVAILABLE", "resolve execution quantity returned no instrument")
	}
	if dec.TargetPositionSizeUSD <= 0 {
		dec.TargetPositionSizeUSD = dec.PositionSizeUSD
	}
	requestedQuantity := dec.PositionSizeUSD / price
	kind := trader.QuantityInitialOpen
	if strings.EqualFold(dec.CopyTradeAction, "catchup") {
		kind = trader.QuantityCatchup
	} else if strings.EqualFold(dec.CopyTradeAction, "add") ||
		(dec.CopyTradeAction == "" && strings.Contains(strings.ToLower(dec.Reasoning), "add")) {
		kind = trader.QuantityAdd
	}
	minimumExecutable, minimumErr := trader.MinimumExecutableQuantity(inst, price)
	if minimumErr != nil {
		return leaderCopyPreflightError("PRECHECK_INVALID_QUANTITY", "resolve execution minimum: %v", minimumErr)
	}
	initializeCatchupPolicy := func() error {
		if dec.ExecutionIntentID <= 0 {
			return nil
		}
		windowSeconds := ti.engine.config.CopyCatchupWindowSeconds
		if windowSeconds <= 0 {
			windowSeconds = 60
		}
		return ti.store.CopyTrade().InitializeExecutionCatchupPolicy(
			dec.ExecutionIntentID, time.Now().Add(time.Duration(windowSeconds)*time.Second), price,
		)
	}
	quantized, err := trader.QuantizeOrderIntentAtPrice(inst, requestedQuantity, price, kind)
	dec.RequestedQuantity = requestedQuantity
	if err != nil {
		if dec.ExecutionIntentID > 0 {
			if persistErr := ti.store.CopyTrade().UpdateExecutionIntentQuantityConstraints(
				dec.ExecutionIntentID, requestedQuantity, 0, inst.BaseQuantityStep,
				inst.MinBaseQuantity, inst.MinNotional, minimumExecutable,
			); persistErr != nil {
				return leaderCopyPreflightError("PRECHECK_PERSISTENCE_FAILED", "persist rejected quantity constraints: %v", persistErr)
			}
			if persistErr := initializeCatchupPolicy(); persistErr != nil {
				return leaderCopyPreflightError("PRECHECK_PERSISTENCE_FAILED", "persist rejected quantity catch-up policy: %v", persistErr)
			}
		}
		return &ReasonCodedError{Code: "MIN_NOTIONAL", Cause: fmt.Errorf("%w: quantity preflight: %w", errCopyGuardRiskPreflight, err)}
	}
	quantizedNotional := quantized.Quantized * price
	dec.QuantizedQuantity = quantized.Quantized
	dec.QuantityStepOverride = quantized.StepOverride
	dec.PositionSizeUSD = quantizedNotional
	reasonCode := ""
	if kind == trader.QuantityInitialOpen && quantized.UsedMinimum {
		reasonCode = "OPEN_PROMOTED_TO_EXCHANGE_MINIMUM"
		dec.ExecutionReasonCode = reasonCode
	}
	if dec.ExecutionIntentID > 0 {
		if err := ti.store.CopyTrade().UpdateExecutionIntentQuantityConstraints(
			dec.ExecutionIntentID, requestedQuantity, quantized.Quantized, inst.BaseQuantityStep,
			inst.MinBaseQuantity, inst.MinNotional, minimumExecutable,
		); err != nil {
			return leaderCopyPreflightError("PRECHECK_PERSISTENCE_FAILED", "persist execution quantity constraints: %v", err)
		}
		if kind != trader.QuantityCatchup {
			if err := ti.store.CopyTrade().UpdateExecutionIntent(dec.ExecutionIntentID, store.ExecutionIntentReserved, reasonCode, "", "", requestedQuantity, quantized.Quantized, 0); err != nil {
				return leaderCopyPreflightError("PRECHECK_PERSISTENCE_FAILED", "persist final quantity: %v", err)
			}
		}
		if err := initializeCatchupPolicy(); err != nil {
			return leaderCopyPreflightError("PRECHECK_PERSISTENCE_FAILED", "persist catch-up policy: %v", err)
		}
	}
	return nil
}

func (ti *TraderIntegration) commitAcknowledgedLeaderExecution(dec *decision.Decision) error {
	if dec == nil || ti.engine == nil || ti.engine.config == nil {
		return fmt.Errorf("missing leader execution context")
	}
	isAdd := strings.EqualFold(dec.CopyTradeAction, "add") || strings.Contains(strings.ToLower(dec.Reasoning), "add")
	if !isAdd && (dec.Action == "open_long" || dec.Action == "open_short") {
		if mapping, err := ti.store.CopyTrade().GetActiveMapping(ti.traderID, dec.LeaderPosID); err == nil && mapping != nil {
			isAdd = true
		}
	}
	side := "long"
	if strings.HasSuffix(dec.Action, "_short") {
		side = "short"
	}
	filledNotional := dec.PositionSizeUSD
	if dec.CopyTradeAction == "" && (dec.Action == "open_long" || dec.Action == "open_short") {
		dec.CopyTradeAction = "open"
		if isAdd {
			dec.CopyTradeAction = "add"
		}
	}
	if dec.FilledQuantity > 0 && dec.EntryPrice > 0 {
		filledNotional = dec.FilledQuantity * dec.EntryPrice
	}
	commit := store.LeaderExecutionCommit{
		IntentID: dec.ExecutionIntentID, TraderID: ti.traderID, LeaderID: ti.engine.config.LeaderID,
		LeaderPosID: dec.LeaderPosID, SourceRevision: dec.SourceRevision, Action: dec.Action, IsAdd: isAdd,
		Symbol: dec.Symbol, Side: side, MarginMode: dec.MarginMode,
		SourceSymbol: dec.SourceSymbol, ExecutionSymbol: dec.ExecutionSymbol,
		SourceQuoteAsset: dec.ValueCurrency, ExecutionSettleAsset: dec.ExecutionSettleAsset,
		LeaderTargetSize: dec.LeaderPosSize, FillPrice: dec.EntryPrice, FilledQuantity: dec.FilledQuantity,
		FilledNotional: filledNotional, ClientOrderID: dec.ClientOrderID,
		ExchangeOrderID: dec.ExchangeOrderID, ExchangeState: dec.ExchangeOrderState,
		AttemptQuantity: dec.QuantizedQuantity,
		OrderTerminal:   isTerminalExchangeOrderState(dec.ExchangeOrderState),
	}
	if !isAdd && (dec.Action == "open_long" || dec.Action == "open_short") &&
		usesV4CopyGuardRisk(ti.engine.config) {
		commit.InitialCopyGuard = &store.InitialCopyGuardLifecycle{
			PolicySnapshot:   ti.policySnapshot,
			LeaderEntryPrice: dec.EntryPrice,
			AccountEquity:    ti.executionEquityEvidence(dec),
			ATRAtEntry:       ti.copyGuardEntryATR(dec.Symbol, dec.EntryPrice),
		}
	}
	return ti.store.CopyTrade().CommitLeaderExecutionFill(commit)
}

func (ti *TraderIntegration) commitUnsupportedExecutionTransition(dec *decision.Decision, reasonCode string) error {
	if dec == nil || ti.store == nil || ti.engine == nil || ti.engine.config == nil || dec.ExecutionIntentID <= 0 {
		return fmt.Errorf("missing unsupported execution transition context")
	}
	if strings.EqualFold(dec.CopyTradeAction, "add") ||
		(dec.CopyTradeAction == "" && strings.Contains(strings.ToLower(dec.Reasoning), "add")) {
		return ti.store.CopyTrade().CommitSkippedLeaderTransition(
			dec.ExecutionIntentID, ti.traderID, dec.LeaderPosID, dec.SourceRevision,
			dec.LeaderPosSize, reasonCode,
		)
	}
	return ti.commitIgnoredOpenLeaderTransition(dec, reasonCode)
}

func (ti *TraderIntegration) commitIgnoredOpenLeaderTransition(dec *decision.Decision, reasonCode string) error {
	if dec == nil || ti.store == nil || ti.engine == nil || ti.engine.config == nil || dec.ExecutionIntentID <= 0 {
		return fmt.Errorf("missing ignored open transition context")
	}
	side := "long"
	if dec.Action == "open_short" {
		side = "short"
	}
	return ti.store.CopyTrade().CommitIgnoredLeaderTransition(store.IgnoredLeaderTransition{
		IntentID: dec.ExecutionIntentID, TraderID: ti.traderID, LeaderID: ti.engine.config.LeaderID,
		LeaderPosID: dec.LeaderPosID, SourceRevision: dec.SourceRevision, Symbol: dec.Symbol,
		Side: side, MarginMode: dec.MarginMode, LeaderTargetSize: dec.LeaderPosSize, ReasonCode: reasonCode,
	})
}

// ordinaryLeaderRiskIncreaseKind returns the no-fill source action whose
// lifecycle must be acknowledged after a definitive venue business rejection.
// AI reentry has its own retry/candidate state machine and is intentionally
// excluded.
func ordinaryLeaderRiskIncreaseKind(dec *decision.Decision) string {
	if dec == nil || dec.ExecutionIntentID <= 0 ||
		(dec.Action != "open_long" && dec.Action != "open_short") ||
		strings.EqualFold(dec.CopyTradeAction, "ai_reentry") ||
		(dec.CopyTradeAction == "" && strings.Contains(strings.ToLower(dec.Reasoning), "reentry")) {
		return ""
	}
	if strings.EqualFold(dec.CopyTradeAction, "add") ||
		(dec.CopyTradeAction == "" && strings.Contains(strings.ToLower(dec.Reasoning), "add")) {
		return "add"
	}
	return "open"
}

func (ti *TraderIntegration) deferOrdinaryLeaderCatchup(dec *decision.Decision, cause error) {
	if dec == nil || ti.store == nil || ordinaryLeaderRiskIncreaseKind(dec) == "" {
		return
	}
	message := ""
	if cause != nil {
		message = cause.Error()
	}
	ti.transitionExecutionIntent(dec, store.ExecutionIntentPartiallyFilled,
		"CATCHUP_WAITING_MARGIN", message)
}

func (ti *TraderIntegration) supersedeOlderOrdinaryCatchup(dec *decision.Decision) error {
	if dec == nil || ti.store == nil || dec.ExecutionIntentID <= 0 || dec.LeaderPosID == "" ||
		dec.SourceRevision <= 0 || !dec.IsCopyTrade ||
		strings.EqualFold(dec.CopyTradeAction, "ai_reentry") ||
		strings.Contains(strings.ToLower(dec.Reasoning), "reentry") {
		return nil
	}
	intents, err := ti.store.CopyTrade().ListUnfinishedExecutionIntents(ti.traderID)
	if err != nil {
		return leaderCopyPreflightError("PRECHECK_PERSISTENCE_FAILED", "read prior proportional gaps: %v", err)
	}
	for _, prior := range intents {
		if prior == nil || prior.ID == dec.ExecutionIntentID ||
			prior.LeaderPosID != dec.LeaderPosID ||
			prior.SourceRevision >= dec.SourceRevision ||
			prior.Status != store.ExecutionIntentPartiallyFilled {
			continue
		}
		reasonCode := "CATCHUP_SKIPPED_NO_FILL"
		if prior.FilledQuantity > 0 {
			reasonCode = "CATCHUP_RESIDUAL_SUPERSEDED"
		}
		detail := fmt.Sprintf("leader source revision advanced from %d to %d", prior.SourceRevision, dec.SourceRevision)
		_, err = ti.store.CopyTrade().SettleOrdinaryCatchupTransition(store.OrdinaryCatchupSettlement{
			IntentID: prior.ID, TraderID: ti.traderID,
			LeaderID: ti.engine.config.LeaderID, ReasonCode: reasonCode, Detail: detail,
		})
		if errors.Is(err, store.ErrOrdinaryCatchupUnsettled) {
			pendingReason := "CATCHUP_RECONCILIATION_PENDING"
			if dec.Action == "close_long" || dec.Action == "close_short" {
				pendingReason = "LEADER_CLOSE_RECONCILIATION_PENDING"
			}
			_ = ti.store.CopyTrade().MarkOrdinaryCatchupReconciliationPending(
				prior.ID, ti.traderID, pendingReason, detail)
		}
		if err != nil && !errors.Is(err, store.ErrOrdinaryCatchupUnsettled) && reducesFollowerRisk(dec) {
			// Only local bookkeeping failed (no live catch-up order): a close or
			// reduction must never wait on it. A live order still blocks, so a
			// late fill cannot outlive the exit; the watchdog backs that case.
			logger.Warnf("⚠️ [%s] 旧补仓结算失败，平仓/减仓优先继续执行 | intent=%d posId=%s next=%s: %v",
				ti.traderID, prior.ID, dec.LeaderPosID, dec.Action, err)
			continue
		}
		if err != nil {
			return leaderCopyPreflightError("PRECHECK_PERSISTENCE_FAILED", "retire prior proportional gap: %v", err)
		}
	}
	return nil
}

func reducesFollowerRisk(dec *decision.Decision) bool {
	return strings.HasPrefix(dec.Action, "close_") || strings.HasPrefix(dec.Action, "reduce_")
}

func (ti *TraderIntegration) deferSourceTransitionRevalidation(dec *decision.Decision, originalReason string, cause error) {
	if dec == nil {
		return
	}
	message := strings.TrimSpace(originalReason)
	if cause != nil {
		if message != "" {
			message += ": "
		}
		message += cause.Error()
	}
	ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "SOURCE_REVALIDATION_REQUIRED", message)
	if ti.engine != nil {
		ti.engine.UnmarkDecisionSources(dec)
	}
}

func (ti *TraderIntegration) handleUnsupportedExecutionInstrument(dec *decision.Decision, cause error, status string) {
	if dec == nil || ti.store == nil || ti.engine == nil || ti.engine.config == nil {
		return
	}
	copyStore := ti.store.CopyTrade()
	venue := ""
	if ti.executor != nil {
		venue = fmt.Sprintf("%T", ti.executor)
	}
	if err := copyStore.MarkUnsupportedExecutionInstrument(ti.traderID, dec.LeaderPosID, dec.Symbol, venue, cause.Error()); err != nil {
		logger.Warnf("⚠️ [%s] 保存不支持合约状态失败: %v", ti.traderID, err)
	}
	handling := "执行意图与源 revision 已原子记录为跳过；不会回退到其他结算币种"
	if status == "reconciling" {
		handling = "跳过状态未能原子提交；已保留源变化并进入对账，后续不会盲目下单"
	}
	traderName := ti.traderDisplayName()
	dedup := fmt.Sprintf("unsupported_instrument|%s|%s|%d", ti.traderID, dec.Symbol, time.Now().Unix()/3600)
	notifier.Notify(notifier.Alert{
		Category: "copy_trade", TraderID: ti.traderID, TraderName: traderName,
		Title:   fmt.Sprintf("%s | 执行交易所不支持 %s", traderName, dec.Symbol),
		Body:    fmt.Sprintf("领航员: %s\n源合约: %s\n原因: %v\n处理: %s；已有映射的减仓/平仓仍保留。", ti.engine.config.LeaderID, dec.Symbol, cause, handling),
		RateKey: dedup, DedupKey: dedup,
	})
	ti.recordCopyEvent(&store.CopyTradeEvent{
		Category: store.CopyEventCategoryError, EventType: "EXECUTION_INSTRUMENT_UNSUPPORTED",
		Severity: store.CopyEventSeverityWarn, Symbol: dec.Symbol, LeaderPosID: dec.LeaderPosID,
		Status: status, Summary: "执行交易所无精确 base+quote/settle 合约，风险增加未提交",
		Detail: map[string]interface{}{"reason": cause.Error(), "action": dec.Action}, DedupKey: dedup,
	})
}

// shouldReplayPreSubmitFailure preserves durable pre-submit retries without
// shadowing a benign risk-reducing close. The latter must first pass the fresh
// flat-position confirmation path; otherwise a wrapped "position not found"
// repeats forever even though the leader has already closed.
func (ti *TraderIntegration) shouldReplayPreSubmitFailure(dec *decision.Decision, err error) bool {
	return ReasonCodeOf(err) == "PRE_SUBMIT" && !ti.isBenignCloseError(dec, err)
}

// executeDecisionRetryBackoffs 决策执行瞬态失败的重试退避序列。
// 总时长 ≤ 14s：对跟单延迟可接受，且在 consumeDecisions 消费 goroutine 内
// 阻塞执行，天然保持同一 trader 决策的先后顺序。
var executeDecisionRetryBackoffs = []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}

// executeDecisionWithRetry 执行决策，仅对"保证订单未进交易所"的瞬态错误
// 做有界退避重试（见 isRetryableExecutionError）。
//
// 背景（OKX 50011 跟单执行失败）：开仓执行链第一步是 GetPositions 前置读，
// 撞上限流会让整个决策立即失败；而 fill 在引擎层已 markSeen、OKX 路径无
// 快照兜底信号 → 一次读失败 = 该次跟单永久错过。重试耗尽后仍走原有失败
// 分支（告警邮件 / 熔断计数 / v5.1 信号回写），行为不变。
func (ti *TraderIntegration) executeDecisionWithRetry(dec *decision.Decision) error {
	executionDecision := dec
	// DecisionExecutor and AutoTrader use normalized base+quote symbols for
	// position lookup; the concrete exchange adapter owns conversion to native
	// IDs such as BTC-USDC-SWAP. Passing NativeSymbol through this abstraction
	// makes OKX GetPositions (BTCUSDC) impossible to match during reduce/close.
	if dec != nil && dec.SourceSymbol != "" && !strings.EqualFold(dec.SourceSymbol, dec.Symbol) {
		clone := *dec
		clone.Symbol = dec.SourceSymbol
		executionDecision = &clone
	}
	err := ti.executeDecisionUnderRiskExitGate(dec, executionDecision)
	for attempt := 0; err != nil && attempt < len(executeDecisionRetryBackoffs); attempt++ {
		if !isRetryableExecutionError(err) {
			return err
		}
		backoff := executeDecisionRetryBackoffs[attempt]
		logger.Warnf("🔁 [%s] 跟单执行瞬态失败，%v 后重试（第 %d/%d 次） | %s %s | error=%v",
			ti.traderID, backoff, attempt+1, len(executeDecisionRetryBackoffs), dec.Action, dec.Symbol, err)
		select {
		case <-ti.ctx.Done():
			return err
		case <-time.After(backoff):
		}
		err = ti.executeDecisionUnderRiskExitGate(dec, executionDecision)
	}
	if executionDecision != nil && executionDecision != dec {
		dec.MarginMode = executionDecision.MarginMode
		dec.PositionSizeUSD = executionDecision.PositionSizeUSD
		dec.TargetPositionSizeUSD = executionDecision.TargetPositionSizeUSD
		dec.ClientOrderID = executionDecision.ClientOrderID
		dec.ExchangeOrderID = executionDecision.ExchangeOrderID
		dec.RequestedQuantity = executionDecision.RequestedQuantity
		dec.QuantizedQuantity = executionDecision.QuantizedQuantity
		dec.FilledQuantity = executionDecision.FilledQuantity
		dec.ExchangeOrderState = executionDecision.ExchangeOrderState
		dec.ExchangeFillConfirmed = executionDecision.ExchangeFillConfirmed
		dec.QuantityStepOverride = executionDecision.QuantityStepOverride
	}
	return err
}

func (ti *TraderIntegration) bindExecutionAttemptRecorder(dec *decision.Decision) {
	if dec == nil || dec.ExecutionIntentID <= 0 || ti.store == nil {
		return
	}
	intentID := dec.ExecutionIntentID
	dec.OnLeverageConfirmed = func(clientID string, leverage int) {
		if err := ti.store.CopyTrade().RecordCopyGuardLeverageReceipt(intentID, clientID, leverage); err != nil {
			// Audit failure must not veto the leader's order. No future weighted
			// average will be accepted as substitute evidence.
			logger.Errorf("[CopyGuard] leverage receipt persistence failed intent=%d: %v", intentID, err)
		}
	}
	if dec.ExecutionStatus == "" {
		dec.ExecutionStatus = store.ExecutionIntentReserved
	}
	quantityKind := executionAttemptQuantityKind(dec)
	var reentrySubmittedOnce sync.Once
	dec.BeforeOrderSubmit = func(clientOrderID string, quantity float64) error {
		if ti.engine != nil && ti.engine.config != nil &&
			ti.engine.config.ProviderType == ProviderOKX &&
			!validOKXClientOrderID(clientOrderID) {
			return reasonError("PRE_SUBMIT", "invalid OKX client order id")
		}
		if _, err := ti.store.CopyTrade().PrepareExecutionOrderAttemptRecordWithKind(
			intentID, clientOrderID, quantityKind, dec.RequestedQuantity, quantity,
		); err != nil {
			return reasonError("PRE_SUBMIT", "prepare durable execution order attempt: %w", err)
		}
		if quantity > 0 {
			dec.QuantizedQuantity = quantity
		}
		return nil
	}
	dec.BeforeExchangeSubmit = func(clientOrderID string) error {
		if dec.CurrentPositionTaskID > 0 {
			if err := ti.validateCurrentPositionCopy(dec); err != nil {
				return err
			}
		}
		ti.riskExitMu.RLock()
		defer ti.riskExitMu.RUnlock()
		if gate := ti.matchingRiskExitGateLocked(dec); gate != nil && (!isAIReentryDecision(dec) || ti.riskExitGateBlocksReentryLocked(dec, gate)) {
			return errCopyGuardRiskExitGate
		}
		if err := ti.store.CopyTrade().CheckFollowSubmission(intentID); err != nil {
			if errors.Is(err, store.ErrFollowControlChanged) {
				return fmt.Errorf("%w: %v", errManualStopFollowGate, err)
			}
			return reasonError("PRE_SUBMIT", "read durable follow control: %w", err)
		}
		if _, err := ti.store.CopyTrade().MarkExecutionOrderAttemptSubmitted(intentID, clientOrderID); err != nil {
			return reasonError("PRE_SUBMIT", "persist exchange submission boundary: %w", err)
		}
		dec.ExecutionStatus = store.ExecutionIntentSubmitted
		reentrySubmittedOnce.Do(func() {
			ti.recordAIReentrySubmitted(dec)
		})
		return nil
	}
	dec.AfterOrderSubmit = func(clientOrderID string, order map[string]interface{}, submitErr error) {
		ti.observeExecutionFillTime(intentID, order)
		status := store.ExecutionOrderAttemptSubmitted
		lastError := ""
		if submitErr != nil {
			// Venue business rejections are definitive no-fill outcomes.
			// UNKNOWN is reserved for genuinely ambiguous transport results.
			if !isRetryableExecutionError(submitErr) {
				status = store.ExecutionOrderAttemptTerminalNoFill
			} else {
				status = store.ExecutionOrderAttemptUnknown
			}
			lastError = submitErr.Error()
		}
		orderID := getStringField(order, "orderId", "ordId", "exchange_order_id")
		state := strings.ToUpper(getStringField(order, "status", "state"))
		if err := ti.store.CopyTrade().CompleteExecutionOrderAttempt(intentID, clientOrderID, status, orderID, state, lastError, 0); err != nil {
			logger.Errorf("❌ [%s] 持久化订单 attempt 终态失败 | intent=%d client=%s: %v", ti.traderID, intentID, clientOrderID, err)
		}
	}
}

func executionAttemptQuantityKind(dec *decision.Decision) string {
	if dec == nil {
		return "UNKNOWN"
	}
	switch strings.ToLower(strings.TrimSpace(dec.CopyTradeAction)) {
	case "add":
		return "ADD"
	case "catchup":
		return "CATCHUP"
	case "ai_reentry":
		return "AI_REENTRY"
	}
	switch dec.Action {
	case "reduce_long", "reduce_short":
		return "REDUCE"
	case "close_long", "close_short":
		return "CLOSE"
	default:
		return "INITIAL_OPEN"
	}
}

// confirmExecutionFill is the acknowledgement barrier between an exchange
// order submission and all local position lifecycle mutations. An ACK or an
// unconfirmed requested quantity is never enough to advance the mapping.
func (ti *TraderIntegration) confirmExecutionFill(dec *decision.Decision) error {
	if dec == nil || dec.ExecutionIntentID <= 0 || ti.engine == nil || ti.engine.config == nil ||
		!SupportsCopyGuard(ti.engine.config.ProviderType) || ti.engine.config.RiskPolicyVersion < 4 {
		return nil
	}
	if dec.ExchangeFillConfirmed && dec.FilledQuantity > 0 {
		return nil
	}
	provider, ok := ti.executor.(ClientOrderStatusProvider)
	if !ok || dec.ClientOrderID == "" {
		return fmt.Errorf("%w: client order lookup unavailable", ErrExecutionReconciliationPending)
	}
	order, err := provider.GetOrderStatusByClientID(dec.Symbol, dec.ClientOrderID)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrExecutionReconciliationPending, err)
	}
	ti.observeExecutionFillTime(dec.ExecutionIntentID, order)
	state := strings.ToUpper(getStringField(order, "status", "state"))
	filled := getFloatField(order, "executedQty", "filled_quantity", "quantity")
	dec.ExchangeOrderState = state
	if orderID := getStringField(order, "orderId", "ordId", "exchange_order_id"); orderID != "" {
		dec.ExchangeOrderID = orderID
	}
	terminal := isTerminalExchangeOrderState(state)
	if filled > 0 {
		dec.FilledQuantity = filled
		dec.ExchangeFillConfirmed = true
		if avg := getFloatField(order, "avgPrice", "fillPx", "price"); avg > 0 {
			dec.EntryPrice = avg
			dec.PositionSizeUSD = avg * filled
		}
		return nil
	}
	if terminal {
		return fmt.Errorf("%w: %s", ErrExecutionTerminalNoFill, state)
	}
	return fmt.Errorf("%w: state=%s filled=%.8f", ErrExecutionReconciliationPending, state, filled)
}

// isRetryableExecutionError 判断决策执行失败是否可安全重试。
//
// 可重试的前提是"订单保证没有进入交易所"，避免重试造成重复下单：
//   - OKX 50011 / Too Many Requests：网关限流拒绝，请求未被处理
//     （下单请求被 50011 拒绝时订单同样未创建，重试安全）
//   - "failed to get positions" / "failed to get account balance" /
//     "failed to get market price"：执行链下单前的读取阶段失败
//     （auto_trader 的错误包装前缀），无论底层原因（限流/超时/网络）都
//     发生在任何下单动作之前
//
// 明确不重试：下单阶段的超时等歧义错误（订单可能已进交易所）、
// 业务性拒单（保证金不足有独立减半重试、重复仓位、最小下单额等）。
func isRetryableExecutionError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "code=50011") || strings.Contains(msg, "too many requests") {
		return true
	}
	readStagePrefixes := []string{
		"failed to get positions",
		"failed to get account balance",
		"failed to get market price",
	}
	for _, kw := range readStagePrefixes {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}

func (ti *TraderIntegration) transitionExecutionIntent(dec *decision.Decision, status, reasonCode, message string) {
	if dec == nil || dec.ExecutionIntentID <= 0 || ti.store == nil {
		return
	}
	dec.ExecutionStatus = status
	dec.ExecutionReasonCode = reasonCode
	if err := ti.store.CopyTrade().UpdateExecutionIntent(dec.ExecutionIntentID, status, reasonCode, message,
		dec.ExchangeOrderID, dec.RequestedQuantity, dec.QuantizedQuantity, dec.FilledQuantity); err != nil {
		logger.Warnf("⚠️ [%s] 更新跟单执行意图失败 | intent=%d status=%s: %v", ti.traderID, dec.ExecutionIntentID, status, err)
	}
	if err := ti.store.CopyTrade().UpdateExecutionIntentExchangeState(dec.ExecutionIntentID, dec.ExchangeOrderState); err != nil {
		logger.Warnf("⚠️ [%s] 更新跟单执行意图交易所状态失败 | intent=%d: %v", ti.traderID, dec.ExecutionIntentID, err)
	}
}

func isTerminalExchangeOrderState(state string) bool {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "FILLED", "CANCELED", "CANCELLED", "REJECTED", "FAILED", "EXPIRED":
		return true
	default:
		return false
	}
}

func classifyExecutionFailure(err error) string {
	if err == nil {
		return ""
	}
	if code := ReasonCodeOf(err); code != "" {
		return code
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "already has") && strings.Contains(msg, "position"):
		return "POSITION_EXISTS"
	case strings.Contains(msg, "minimum") || strings.Contains(msg, "minsz") || strings.Contains(msg, "min notional"):
		return "MIN_NOTIONAL"
	case strings.Contains(msg, "margin") || strings.Contains(msg, "balance"):
		return "INSUFFICIENT_MARGIN"
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline") || strings.Contains(msg, "connection"):
		return "TRANSPORT_AMBIGUOUS"
	case strings.Contains(msg, "50011") || strings.Contains(msg, "too many requests"):
		return "RATE_LIMIT"
	default:
		return "EXECUTION_FAILED"
	}
}

// reconcileExistingCopyPosition treats a same-side conflict as an exchange
// reconciliation problem, never as evidence that the mapping should be
// circuit-broken. Adoption requires the canonical client order id to resolve
// to a real fill; an unrelated manual position is deliberately not adopted.
func (ti *TraderIntegration) reconcileExistingCopyPosition(dec *decision.Decision, executionErr error) bool {
	if dec == nil || executionErr == nil || dec.ExecutionIntentID <= 0 || dec.ClientOrderID == "" {
		return false
	}
	if dec.Action != "open_long" && dec.Action != "open_short" {
		return false
	}
	msg := strings.ToLower(executionErr.Error())
	if !strings.Contains(msg, "already has") || !strings.Contains(msg, "position") {
		return false
	}
	provider, ok := ti.executor.(ClientOrderStatusProvider)
	if !ok {
		ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "POSITION_EXISTS_LOOKUP_UNAVAILABLE", "executor does not support client order lookup")
		return true
	}
	order, err := provider.GetOrderStatusByClientID(dec.Symbol, dec.ClientOrderID)
	if err != nil {
		ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "POSITION_EXISTS_LOOKUP_PENDING", err.Error())
		return true
	}
	filled := getFloatField(order, "executedQty", "filled_quantity", "quantity")
	state := strings.ToUpper(getStringField(order, "status", "state"))
	if filled <= 0 || !isTerminalExchangeOrderState(state) {
		if filled > 0 {
			dec.ExchangeOrderState = state
		}
		ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "EXCHANGE_ORDER_PENDING", "canonical order has not reached a confirmed terminal fill")
		return true
	}
	dec.FilledQuantity = filled
	dec.ExchangeFillConfirmed = filled > 0
	dec.ExchangeOrderState = state
	dec.ExchangeOrderID = getStringField(order, "orderId", "ordId", "exchange_order_id")
	if price := getFloatField(order, "avgPrice", "fillPx", "price"); price > 0 {
		dec.EntryPrice = price
		if filled > 0 {
			dec.PositionSizeUSD = price * filled
		}
	}
	if err := ti.commitAcknowledgedLeaderExecution(dec); err != nil {
		ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "LOCAL_COMMIT_PENDING", err.Error())
		return true
	}
	dec.ExecutionStatus = store.ExecutionIntentFilled
	ti.updatePositionMapping(dec, true)
	ti.queueProtectionRefresh(dec)
	if dec.ExecutionStatus != store.ExecutionIntentProtected && dec.ExecutionStatus != store.ExecutionIntentReconciling && dec.ExecutionStatus != store.ExecutionIntentFailed {
		ti.transitionExecutionIntent(dec, store.ExecutionIntentFilled, "POSITION_RECONCILED", "")
	}
	logger.Warnf("🟡 [%s] 同向仓位冲突已经交易所订单对账恢复 | intent=%d order=%s %s", ti.traderID, dec.ExecutionIntentID, dec.ExchangeOrderID, dec.Symbol)
	return true
}

// isBenignCloseError 判断 close/reduce 类决策的失败是否属于"本地仓位已不存在"。
//
// 触发场景（举例）：
//   - 跟随者本地从未真正开仓成功（历史失败遗留的 active mapping）
//   - 跟随者本地仓位被用户手动平掉
//   - 跟随者本地仓位被 OKX/Binance 强平
//   - 跟随者切换账户/重启等导致仓位状态错位
//
// 仅作用于 close_*/reduce_* 决策；open_*/add_* 永远返回 false。
//
// 关键字来源（统一小写匹配）：
//   - "position not found"        OKX (okx_trader.go:856,946)、Bitget (bitget_trader.go:613,676)
//   - "no long position" / "no short position"
//     Binance (binance_futures.go:443,498)
//     Aster (aster_trader.go:755,846)
//     Hyperliquid (hyperliquid_trader.go:516,588)
//     Bybit (bybit_trader.go:383,428 — "no X position to close")
//   - "reduceonly order is rejected" / "position size is 0"
//     Binance fapi 返回的 reduce-only 拒绝（保险关键字）
func (ti *TraderIntegration) isBenignCloseError(dec *decision.Decision, err error) bool {
	if err == nil || dec == nil {
		return false
	}
	switch dec.Action {
	case "close_long", "close_short", "reduce_long", "reduce_short":
		// 允许进入良性判定
	default:
		return false
	}

	msg := strings.ToLower(err.Error())
	keywords := []string{
		"position not found",
		"no long position",
		"no short position",
		"reduceonly order is rejected",
		"reduce only order is rejected",
		"position size is 0",
	}
	for _, kw := range keywords {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}

func (ti *TraderIntegration) benignCloseConfirmedFlat(dec *decision.Decision) bool {
	if dec == nil {
		return false
	}
	side := ""
	switch dec.Action {
	case "close_long", "reduce_long":
		side = "long"
	case "close_short", "reduce_short":
		side = "short"
	default:
		return false
	}
	symbol := dec.SourceSymbol
	if symbol == "" {
		symbol = dec.Symbol
	}
	qty, ok := ti.followerPositionQuantity(symbol, side, dec.MarginMode, "", true)
	return ok && qty == 0
}

func (ti *TraderIntegration) handleRiskReductionRetry(dec *decision.Decision, err error, handling string) {
	if dec == nil || err == nil {
		return
	}
	if ti.engine != nil {
		ti.engine.UnmarkDecisionSources(dec)
	}
	traderName := ti.traderDisplayName()
	logger.Errorf("❌ [%s/%s] 风险降低未确认完成，保留映射等待重试 | %s %s | error=%v",
		traderName, ti.traderID, dec.Action, dec.Symbol, err)
	ti.saveSignalLog(dec, "failed", err.Error())
	alertKey := ti.execFailureDedupKey(dec, err)
	notifier.Notify(notifier.Alert{
		Category: "copy_trade", TraderID: ti.traderID, TraderName: traderName,
		Title:   fmt.Sprintf("%s | %s %s 风险降低待重试", traderName, dec.Action, dec.Symbol),
		Body:    ti.buildExecFailureAlertBody(dec, err, traderName) + "\n处理: " + handling,
		RateKey: alertKey, DedupKey: alertKey,
	})
}

// handleBenignCloseFailure 处理良性 close/reduce 失败：
//   - 主动关闭 mapping（断开死循环）
//   - 写 silent_close 信号日志（与真正 failed 区分）
//   - 不发邮件告警（数据自愈不需要通知用户）
//
// 必须仅在 isBenignCloseError(dec, err) == true 时调用。
func (ti *TraderIntegration) handleBenignCloseFailure(dec *decision.Decision, err error) bool {
	traderName := ti.traderDisplayName()
	logger.Warnf("🟡 [%s/%s] 良性 close 失败 → 主动关闭映射 | %s %s | error=%v",
		traderName, ti.traderID, dec.Action, dec.Symbol, err)

	if ti.store != nil && dec.LeaderPosID != "" {
		// 自愈关闭映射前先闭合 Copy Guard 生命周期（撤保护单 + 记账收尾），
		// 与正常平仓路径语义对齐；否则周期成为孤儿，遗留的保护单可能在
		// 未来的同币种仓位上误触发。确认存在周期时，周期与 mapping 必须
		// 在同一事务中终止；任一步失败都保留 active mapping 供下一轮重试。
		mappingClosed := false
		if ti.engine != nil && ti.engine.config != nil && SupportsCopyGuard(ti.engine.config.ProviderType) && ti.engine.config.RiskPolicyVersion >= 4 {
			cycleFound, finalizeErr := ti.finalizeCopyGuardCycleState(dec, true)
			if finalizeErr != nil {
				if ti.engine != nil {
					ti.engine.UnmarkDecisionSources(dec)
				}
				ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "FLAT_TERMINATION_PENDING", finalizeErr.Error())
				logger.Warnf("⚠️ [%s] 空仓已确认但 Copy Guard 周期/mapping 原子收尾失败，保留重试: %v", ti.traderID, finalizeErr)
				ti.saveSignalLog(dec, "reconciling", finalizeErr.Error())
				return false
			}
			mappingClosed = cycleFound
		}
		// 没有 Copy Guard 周期时复用普通 CloseMapping；有周期时联合事务已经
		// 完成 mapping 关闭，不再执行第二次独立写入。
		if !mappingClosed {
			if cerr := ti.store.CopyTrade().CloseMapping(ti.traderID, dec.LeaderPosID, dec.EntryPrice); cerr != nil {
				// 此时 mapping 仍保持 active；释放 seen key 后，下一轮
				// detectBinancePositionSnapshotFills/matchCloseReduceSignal 会重试本路径。
				if ti.engine != nil {
					ti.engine.UnmarkDecisionSources(dec)
				}
				ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "FLAT_TERMINATION_PENDING", cerr.Error())
				logger.Warnf("⚠️ [%s] 关闭映射失败（保留对账重试）: %v", ti.traderID, cerr)
				ti.saveSignalLog(dec, "reconciling", cerr.Error())
				return false
			}
		}
		logger.Infof("📝 [%s] 仓位映射已自动关闭（良性 close）| posId=%s %s",
			ti.traderID, dec.LeaderPosID, dec.Symbol)
	}

	ti.saveSignalLog(dec, "silent_close", err.Error())
	return true
}

// checkAndTripMappingCircuit 累加 active mapping 的连续失败次数；
// 达到阈值则触发熔断：CloseMapping + 发送一次告警邮件。
//
// 说明：
//   - 仅对存在 LeaderPosID 的决策有效（开仓/加仓/平仓/减仓都会带 LeaderPosID）
//   - 良性失败已在上层走 handleBenignCloseFailure 分支，不会进入本路径
//   - 调用 IncrementMappingFailure 返回 0 表示无 active mapping（无需熔断）
//   - 熔断告警与普通失败告警走不同 DedupKey，确保用户能感知"系统主动止损"
func (ti *TraderIntegration) checkAndTripMappingCircuit(dec *decision.Decision, execErr error) {
	if ti.store == nil || dec == nil || dec.LeaderPosID == "" {
		return
	}
	if dec.ExecutionIntentID > 0 {
		counted, countErr := ti.store.CopyTrade().MarkExecutionIntentFailureCounted(dec.ExecutionIntentID)
		if countErr != nil {
			logger.Warnf("[%s] 标记执行意图熔断计数失败: %v", ti.traderID, countErr)
			return
		}
		if !counted {
			return
		}
	}

	count, err := ti.store.CopyTrade().IncrementMappingFailure(ti.traderID, dec.LeaderPosID, execErr.Error())
	if err != nil {
		logger.Warnf("[%s] 累加失败计数失败: %v", ti.traderID, err)
		return
	}
	if count == 0 {
		// 无 active mapping（可能已被良性失败/历史清理流程关闭），无熔断对象
		return
	}
	if count < mappingFailureCircuitThreshold {
		logger.Debugf("[%s] mapping 失败计数 %d/%d | %s %s",
			ti.traderID, count, mappingFailureCircuitThreshold, dec.Action, dec.Symbol)
		return
	}

	// A circuit breaker may stop retries, but it may never erase ownership of
	// a live exchange position. Unknown position state also fails closed: keep
	// the mapping and reconcile instead of manufacturing an orphan.
	side := "long"
	if strings.HasSuffix(dec.Action, "short") {
		side = "short"
	}
	symbol := dec.SourceSymbol
	if symbol == "" {
		symbol = dec.Symbol
	}
	if ti.executor != nil {
		if qty, known := ti.followerPositionQuantity(symbol, side, dec.MarginMode, "", true); !known || qty > 0 {
			reason := "live follower position still exists"
			if !known {
				reason = "fresh follower position state is unavailable"
			}
			ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "CIRCUIT_RECONCILIATION_REQUIRED", reason)
			logger.Errorf("🛑 [%s] mapping 熵断已拦截：%s，保留 mapping 和 Copy Guard 周期 | posId=%s qty=%.8f", ti.traderID, reason, dec.LeaderPosID, qty)
			return
		}
	}
	if cycle, cycleErr := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID); cycleErr == nil {
		if order, orderErr := ti.store.CopyTrade().GetCopyGuardProtectiveOrder(cycle.ID); orderErr == nil &&
			(order.ReplacementPending || strings.EqualFold(order.Status, "live")) {
			mgr, ok := ti.executor.(ProtectiveStopManagerV4)
			if !ok {
				ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "CIRCUIT_PROTECTION_RECONCILIATION_REQUIRED", "live protective order cannot be queried or canceled")
				logger.Errorf("🛑 [%s] mapping 熔断已拦截：保护单仍可能存活且执行器不支持对账 | cycle=%d algoId=%s", ti.traderID, cycle.ID, order.AlgoID)
				return
			}
			if cancelErr := ti.cancelProtectiveOrderForCycle(mgr, cycle, order); cancelErr != nil {
				ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "CIRCUIT_PROTECTION_RECONCILIATION_REQUIRED", cancelErr.Error())
				logger.Errorf("🛑 [%s] mapping 熔断已拦截：保护单撤销未确认，保留 mapping/cycle | cycle=%d algoId=%s error=%v", ti.traderID, cycle.ID, order.AlgoID, cancelErr)
				return
			}
			_ = ti.store.CopyTrade().UpdateCopyGuardProtectionHealth(cycle.ID, store.CopyGuardProtectionCanceled, 0, "", cycle.FollowerPosID, cycle.EntryOrderID, false)
		}
	}

	// 触发熔断：先闭合 Copy Guard 生命周期（撤保护单 + 记账收尾，语义与
	// 正常平仓路径对齐，避免遗留孤儿保护单），再关闭映射，最后发独立告警
	traderName := ti.traderDisplayName()
	if ti.engine != nil && ti.engine.config != nil && SupportsCopyGuard(ti.engine.config.ProviderType) && ti.engine.config.RiskPolicyVersion >= 4 {
		ti.finalizeCopyGuardCycle(dec)
	}
	if cerr := ti.store.CopyTrade().CloseMapping(ti.traderID, dec.LeaderPosID, dec.EntryPrice); cerr != nil {
		logger.Warnf("⚠️ [%s] 熔断关闭映射失败: %v", ti.traderID, cerr)
	}
	logger.Warnf("🛑 [%s/%s] mapping 熔断 | 连续失败 %d 次 → 主动关闭 | %s %s | 最近错误=%v",
		traderName, ti.traderID, count, dec.Action, dec.Symbol, execErr)

	alertKey := fmt.Sprintf("circuit|%s|%s", ti.traderID, dec.LeaderPosID)
	notifier.Notify(notifier.Alert{
		Category:   "copy_trade",
		TraderID:   ti.traderID,
		TraderName: traderName,
		Title:      fmt.Sprintf("%s | 跟单映射熔断（%s %s）", traderName, dec.Action, dec.Symbol),
		Body: fmt.Sprintf(
			"跟随者 %s 的 leaderPosID=%s 已连续失败 %d 次（阈值 %d），系统主动关闭该映射，停止重试。\n"+
				"最近一次错误：%v\n"+
				"建议人工排查：领航员当前持仓状态、跟随者账户余额/杠杆/保证金模式，确认无误后可由领航员重新开仓自动恢复跟单。",
			traderName, dec.LeaderPosID, count, mappingFailureCircuitThreshold, execErr),
		RateKey:  alertKey,
		DedupKey: alertKey,
		Fields: map[string]string{
			"TraderName":  traderName,
			"Provider":    string(ti.engine.config.ProviderType),
			"Leader":      ti.engine.config.LeaderID,
			"Action":      dec.Action,
			"Symbol":      dec.Symbol,
			"LeaderPosID": dec.LeaderPosID,
			"FailCount":   fmt.Sprintf("%d", count),
			"Threshold":   fmt.Sprintf("%d", mappingFailureCircuitThreshold),
			"LastError":   execErr.Error(),
		},
	})
}

func (ti *TraderIntegration) execFailureDedupKey(dec *decision.Decision, err error) string {
	providerType := ""
	leaderID := ""
	if ti.engine != nil && ti.engine.config != nil {
		providerType = string(ti.engine.config.ProviderType)
		leaderID = ti.engine.config.LeaderID
	}
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	return fmt.Sprintf("copy_trade_exec_failed|%s|%s|%s|%s|%s|%s|%.8f|%.8f|%.2f|%s|%s",
		ti.traderID,
		providerType,
		leaderID,
		dec.Action,
		dec.Symbol,
		dec.LeaderPosID,
		dec.LeaderPosSize,
		dec.CloseRatio,
		dec.PositionSizeUSD,
		dec.MarginMode,
		errText,
	)
}

// saveDecisionRecord 保存跟单决策到 decision_records 表
func (ti *TraderIntegration) saveDecisionRecord(fullDec *decision.FullDecision, actions []store.DecisionAction, executionLogs []string) {
	// 构建跟单的思维链（类似 AI 的 CoT）
	cotTrace := ti.buildCopyTradeCoT(fullDec)

	// 获取当前账户状态
	accountState := store.AccountSnapshot{}
	var totalEquity, availableBalance, unrealizedPnL float64
	if info, err := ti.executor.GetAccountInfo(); err == nil {
		if equity, ok := info["total_equity"].(float64); ok {
			accountState.TotalBalance = equity
			totalEquity = equity
		}
		if available, ok := info["available_balance"].(float64); ok {
			accountState.AvailableBalance = available
			availableBalance = available
		}
		// 尝试两种字段名，兼容不同返回格式
		if pnl, ok := info["unrealized_profit"].(float64); ok {
			unrealizedPnL = pnl
		} else if pnl, ok := info["unrealized_pnl"].(float64); ok {
			unrealizedPnL = pnl
		}
	}

	// 获取当前持仓
	positions := make([]store.PositionSnapshot, 0)
	if posData, err := ti.executor.GetPositions(); err == nil {
		for _, p := range posData {
			pos := store.PositionSnapshot{}
			if s, ok := p["symbol"].(string); ok {
				pos.Symbol = s
			}
			if s, ok := p["side"].(string); ok {
				pos.Side = s
			}
			if v, ok := p["quantity"].(float64); ok {
				pos.PositionAmt = v
			}
			if v, ok := p["entryPrice"].(float64); ok {
				pos.EntryPrice = v
			}
			if v, ok := p["markPrice"].(float64); ok {
				pos.MarkPrice = v
			}
			if v, ok := p["unrealizedPnl"].(float64); ok {
				pos.UnrealizedProfit = v
			}
			positions = append(positions, pos)
		}
	}

	success := len(actions) > 0
	errorMessages := make([]string, 0)
	for _, action := range actions {
		if !action.Success {
			success = false
			if action.Error != "" {
				errorMessages = append(errorMessages, action.Error)
			}
		}
	}
	record := &store.DecisionRecord{
		TraderID:            ti.traderID,
		CycleNumber:         ti.cycleNumber,
		Timestamp:           time.Now(),
		SystemPrompt:        "Copy Trading Mode",
		InputPrompt:         fmt.Sprintf("跟单领航员: %s (%s)", ti.engine.config.LeaderID, ti.engine.config.ProviderType),
		CoTTrace:            cotTrace,
		DecisionJSON:        fmt.Sprintf(`{"mode":"copy_trade","leader":"%s"}`, ti.engine.config.LeaderID),
		CandidateCoins:      []string{},
		ExecutionLog:        executionLogs,
		Success:             success,
		ErrorMessage:        strings.Join(errorMessages, "; "),
		Decisions:           actions,
		AccountState:        accountState,
		Positions:           positions,
		AIRequestDurationMs: 0, // 跟单没有 AI 请求
	}

	if err := ti.store.Decision().LogDecision(record); err != nil {
		logger.Warnf("⚠️ [%s] 保存跟单决策记录失败: %v", ti.traderID, err)
	} else {
		logger.Infof("📝 [%s] 跟单决策记录已保存: cycle=%d", ti.traderID, ti.cycleNumber)
	}

	// 保存权益快照（用于前端绘制净值曲线）
	ti.saveEquitySnapshot(totalEquity, availableBalance, unrealizedPnL, len(positions))
}

// saveEquitySnapshot 保存权益快照（复用 store.Equity() 接口）
func (ti *TraderIntegration) saveEquitySnapshot(totalEquity, availableBalance, unrealizedPnL float64, positionCount int) {
	if ti.store == nil || totalEquity <= 0 {
		return
	}

	// 计算保证金使用率
	marginUsedPct := 0.0
	if totalEquity > 0 {
		marginUsedPct = ((totalEquity - availableBalance) / totalEquity) * 100
	}

	snapshot := &store.EquitySnapshot{
		TraderID:      ti.traderID,
		Timestamp:     time.Now().UTC(),
		TotalEquity:   totalEquity,
		Balance:       totalEquity - unrealizedPnL, // 钱包余额 = 总权益 - 未实现盈亏
		UnrealizedPnL: unrealizedPnL,
		PositionCount: positionCount,
		MarginUsedPct: marginUsedPct,
	}

	if err := ti.store.Equity().Save(snapshot); err != nil {
		logger.Warnf("⚠️ [%s] 保存权益快照失败: %v", ti.traderID, err)
	} else {
		logger.Debugf("💾 [%s] 权益快照已保存: equity=%.2f", ti.traderID, totalEquity)
	}
}

func (ti *TraderIntegration) handleReentryExecutionFailure(cycle *store.CopyGuardCycle, executionErr error) {
	if cycle == nil || executionErr == nil {
		return
	}
	// A transport timeout after order submission is not a failed order. Keep the
	// client-order lease, reservation and ENTRY_PENDING candidate intact until
	// exchange lookup proves filled or terminal; releasing here could duplicate
	// a real fill on the next AI review.
	if isAmbiguousReentryExecutionError(executionErr) && !errors.Is(executionErr, errAIReentryOrderPreflight) {
		metadata := map[string]interface{}{"error": executionErr.Error(), "attempt_no": cycle.ReentryCount + 1, "client_order_id": cycle.EntryOrderID}
		if provider, ok := ti.executor.(ClientOrderStatusProvider); ok && cycle.EntryOrderID != "" {
			if order, queryErr := provider.GetOrderStatusByClientID(cycle.Symbol, cycle.EntryOrderID); queryErr == nil {
				state := strings.ToUpper(getStringField(order, "status"))
				metadata["exchange_state"] = state
				if getFloatField(order, "executedQty") > 0 {
					if recoverErr := ti.recoverFilledReentry(cycle, order); recoverErr == nil {
						return
					} else {
						metadata["recovery_error"] = recoverErr.Error()
					}
				} else if state == "CANCELED" || state == "REJECTED" || state == "FAILED" {
					// Exchange authoritatively confirms no fill; normal safe-failure
					// handling below may release the reservation.
					goto safeFailure
				}
			} else {
				metadata["lookup_error"] = queryErr.Error()
			}
		}
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_RECOVERY_PENDING", Metadata: metadata})
		ti.notifyProtection(cycle, "AI 重入订单状态不确定", "交易所返回不确定结果，系统保留幂等订单号并暂停重复入场，正在查询真实订单状态。错误: "+executionErr.Error(), fmt.Sprintf("ai_reentry_uncertain_%d", cycle.ReentryCount+1))
		return
	}

safeFailure:
	attemptNo := cycle.ReentryCount + 1
	_ = ti.store.ReentryAI().ReleaseCopyGuardRisk(cycle.ID, attemptNo)
	status := store.CopyGuardStoppedWatching
	metadata := map[string]interface{}{"error": executionErr.Error(), "attempt_no": attemptNo, "reason_code": classifyAIReentryExecutionError(executionErr)}
	if cycleConfig := copyGuardLifecycleConfig(cycle, ti.engine.config); cycleConfig != nil && cycleConfig.RiskReentryDecisionMode == "ai_guarded" {
		status = store.CopyGuardAIWaiting
		if candidate, err := ti.store.ReentryAI().GetReentryCandidateByCycle(cycle.ID); err == nil && candidate.Status == store.ReentryCandidateEntryPending {
			retry := cycleConfig.RiskAIMinReviewSeconds
			if retry < 300 {
				retry = 300
			}
			_ = ti.store.ReentryAI().RejectReentryCandidatePreflight(candidate.ID, "exchange entry failed: "+executionErr.Error(), time.Duration(retry)*time.Second)
			metadata["candidate_id"] = candidate.ID
			metadata["analysis_id"] = candidate.LastAnalysisID
			metadata["decision_generation"] = candidate.DecisionGeneration
		}
	}
	_ = ti.store.CopyTrade().UpdateCopyGuardObservation(cycle.ID, status, cycle.LeaderEntryPrice, cycle.LastObservedPrice, 0)
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_FAILED", Metadata: metadata})
}

func (ti *TraderIntegration) deferAIEntryLeaseForPrice(dec *decision.Decision, executionErr error) bool {
	if dec == nil || dec.ExecutionIntentID <= 0 || executionErr == nil ||
		!errors.Is(executionErr, errAIReentryOrderPreflight) ||
		ReasonCodeOf(executionErr) != "PRICE_OUT_OF_RANGE" {
		return false
	}
	intent, err := ti.store.CopyTrade().GetExecutionIntentByID(dec.ExecutionIntentID)
	if err != nil || !ti.canReplayAIEntryLease(intent) {
		return false
	}
	if err = ti.store.CopyTrade().UpdateExecutionIntent(
		intent.ID,
		store.ExecutionIntentReconciling,
		"AI_ENTRY_LEASE_WAITING_PRICE",
		executionErr.Error(),
		"",
		0,
		0,
		0,
	); err != nil {
		return false
	}
	dec.ExecutionStatus = store.ExecutionIntentReconciling
	dec.ExecutionReasonCode = "AI_ENTRY_LEASE_WAITING_PRICE"
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
		CycleID: intent.CycleID, TraderID: ti.traderID, Type: "AI_ENTRY_LEASE_WAITING_PRICE",
		Price: dec.EntryPrice,
		Metadata: map[string]interface{}{
			"intent_id": intent.ID, "candidate_id": intent.CandidateID,
			"analysis_id": intent.AnalysisID, "decision_generation": intent.DecisionGeneration,
			"client_order_id": intent.ClientOrderID, "reason_code": "PRICE_OUT_OF_RANGE",
		},
	})
	return true
}

func classifyAIReentryExecutionError(err error) string {
	if err == nil {
		return ""
	}
	if code := ReasonCodeOf(err); code != "" {
		return code
	}
	message := strings.ToLower(err.Error())
	checks := []struct {
		code   string
		tokens []string
	}{
		{"EXECUTION_DISABLED", []string{"global ai execution disabled"}},
		{"SNAPSHOT_STALE", []string{"expired", "过期", "stale"}},
		{"PRICE_OUT_OF_RANGE", []string{"approved range", "入场区间", "0.25 atr", "漂移"}},
		{"MIN_NOTIONAL", []string{"minimum", "最小下单额", "名义"}},
		{"INELIGIBLE_PROMOTION_CEILING", []string{"promotion ceiling", "超过原止损仓位", "无法容纳最低可执行"}},
		{"WAITING_RISK_CAP", []string{"exceeds available risk", "exceeds position cap"}},
		{"RISK_CAP", []string{"risk", "风险预算", "risk cap"}},
		{"POSITION_EXISTS", []string{"already has", "已有同向仓位"}},
		{"PROTECTION_UNAVAILABLE", []string{"protection", "保护", "stop loss"}},
		{"LEADER_CLOSED", []string{"leader position closed", "领航员", "reversed"}},
	}
	for _, check := range checks {
		for _, token := range check.tokens {
			if strings.Contains(message, token) {
				return check.code
			}
		}
	}
	return "EXECUTION_FAILED"
}

type ReasonCodedError struct {
	Code  string
	Cause error
}

func (e *ReasonCodedError) Error() string {
	if e == nil || e.Cause == nil {
		return ""
	}
	return e.Cause.Error()
}
func (e *ReasonCodedError) Unwrap() error      { return e.Cause }
func (e *ReasonCodedError) ReasonCode() string { return e.Code }

func reasonError(code, format string, args ...interface{}) error {
	return &ReasonCodedError{Code: code, Cause: fmt.Errorf(format, args...)}
}

func ReasonCodeOf(err error) string {
	var coded interface{ ReasonCode() string }
	if errors.As(err, &coded) {
		return coded.ReasonCode()
	}
	return ""
}

var errAIReentryOrderPreflight = errors.New("AI reentry final preflight rejected")

func aiReentryPreflightError(code, format string, args ...interface{}) error {
	detail := fmt.Sprintf(format, args...)
	return &ReasonCodedError{
		Code:  code,
		Cause: fmt.Errorf("%w: %s", errAIReentryOrderPreflight, detail),
	}
}

func leaderCopyPreflightError(code, format string, args ...interface{}) error {
	detail := fmt.Sprintf(format, args...)
	return &ReasonCodedError{
		Code:  code,
		Cause: fmt.Errorf("%w: %s", errCopyGuardRiskPreflight, detail),
	}
}

func aiDecisionExpired(analysis *store.ReentryAIAnalysis, ttlSeconds int, now time.Time) (bool, time.Duration) {
	if analysis == nil {
		return true, 0
	}
	if analysis.DecisionExpiresAt != nil {
		remaining := analysis.DecisionExpiresAt.Sub(now)
		return remaining <= 0, -remaining
	}
	if ttlSeconds < 15 || ttlSeconds > 60 {
		ttlSeconds = 30
	}
	age := now.Sub(analysis.SnapshotAt)
	return age < 0 || age > time.Duration(ttlSeconds)*time.Second, age
}

func (ti *TraderIntegration) validateAIReentryImmediatelyBeforeOrder(dec *decision.Decision) error {
	if dec == nil || ti.engine == nil || ti.engine.config == nil {
		return aiReentryPreflightError("EXECUTION_CONTEXT_UNAVAILABLE", "execution context unavailable")
	}
	_, persistedErr := ti.store.CopyTrade().GetByTraderID(ti.traderID)
	if persistedErr != nil {
		return aiReentryPreflightError("EXECUTION_CONTEXT_UNAVAILABLE", "authoritative copy configuration unavailable: %v", persistedErr)
	}
	aiCfg, err := ti.store.ReentryAI().GetReentryAIConfig()
	if err != nil || !aiCfg.Enabled || !aiCfg.AIEnabled || !aiCfg.AutoEntryEnabled {
		return aiReentryPreflightError("EXECUTION_DISABLED", "global AI execution disabled")
	}
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if err != nil || cycle.Status != store.CopyGuardReentryPending {
		return aiReentryPreflightError("CYCLE_STATE_CHANGED", "cycle is no longer pending entry")
	}
	cycleConfig := copyGuardLifecycleConfig(cycle, ti.engine.config)
	if cycleConfig == nil || cycleConfig.RiskProtectionMode == store.RiskProtectionModePositionMarginPct ||
		!cycleConfig.RiskReentryEnabled || cycleConfig.RiskReentryDecisionMode != "ai_guarded" {
		return aiReentryPreflightError("EXECUTION_DISABLED", "lifecycle policy forbids AI reentry")
	}
	candidate, err := ti.store.ReentryAI().GetReentryCandidateByCycle(cycle.ID)
	if err != nil || candidate.Status != store.ReentryCandidateEntryPending || candidate.ReentryCount != cycle.ReentryCount {
		return aiReentryPreflightError("SNAPSHOT_STALE", "candidate lease is stale")
	}
	if cycle.ReentryCount >= cycleConfig.RiskMaxReentries {
		return aiReentryPreflightError("RISK_CAP", "maximum reentry attempts reached")
	}
	intent, err := ti.store.CopyTrade().GetExecutionIntentByID(dec.ExecutionIntentID)
	if err != nil || intent.SourceKind != "AI_REENTRY" || intent.CandidateID != candidate.ID || intent.CycleID != cycle.ID || intent.RequestedNotional <= 0 {
		return aiReentryPreflightError("SNAPSHOT_STALE", "authoritative AI execution intent unavailable")
	}
	tolerance := math.Max(0.01, intent.RequestedNotional*1e-9)
	if dec.PositionSizeUSD <= 0 || dec.PositionSizeUSD > intent.RequestedNotional+tolerance {
		return aiReentryPreflightError("RISK_CAP", "queued notional exceeds the durable AI execution intent")
	}
	attempts, err := ti.store.CopyTrade().ListCopyGuardAttempts(cycle.ID)
	if err != nil {
		return aiReentryPreflightError("EXECUTION_CONTEXT_UNAVAILABLE", "stopped attempt ceiling unavailable: %v", err)
	}
	stoppedNotional := stoppedAttemptNotional(attempts, intent.AttemptNo-1, cycle.FollowerNotional)
	if stoppedNotional <= 0 || intent.RequestedNotional > stoppedNotional+math.Max(0.01, stoppedNotional*1e-9) {
		return aiReentryPreflightError("INELIGIBLE_PROMOTION_CEILING", "durable AI execution intent exceeds stopped position ceiling")
	}
	analysis, err := ti.store.ReentryAI().GetReentryAnalysis(candidate.LastAnalysisID)
	if err != nil || analysis.CandidateID != candidate.ID {
		return aiReentryPreflightError("SNAPSHOT_STALE", "candidate analysis unavailable")
	}
	ttl := candidate.DecisionTTLSeconds
	if expired, _ := aiDecisionExpired(analysis, ttl, time.Now()); expired {
		return aiReentryPreflightError("SNAPSHOT_STALE", "AI result expired before exchange submission")
	}
	leader := ti.engine.buildLeaderPosMap()[candidate.LeaderPosID]
	if leader == nil || leader.Size <= 0 || (leader.Side != "" && string(leader.Side) != candidate.Side) {
		return aiReentryPreflightError("LEADER_CLOSED", "leader position closed or reversed")
	}
	price := leader.MarkPrice
	if mgr, ok := ti.executor.(StopLossManager); ok {
		if current, priceErr := mgr.GetMarketPrice(candidate.Symbol); priceErr == nil && current > 0 {
			price = current
		}
	}
	if price <= 0 || price < candidate.EntryPriceLow || price > candidate.EntryPriceHigh || candidate.ATR <= 0 || math.Abs(price-analysis.SnapshotPrice) > 0.25*candidate.ATR {
		return aiReentryPreflightError("PRICE_OUT_OF_RANGE", "price left the approved range or drift limit")
	}
	side := SideLong
	if candidate.Side == string(SideShort) {
		side = SideShort
	}
	if err := ValidateAIStopAgainstEntryZone(side, candidate.AIStopPrice, candidate.EntryPriceLow, candidate.EntryPriceHigh); err != nil {
		return aiReentryPreflightError("AI_STOP_ENTRY_ZONE_CONFLICT", "%v", err)
	}
	if (side == SideLong && price <= candidate.AIStopPrice) || (side == SideShort && price >= candidate.AIStopPrice) {
		return aiReentryPreflightError("AI_STOP_ALREADY_CROSSED", "current price already crossed the model stop")
	}
	positions, err := ti.getFreshPositions()
	if err != nil {
		return aiReentryPreflightError("POSITION_REFRESH_FAILED", "follower position refresh failed: %v", err)
	}
	for _, pos := range positions {
		if getStringField(pos, "symbol") == candidate.Symbol && strings.EqualFold(getStringField(pos, "side"), candidate.Side) && math.Abs(getFloatField(pos, "positionAmt", "quantity")) > 0 {
			return aiReentryPreflightError("POSITION_EXISTS", "follower already has the candidate position")
		}
	}
	return nil
}

func isAmbiguousReentryExecutionError(err error) bool {
	if err == nil || errors.Is(err, errAIReentryOrderPreflight) || isRetryableExecutionError(err) {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, token := range []string{"timeout", "deadline exceeded", "context canceled", "unexpected eof", "connection reset", "broken pipe", "network is unreachable", "temporarily unavailable", "empty response"} {
		if strings.Contains(message, token) {
			return true
		}
	}
	return false
}

// buildCopyTradeCoT 构建跟单的思维链描述
func (ti *TraderIntegration) buildCopyTradeCoT(fullDec *decision.FullDecision) string {
	var cot string
	cot += "## 📋 跟单决策分析\n\n"
	cot += fmt.Sprintf("**领航员**: %s\n", ti.engine.config.LeaderID)
	cot += fmt.Sprintf("**数据源**: %s\n", ti.engine.config.ProviderType)
	cot += fmt.Sprintf("**跟单比例**: %.0f%%\n\n", ti.engine.config.CopyRatio*100)

	for _, dec := range fullDec.Decisions {
		cot += fmt.Sprintf("### %s %s\n", dec.Action, dec.Symbol)
		cot += fmt.Sprintf("- **操作**: %s\n", dec.Action)
		cot += fmt.Sprintf("- **币种**: %s\n", dec.Symbol)
		if dec.PositionSizeUSD > 0 {
			cot += fmt.Sprintf("- **金额**: $%.2f\n", dec.PositionSizeUSD)
		}
		if dec.Leverage > 0 {
			cot += fmt.Sprintf("- **杠杆**: %dx\n", dec.Leverage)
		}
		cot += fmt.Sprintf("- **原因**: %s\n\n", dec.Reasoning)
	}

	return cot
}

// logDecision 记录决策日志（兼容现有 AI 决策日志格式）
func (ti *TraderIntegration) logDecision(fullDec *decision.FullDecision, dec *decision.Decision) {
	// 使用现有的决策日志格式，复用 decision_logs/<trader_id>/ 目录
	// 这样可以在前端无缝显示跟单日志
	logger.Infof("📝 [%s] 跟单决策 | %s %s | reasoning=%s",
		ti.traderID, dec.Action, dec.Symbol, dec.Reasoning)
}

// buildExecFailureAlertBody 构造跟单执行失败的告警正文
func (ti *TraderIntegration) buildExecFailureAlertBody(dec *decision.Decision, err error, traderName string) string {
	providerType := ""
	leaderID := ""
	if ti.engine != nil && ti.engine.config != nil {
		providerType = string(ti.engine.config.ProviderType)
		leaderID = ti.engine.config.LeaderID
	}
	return fmt.Sprintf(
		"跟单执行失败 (Copy Trade Execution Failed)\n\n"+
			"Trader Name: %s\n"+
			"Trader ID:   %s\n"+
			"Provider:    %s\n"+
			"Leader ID:   %s\n"+
			"Action:      %s\n"+
			"Symbol:      %s\n"+
			"EntryPrice:  %.4f\n"+
			"PositionUSD: %.2f\n"+
			"Leverage:    %dx\n"+
			"MarginMode:  %s\n"+
			"LeaderPosID: %s\n\n"+
			"错误信息 (Error):\n%s",
		traderName,
		ti.traderID,
		providerType,
		leaderID,
		dec.Action,
		dec.Symbol,
		dec.EntryPrice,
		dec.PositionSizeUSD,
		dec.Leverage,
		dec.MarginMode,
		dec.LeaderPosID,
		err.Error(),
	)
}

// sendCopyActionAlert 发送一封"Binance 跟单成功执行动作"邮件。
//
// 调用前置条件（由调用点保证，本函数不再重复判断，保持职责单一）：
//   - 跟单数据源 = Binance
//   - notifier.CopyTradeActionEnabled() == true
//   - 决策已成功执行（err == nil）
//
// 限流键 = "copy_action|<traderID>|<symbol>|<action>"：
//   - 同 trader 同 symbol 同 action 60s 内最多 1 封
//   - 不同 action（open/add/close/reduce）互不压制
//
// 注意：不设 DedupKey（一次性去重），让每个独立动作窗口都能发；
// 限流由全局 MinInterval 控制。
func (ti *TraderIntegration) sendCopyActionAlert(dec *decision.Decision, durationMs int64) {
	if dec == nil {
		return
	}
	traderName := ti.traderDisplayName()
	leaderID := ""
	if ti.engine != nil && ti.engine.config != nil {
		leaderID = ti.engine.config.LeaderID
	}

	rateKey := fmt.Sprintf("copy_action|%s|%s|%s", ti.traderID, dec.Symbol, dec.Action)

	notifier.Notify(notifier.Alert{
		Category:   "copy_trade",
		TraderID:   ti.traderID,
		TraderName: traderName,
		Title:      fmt.Sprintf("%s | 跟单成功 %s %s", traderName, dec.Action, dec.Symbol),
		Body:       ti.buildCopyActionAlertBody(dec, traderName, durationMs),
		RateKey:    rateKey,
		Fields: map[string]string{
			"TraderName":    traderName,
			"Provider":      string(ProviderBinance),
			"Leader":        leaderID,
			"Action":        dec.Action,
			"Symbol":        dec.Symbol,
			"EntryPrice":    fmt.Sprintf("%.4f", dec.EntryPrice),
			"PositionUSD":   fmt.Sprintf("%.2f", dec.PositionSizeUSD),
			"Leverage":      fmt.Sprintf("%dx", dec.Leverage),
			"MarginMode":    dec.MarginMode,
			"LeaderPosID":   dec.LeaderPosID,
			"LeaderPosSize": fmt.Sprintf("%.6f", dec.LeaderPosSize),
			"CloseRatio":    fmt.Sprintf("%.4f", dec.CloseRatio),
			"DurationMs":    fmt.Sprintf("%d", durationMs),
		},
	})
}

// buildCopyActionAlertBody 构造跟单成功动作的告警正文。
// 与 buildExecFailureAlertBody 结构对称，便于用户在收件箱中并列阅读。
func (ti *TraderIntegration) buildCopyActionAlertBody(dec *decision.Decision, traderName string, durationMs int64) string {
	leaderID := ""
	if ti.engine != nil && ti.engine.config != nil {
		leaderID = ti.engine.config.LeaderID
	}
	return fmt.Sprintf(
		"跟单执行成功 (Copy Trade Action Executed)\n\n"+
			"Trader Name: %s\n"+
			"Trader ID:   %s\n"+
			"Provider:    binance\n"+
			"Leader ID:   %s\n"+
			"Action:      %s\n"+
			"Symbol:      %s\n"+
			"EntryPrice:  %.4f\n"+
			"PositionUSD: %.2f\n"+
			"Leverage:    %dx\n"+
			"MarginMode:  %s\n"+
			"LeaderPosID: %s\n"+
			"LeaderSize:  %.6f\n"+
			"CloseRatio:  %.4f\n"+
			"Duration:    %dms",
		traderName,
		ti.traderID,
		leaderID,
		dec.Action,
		dec.Symbol,
		dec.EntryPrice,
		dec.PositionSizeUSD,
		dec.Leverage,
		dec.MarginMode,
		dec.LeaderPosID,
		dec.LeaderPosSize,
		dec.CloseRatio,
		durationMs,
	)
}

func (ti *TraderIntegration) traderDisplayName() string {
	if ti == nil {
		return ""
	}
	if ti.store == nil {
		return ti.traderID
	}
	return ti.store.Trader().ResolveDisplayName(ti.traderID)
}

// saveSignalLog 保存信号日志到数据库
func (ti *TraderIntegration) saveSignalLog(dec *decision.Decision, status, errorMsg string) {
	if !ti.lifecycleRunning() {
		return
	}
	log := &store.CopyTradeSignalLog{
		TraderID:     ti.traderID,
		LeaderID:     ti.engine.config.LeaderID,
		ProviderType: string(ti.engine.config.ProviderType),
		SignalID:     fmt.Sprintf("%s_%d", dec.Symbol, time.Now().UnixNano()),
		Symbol:       dec.Symbol,
		Action:       dec.Action,
		PositionSide: "", // 从 action 推断
		CopySize:     dec.PositionSizeUSD,
		Followed:     status == "executed",
		FollowReason: dec.Reasoning,
		Status:       status,
		ErrorMessage: errorMsg,
	}

	if err := ti.store.CopyTrade().SaveSignalLog(log); err != nil {
		logger.Warnf("⚠️ [%s] 保存信号日志失败: %v", ti.traderID, err)
	}

	// 统一跟单事件日志（Seam A）：动作事件（开仓/加仓/减仓/平仓，全 provider）。
	// 复用本唯一入口，避免散落埋点；best-effort，绝不影响上游流程。
	ti.recordActionEvent(dec, status, errorMsg, log.SignalID)
}

// recordCopyEvent 统一跟单事件写入器（best-effort）。
// 写入失败仅告警、绝不上抛，保证交易主链路零影响。
func (ti *TraderIntegration) recordCopyEvent(e *store.CopyTradeEvent) {
	if ti.store == nil || e == nil || !ti.lifecycleRunning() {
		return
	}
	if e.TraderID == "" {
		e.TraderID = ti.traderID
	}
	if e.LeaderID == "" && ti.engine != nil && ti.engine.config != nil {
		e.LeaderID = ti.engine.config.LeaderID
	}
	if e.ProviderType == "" && ti.engine != nil && ti.engine.config != nil {
		e.ProviderType = string(ti.engine.config.ProviderType)
	}
	if err := ti.store.CopyTrade().LogCopyEvent(e); err != nil {
		logger.Warnf("⚠️ [%s] 保存跟单事件日志失败: %v", ti.traderID, err)
	}
}

// recordActionEvent 把一次跟单执行结果落成统一动作事件。
// status ∈ {executed, skipped, silent_close, failed}（saveSignalLog 的四个来源）。
func (ti *TraderIntegration) recordActionEvent(dec *decision.Decision, status, errorMsg, signalID string) {
	eventType, side := classifyCopyAction(dec.Action)
	if eventType == "" {
		return // hold/wait 等非动作决策不记录
	}

	// The mapping has already changed at this point. Classify the immutable
	// source action, never infer the past from its post-commit active state.
	if eventType == store.CopyEventTypeOpen && (strings.EqualFold(dec.CopyTradeAction, "add") ||
		(dec.CopyTradeAction == "" && strings.Contains(strings.ToLower(dec.Reasoning), "add"))) {
		eventType = store.CopyEventTypeAdd
	}

	evStatus, severity := "success", store.CopyEventSeverityInfo
	switch status {
	case "executed":
		evStatus, severity = "success", store.CopyEventSeverityInfo
	case "skipped":
		evStatus, severity = "skipped", store.CopyEventSeverityInfo
	case "silent_close":
		// 良性 close 自愈（本地仓位已不存在），非失败也非常态。
		evStatus, severity = "success", store.CopyEventSeverityWarn
	case "failed":
		evStatus, severity = "failed", store.CopyEventSeverityError
	case "partially_filled", "reconciling":
		evStatus, severity = status, store.CopyEventSeverityWarn
	default:
		evStatus, severity = "unknown", store.CopyEventSeverityWarn
	}

	// 幂等键：仅在有领航员 fill ID 时启用（引擎瞬态失败重放同一 fill 的相同结果去重）。
	dedup := ""
	if dec.SourceFillID != "" {
		dedup = fmt.Sprintf("a|%s|%s|%s|%s", ti.traderID, dec.SourceFillID, eventType, evStatus)
	}

	detail := buildActionDetail(dec, errorMsg)
	if timing, err := ti.store.CopyTrade().GetExecutionTiming(dec.ExecutionIntentID); err == nil {
		if detail == nil {
			detail = map[string]interface{}{}
		}
		detail["timing"] = timing
	}
	if intent, err := ti.store.CopyTrade().GetExecutionIntentByID(dec.ExecutionIntentID); err == nil {
		if detail == nil {
			detail = map[string]interface{}{}
		}
		detail["requested_quantity"], detail["quantized_quantity"] = intent.RequestedQuantity, intent.QuantizedQuantity
		detail["quantity_step"] = intent.QuantityStep
		detail["filled_quantity"], detail["filled_notional"] = intent.FilledQuantity, intent.FilledNotional
		detail["residual_quantity"] = math.Max(0, intent.TargetQuantity-intent.FilledQuantity)
		detail["notional_gap"] = math.Max(0, intent.RequestedNotional-intent.FilledNotional)
		detail["reason_code"], detail["catchup_reason"] = intent.ReasonCode, intent.LastCatchupReason
	}
	ti.recordCopyEvent(&store.CopyTradeEvent{
		Category:    store.CopyEventCategoryAction,
		EventType:   eventType,
		Severity:    severity,
		Symbol:      dec.Symbol,
		Side:        side,
		MarginMode:  dec.MarginMode,
		LeaderPosID: dec.LeaderPosID,
		SignalID:    signalID,
		Status:      evStatus,
		Price:       dec.EntryPrice,
		Notional:    dec.PositionSizeUSD,
		Summary:     buildActionSummary(eventType, dec, evStatus, errorMsg),
		Detail:      detail,
		DedupKey:    dedup,
	})
}

// classifyCopyAction 把决策 action 归一化为动作事件类型与方向。
func classifyCopyAction(action string) (eventType, side string) {
	switch action {
	case "open_long":
		return store.CopyEventTypeOpen, "long"
	case "open_short":
		return store.CopyEventTypeOpen, "short"
	case "reduce_long":
		return store.CopyEventTypeReduce, "long"
	case "reduce_short":
		return store.CopyEventTypeReduce, "short"
	case "close_long":
		return store.CopyEventTypeClose, "long"
	case "close_short":
		return store.CopyEventTypeClose, "short"
	}
	return "", ""
}

func buildActionSummary(eventType string, dec *decision.Decision, evStatus, errorMsg string) string {
	label := map[string]string{
		store.CopyEventTypeOpen:   "开仓",
		store.CopyEventTypeAdd:    "加仓",
		store.CopyEventTypeReduce: "减仓",
		store.CopyEventTypeClose:  "平仓",
	}[eventType]
	switch evStatus {
	case "failed":
		return fmt.Sprintf("%s %s 执行失败: %s", label, dec.Symbol, errorMsg)
	case "skipped":
		return fmt.Sprintf("%s %s 跳过（未下单）", label, dec.Symbol)
	default:
		if dec.PositionSizeUSD > 0 {
			return fmt.Sprintf("%s %s %.2f USDT", label, dec.Symbol, dec.PositionSizeUSD)
		}
		return fmt.Sprintf("%s %s", label, dec.Symbol)
	}
}

func buildActionDetail(dec *decision.Decision, errorMsg string) map[string]interface{} {
	d := map[string]interface{}{}
	if dec.CopyLeaderEquity > 0 {
		d["leader_equity"] = dec.CopyLeaderEquity
		d["follower_equity"] = dec.CopyFollowerEquity
		d["copy_coefficient"] = dec.CopyCoefficient
		d["source_notional"] = dec.SourceNotional
		d["target_notional"] = dec.CopyFollowerEquity * dec.CopyCoefficient * dec.SourceNotional / dec.CopyLeaderEquity
	}
	if dec.SourceSnapshotMS > 0 {
		d["source_snapshot_ms"] = dec.SourceSnapshotMS
	}
	if dec.SignalObservedMS > 0 {
		d["signal_observed_ms"] = dec.SignalObservedMS
	}
	if dec.LeaderExitScope != "" {
		d["leader_exit_scope"] = dec.LeaderExitScope
	}

	if dec.ExecutionIntentID > 0 {
		d["intent_id"] = dec.ExecutionIntentID
	}
	if dec.SourceFillID != "" {
		d["source_fill_id"] = dec.SourceFillID
	}
	if dec.LeaderPosID != "" {
		d["leader_pos_id"] = dec.LeaderPosID
	}
	if dec.SourceRevision > 0 {
		d["source_revision"] = dec.SourceRevision
	}
	if dec.RequestedQuantity > 0 {
		d["requested_quantity"] = dec.RequestedQuantity
	}
	if dec.QuantizedQuantity > 0 {
		d["quantized_quantity"] = dec.QuantizedQuantity
	}
	if dec.FilledQuantity > 0 {
		d["filled_quantity"] = dec.FilledQuantity
	}
	if dec.ExecutionStatus != "" {
		d["final_status"] = dec.ExecutionStatus
	}
	if dec.ExecutionReasonCode != "" {
		d["reason_code"] = dec.ExecutionReasonCode
	}
	if dec.Leverage > 0 {
		d["leverage"] = dec.Leverage
	}
	if dec.CloseRatio > 0 {
		d["close_ratio"] = dec.CloseRatio
	}
	if dec.LeaderPosSize > 0 {
		d["leader_pos_size"] = dec.LeaderPosSize
	}
	if dec.ExchangeOrderID != "" {
		d["exchange_order_id"] = dec.ExchangeOrderID
	}
	if dec.SourceSymbol != "" {
		d["source_symbol"] = dec.SourceSymbol
	}
	if dec.ExecutionSymbol != "" {
		d["execution_symbol"] = dec.ExecutionSymbol
	}
	if dec.ValueCurrency != "" {
		d["value_currency"] = dec.ValueCurrency
	}
	if dec.ExecutionSettleAsset != "" {
		d["execution_settle_asset"] = dec.ExecutionSettleAsset
	}
	if errorMsg != "" {
		d["error"] = errorMsg
	}
	if len(d) == 0 {
		return nil
	}
	return d
}

// commitCopyGuardReentryFill is the post-exchange transactional commit for a
// reentry. The store changes the stopped mapping, cycle and new attempt in one
// transaction so protection is never built against a half-committed lifecycle.
func (ti *TraderIntegration) commitCopyGuardReentryFill(dec *decision.Decision) error {
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if err != nil {
		return err
	}
	quantity := math.Abs(dec.FilledQuantity)
	if quantity <= 0 && dec.EntryPrice > 0 {
		quantity = dec.PositionSizeUSD / dec.EntryPrice
	}
	if dec.ExecutionIntentID > 0 {
		intent, intentErr := ti.store.CopyTrade().GetExecutionIntentByID(dec.ExecutionIntentID)
		if intentErr != nil {
			return intentErr
		}
		attemptQuantity := dec.QuantizedQuantity
		if attemptQuantity <= 0 {
			attemptQuantity = intent.QuantizedQuantity
		}
		orderTerminal := isTerminalExchangeOrderState(dec.ExchangeOrderState)
		result, applyErr := ti.store.CopyTrade().ApplyAIReentryFillSnapshot(store.AIReentryFillSnapshot{
			IntentID:           intent.ID,
			TraderID:           ti.traderID,
			ClientOrderID:      dec.ClientOrderID,
			ExchangeOrderID:    dec.ExchangeOrderID,
			ExchangeState:      dec.ExchangeOrderState,
			CumulativeQuantity: quantity,
			CumulativeNotional: dec.EntryPrice * quantity,
			AveragePrice:       dec.EntryPrice,
			AttemptQuantity:    attemptQuantity,
			LeaderTargetSize:   dec.LeaderPosSize,
			OrderTerminal:      orderTerminal,
		})
		if applyErr != nil {
			return applyErr
		}
		dec.FilledQuantity = result.CumulativeQuantity
		dec.PositionSizeUSD = result.CumulativeNotional
		dec.ExecutionStatus = result.IntentStatus
		if result.IntentStatus == store.ExecutionIntentPartiallyFilled {
			dec.ExecutionReasonCode = "EXCHANGE_ORDER_PARTIAL"
		} else {
			dec.ExecutionReasonCode = ""
		}
		if result.FirstFill {
			ti.markManualReentryOutcome(cycle.ID, store.ManualReentryStatusExecuted, "")
			ti.clearRiskExitGate(cycle.LeaderPosID, cycle.ID)
		}
		if orderTerminal && attemptQuantity > 0 {
			_ = ti.store.ReentryAI().ReduceCopyGuardRiskToFill(cycle.ID, intent.AttemptNo, result.CumulativeQuantity, attemptQuantity)
		}
		return nil
	}
	metadata := map[string]interface{}{
		"activate_mapping":  true,
		"leader_size":       dec.LeaderPosSize,
		"client_order_id":   dec.ClientOrderID,
		"exchange_order_id": dec.ExchangeOrderID,
	}
	if err = ti.store.CopyTrade().RecordCopyGuardReentryFilled(cycle, dec.EntryPrice, dec.PositionSizeUSD, quantity, 0, metadata); err != nil {
		return err
	}
	ti.markManualReentryOutcome(cycle.ID, store.ManualReentryStatusExecuted, "")
	ti.clearRiskExitGate(cycle.LeaderPosID, cycle.ID)
	return nil
}

// handleReentryLifecycleCommitFailure handles the exceptional case where the
// exchange filled an entry but the local lifecycle transaction could not be
// committed. It never continues to protection using a stale attempt number.
// The position is closed, the candidate is terminal, and the in-flight risk is
// retained as consumed rather than incorrectly returned to the live budget.
func (ti *TraderIntegration) handleReentryLifecycleCommitFailure(dec *decision.Decision, cause error) {
	ti.protectionMu.Lock()
	defer ti.protectionMu.Unlock()
	cycle, cycleErr := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if cycleErr != nil {
		logger.Errorf("[CopyGuard] trader=%s event=REENTRY_LIFECYCLE_COMMIT_FAILED reason=%v lifecycle_error=%v", ti.traderID, cause, cycleErr)
		return
	}
	attemptNo := cycle.ReentryCount + 1
	reason := "post-fill lifecycle commit failed: " + cause.Error()
	metadata := map[string]interface{}{"attempt_no": attemptNo, "client_order_id": dec.ClientOrderID, "exchange_order_id": dec.ExchangeOrderID, "error": cause.Error()}
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_RECOVERY_PENDING", Price: dec.EntryPrice, Notional: dec.PositionSizeUSD, Metadata: metadata})

	_, ok := ti.executor.(EmergencyPositionCloser)
	if !ok {
		metadata["forced_exit_error"] = "executor does not support emergency close"
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "GUARD_FORCED_EXIT_FAILED", Metadata: metadata})
		ti.notifyProtection(cycle, "AI 重入成交账本提交失败", reason+"；执行器不支持紧急平仓，系统已冻结本候选，禁止重复入场。", fmt.Sprintf("reentry_commit_failed_%d", attemptNo))
		return
	}
	exitScope, exitQuantity, scopeErr := ti.uncommittedReentryExitScope(dec, cycle)
	if scopeErr != nil {
		metadata["forced_exit_error"] = scopeErr.Error()
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "GUARD_FORCED_EXIT_FAILED", Metadata: metadata})
		ti.notifyProtection(cycle, "AI 重入异常仓位归属待核实", reason+"；"+scopeErr.Error(), fmt.Sprintf("reentry_commit_scope_unknown_%d", attemptNo))
		return
	}
	if _, closeErr := ti.closeCopyGuardPositionWithQuantity(exitScope, exitQuantity, false); closeErr != nil {
		metadata["forced_exit_error"] = closeErr.Error()
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "GUARD_FORCED_EXIT_FAILED", Metadata: metadata})
		ti.notifyProtection(cycle, "AI 重入成交账本提交失败且退出失败", reason+"；强制退出失败: "+closeErr.Error(), fmt.Sprintf("reentry_commit_exit_failed_%d", attemptNo))
		return
	}
	if qty, known := exitQuantity(); !known || qty > 0 {
		metadata["residual_quantity"] = qty
		metadata["forced_exit_error"] = "position flatness not confirmed"
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "GUARD_FORCED_EXIT_FAILED", Metadata: metadata})
		ti.notifyProtection(cycle, "AI 重入异常退出待确认", reason+"；退出后未能确认仓位归零，系统保持冻结并禁止重复入场。", fmt.Sprintf("reentry_commit_flat_unknown_%d", attemptNo))
		return
	}
	if err := ti.store.CopyTrade().FinalizeUncommittedReentryExit(cycle.ID, attemptNo); err != nil {
		return
	}
	_ = ti.store.ReentryAI().ConsumeCopyGuardRisk(cycle.ID, attemptNo)
	if candidate, candidateErr := ti.store.ReentryAI().GetReentryCandidateByCycle(cycle.ID); candidateErr == nil {
		metadata["candidate_id"] = candidate.ID
		_ = ti.store.ReentryAI().MarkReentryCandidateStatus(candidate.ID, store.ReentryCandidateInvalidated, reason)
	}
	status := store.CopyGuardStoppedWatching
	if cycleConfig := copyGuardLifecycleConfig(cycle, ti.engine.config); cycleConfig != nil && cycleConfig.RiskReentryDecisionMode == "ai_guarded" {
		status = store.CopyGuardAIAbandoned
	}
	_ = ti.store.CopyTrade().UpdateCopyGuardObservation(cycle.ID, status, cycle.LeaderEntryPrice, cycle.LastObservedPrice, 0)
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "FORCED_EXIT", Price: dec.EntryPrice, Notional: dec.PositionSizeUSD, Metadata: metadata})
	ti.notifyProtection(cycle, "AI 重入异常已强制退出", reason+"；仓位已确认归零，本候选已终止。", fmt.Sprintf("reentry_commit_forced_exit_%d", attemptNo))
}

// updatePositionMapping 更新仓位映射（执行成功后调用）
// 根据 action 类型执行不同操作：
//   - open_long/open_short: 保存新映射 或 加仓（根据数据库是否已有映射判断）
//   - close_long/close_short: 关闭映射 或 减仓（根据是否还有持仓判断）
func (ti *TraderIntegration) copyGuardEntryATR(symbol string, entryPrice float64) float64 {
	if ti.engine == nil || ti.engine.config == nil {
		return 0
	}
	cfg := ti.engine.config
	atr, _ := market.CachedOKXATR(symbol, cfg.RiskATRTimeframe, cfg.RiskATRPeriod, riskATRCacheMaxAge(cfg))
	if atr <= 0 && entryPrice > 0 {
		atr = entryPrice * cfg.RiskATRFallbackPct
	}
	return atr
}

func (ti *TraderIntegration) updatePositionMapping(dec *decision.Decision, committed ...bool) {
	if ti.riskExitGateActive(dec) {
		return // Late fills were audited; only the pending-exit monitor owns them.
	}
	// 无 posId 时跳过（Hyperliquid 或其他场景）
	if dec.LeaderPosID == "" {
		return
	}

	copyTradeStore := ti.store.CopyTrade()
	mappingAlreadyCommitted := len(committed) > 0 && committed[0]
	// 从 action 推断操作类型
	switch dec.Action {
	case "open_long", "open_short":
		// 推断本次决策对应的方向
		expectedSide := "long"
		if dec.Action == "open_short" {
			expectedSide = "short"
		}

		// 判断是新开仓还是加仓：查数据库映射
		existingMapping, err := copyTradeStore.GetActiveMapping(ti.traderID, dec.LeaderPosID)
		if err != nil {
			logger.Warnf("⚠️ [%s] 查询映射失败: %v", ti.traderID, err)
		}

		// 🔑 F2: 反手方向检测自愈
		// 触发条件：领航员在 OKX NET 模式下复用同一 posId 但翻转方向
		// （例如领航员先平 LONG 再开 SHORT，OKX 复用槽位 posId）
		// 处理：将旧映射关闭，让下面的"无映射"分支走新开仓写入正确方向
		if existingMapping != nil && existingMapping.Side != expectedSide {
			logger.Warnf("⚠️ [%s] posId 方向变更检测 | posId=%s 旧 side=%s 新 side=%s → 关闭旧映射并重建",
				ti.traderID, dec.LeaderPosID, existingMapping.Side, expectedSide)
			if SupportsCopyGuard(ti.engine.config.ProviderType) && ti.engine.config.RiskPolicyVersion >= 4 {
				oldCycle, cycleErr := ti.protectionCycleForDecision(dec)
				if cycleErr == nil {
					if mgr, ok := ti.executor.(ProtectiveStopManagerV4); ok {
						if order, orderErr := copyTradeStore.GetCopyGuardProtectiveOrder(oldCycle.ID); orderErr == nil {
							if cancelErr := ti.cancelProtectiveOrderForCycle(mgr, oldCycle, order); cancelErr != nil {
								ti.markProtectionIssue(oldCycle, store.CopyGuardProtectionUnknown, "PROTECTION_VERIFY_UNKNOWN", cancelErr, oldCycle.ProtectionCoverage, false)
								ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "PROTECTION_CANCEL_UNCONFIRMED", cancelErr.Error())
								return
							}
						} else if !errors.Is(orderErr, sql.ErrNoRows) {
							ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "PROTECTION_QUERY_UNCONFIRMED", orderErr.Error())
							return
						}
					} else {
						_, orderErr := copyTradeStore.GetCopyGuardProtectiveOrder(oldCycle.ID)
						if orderErr == nil {
							err := fmt.Errorf("executor cannot cancel protective order before leader reversal")
							ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "PROTECTION_CANCEL_UNCONFIRMED", err.Error())
							return
						}
						if !errors.Is(orderErr, sql.ErrNoRows) {
							ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "PROTECTION_QUERY_UNCONFIRMED", orderErr.Error())
							return
						}
					}
					emitWatchSummary(copyTradeStore, ti.traderID, oldCycle, dec.EntryPrice)
					if shadowErr := ti.finalizeCopyGuardPositionMarginShadow(oldCycle.ID, dec.EntryPrice); shadowErr != nil {
						logger.Warnf("⚠️ [%s] 80%% 影子评测闭合失败 | cycle=%d: %v", ti.traderID, oldCycle.ID, shadowErr)
					}
					if sourceErr := copyTradeStore.SetCopyGuardBaselineSource(oldCycle.ID, "leader_fill"); sourceErr != nil {
						ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "BASELINE_SOURCE_PERSIST_FAILED", sourceErr.Error())
						return
					}
					if closeErr := copyTradeStore.CloseCopyGuardCycle(oldCycle.ID, store.CopyGuardLeaderReversed, oldCycle.ActualPnL, oldCycle.BaselinePnL, oldCycle.Fees, oldCycle.FundingFee, oldCycle.LiquidationPenalty, oldCycle.Slippage); closeErr != nil {
						ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "COPY_GUARD_CYCLE_CLOSE_FAILED", closeErr.Error())
						return
					}
					_ = copyTradeStore.SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: oldCycle.ID, TraderID: ti.traderID, Type: "LEADER_REVERSED", Price: dec.EntryPrice, Metadata: map[string]interface{}{"old_side": oldCycle.Side, "new_side": expectedSide}})
				} else if !errors.Is(cycleErr, sql.ErrNoRows) {
					ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "COPY_GUARD_CYCLE_QUERY_FAILED", cycleErr.Error())
					return
				}
			}
			if err := copyTradeStore.CloseMapping(ti.traderID, dec.LeaderPosID, dec.EntryPrice); err != nil {
				logger.Warnf("⚠️ [%s] 关闭旧方向映射失败: %v", ti.traderID, err)
				ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "MAPPING_REVERSAL_CLOSE_FAILED", err.Error())
				return
			}
			existingMapping = nil // 走下方"新开仓"分支重建
		}

		if mappingAlreadyCommitted {
			if SupportsCopyGuard(ti.engine.config.ProviderType) && ti.engine.config.RiskPolicyVersion >= 4 && (ti.engine.config.RiskStopLossEnabled || ti.engine.config.RiskLiquidationGuardEnabled) {
				_, cycleErr := ti.protectionCycleForDecision(dec)
				if errors.Is(cycleErr, sql.ErrNoRows) {
					// A current execution intent creates mapping + cycle + attempt 0 +
					// initial-fill event in CommitLeaderExecutionFill. If an older row
					// lacks that atomic ledger, recover only from durable first-fill
					// evidence; never manufacture INITIAL_ENTRY_FILLED from today's
					// weighted-average position.
					cycleErr = nil
					if existingMapping == nil {
						existingMapping, cycleErr = copyTradeStore.GetActiveMapping(ti.traderID, dec.LeaderPosID)
					}
					if cycleErr == nil && existingMapping != nil {
						_, _, cycleErr = ti.ensureV4CycleForMapping(existingMapping, nil, "post-fill lifecycle recovery")
					}
				}
				if cycleErr != nil {
					logger.Warnf("⚠️ [%s] 恢复 Copy Guard 生命周期失败: %v", ti.traderID, cycleErr)
					ti.recordProtectionFollowup(dec, "COPY_GUARD_CYCLE_RECOVERY_PENDING", cycleErr)
				}
			}
		} else if existingMapping != nil {
			// 映射已存在 → 加仓：增加加仓次数
			if err := copyTradeStore.IncrementAddCount(ti.traderID, dec.LeaderPosID); err != nil {
				logger.Warnf("⚠️ [%s] 更新加仓次数失败: %v", ti.traderID, err)
			} else {
				logger.Infof("📝 [%s] 加仓次数已更新 | posId=%s %s (第 %d 次加仓)",
					ti.traderID, dec.LeaderPosID, dec.Symbol, existingMapping.AddCount+1)
			}
			// 更新 lastKnownSize（领航员当前持仓数量）
			if dec.LeaderPosSize > 0 {
				if err := copyTradeStore.UpdateLastKnownSize(ti.traderID, dec.LeaderPosID, dec.LeaderPosSize); err != nil {
					logger.Warnf("⚠️ [%s] 更新 lastKnownSize 失败: %v", ti.traderID, err)
				}
			}
		} else {
			// 无映射 → 新开仓：保存映射
			mapping := &store.CopyTradePositionMapping{
				TraderID:      ti.traderID,
				LeaderPosID:   dec.LeaderPosID,
				LeaderID:      ti.engine.config.LeaderID,
				Symbol:        dec.Symbol,
				Side:          expectedSide,
				MarginMode:    dec.MarginMode,
				OpenedAt:      time.Now(),
				OpenPrice:     dec.EntryPrice,
				OpenSizeUSD:   dec.PositionSizeUSD,
				LastKnownSize: dec.LeaderPosSize, // 记录领航员当前持仓数量
				SourceSymbol:  dec.SourceSymbol, ExecutionSymbol: dec.ExecutionSymbol,
				SourceQuoteAsset: dec.ValueCurrency, ExecutionSettleAsset: dec.ExecutionSettleAsset,
			}

			if err := copyTradeStore.SavePositionMapping(mapping); err != nil {
				logger.Warnf("⚠️ [%s] 保存仓位映射失败: %v", ti.traderID, err)
			} else {
				logger.Infof("📝 [%s] 仓位映射已保存 | posId=%s %s %s %s lastKnownSize=%.4f",
					ti.traderID, dec.LeaderPosID, dec.Symbol, expectedSide, dec.MarginMode, dec.LeaderPosSize)
				if SupportsCopyGuard(ti.engine.config.ProviderType) && ti.engine.config.RiskPolicyVersion >= 4 && (ti.engine.config.RiskStopLossEnabled || ti.engine.config.RiskLiquidationGuardEnabled) {
					// No execution intent means there is no durable proof that this
					// callback represents the immutable first fill. Keep following, but
					// recover it as LEGACY_UNVERIFIED so fixed anchoring and scoring stay
					// disabled for this lifecycle.
					if _, _, recoverErr := ti.ensureV4CycleForMapping(mapping, nil, "post-fill callback has no execution intent"); recoverErr != nil {
						logger.Warnf("⚠️ [%s] 恢复未验证 Copy Guard 生命周期失败: %v", ti.traderID, recoverErr)
					}
				}
			}
		}
		if SupportsCopyGuard(ti.engine.config.ProviderType) && ti.engine.config.RiskPolicyVersion >= 4 && dec.ExecutionIntentID > 0 && dec.ExchangeOrderID != "" {
			if cycle, cycleErr := ti.protectionCycleForDecision(dec); cycleErr == nil {
				_ = copyTradeStore.BindExecutionIntentCycle(dec.ExecutionIntentID, cycle.ID)
				_ = copyTradeStore.UpdateCopyGuardExecutionOrder(cycle.ID, dec.ExchangeOrderID, "")
				_ = copyTradeStore.UpdateCopyGuardAttemptIdentity(cycle.ID, cycle.ReentryCount, "", dec.ExchangeOrderID, "")
			}
		} else if SupportsCopyGuard(ti.engine.config.ProviderType) && ti.engine.config.RiskPolicyVersion >= 4 && dec.ExecutionIntentID > 0 {
			if cycle, cycleErr := ti.protectionCycleForDecision(dec); cycleErr == nil {
				_ = copyTradeStore.BindExecutionIntentCycle(dec.ExecutionIntentID, cycle.ID)
			}
		}

	case "reduce_long", "reduce_short":
		// 减仓：增加减仓次数
		if !mappingAlreadyCommitted {
			if err := copyTradeStore.IncrementReduceCount(ti.traderID, dec.LeaderPosID); err != nil {
				logger.Warnf("⚠️ [%s] 更新减仓次数失败: %v", ti.traderID, err)
			}
			// 更新 lastKnownSize（领航员当前持仓数量）
			if dec.LeaderPosSize > 0 {
				if err := copyTradeStore.UpdateLastKnownSize(ti.traderID, dec.LeaderPosID, dec.LeaderPosSize); err != nil {
					logger.Warnf("⚠️ [%s] 更新 lastKnownSize 失败: %v", ti.traderID, err)
				}
			}
		}
		if SupportsCopyGuard(ti.engine.config.ProviderType) && ti.engine.config.RiskPolicyVersion >= 4 && dec.ExchangeOrderID != "" {
			if cycle, cycleErr := ti.protectionCycleForDecision(dec); cycleErr == nil {
				_ = copyTradeStore.UpdateCopyGuardExecutionOrder(cycle.ID, "", dec.ExchangeOrderID)
			}
		}

	case "close_long", "close_short":
		if SupportsCopyGuard(ti.engine.config.ProviderType) && ti.engine.config.RiskPolicyVersion >= 4 {
			if mappingAlreadyCommitted {
				// The business fill is already final. Its first protection
				// callback has the same separation as subsequent retries.
				protectionDec := *dec
				protectionDec.ExecutionIntentID = 0
				if _, err := ti.finalizeCopyGuardCycleState(&protectionDec, false); err != nil {
					ti.recordProtectionFollowup(dec, "COMPLETED_EXIT_PROTECTION_PENDING", err)
				} else {
					_ = copyTradeStore.ResolveRuntimeIssue(ti.traderID, "protection", dec.LeaderPosID)
				}
			} else {
				ti.finalizeCopyGuardCycle(dec)
			}
		}
		// 平仓：关闭映射
		if !mappingAlreadyCommitted {
			if err := copyTradeStore.CloseMapping(ti.traderID, dec.LeaderPosID, dec.EntryPrice); err != nil {
				logger.Warnf("⚠️ [%s] 关闭仓位映射失败: %v", ti.traderID, err)
			} else {
				logger.Infof("📝 [%s] 仓位映射已关闭 | posId=%s %s",
					ti.traderID, dec.LeaderPosID, dec.Symbol)
			}
		}
	}
}

func (ti *TraderIntegration) finalizeCopyGuardCycle(dec *decision.Decision) {
	_, _ = ti.finalizeCopyGuardCycleState(dec, false)
}

// finalizeCopyGuardCycleState performs the exchange-side protection cleanup and
// lifecycle accounting transition. When closeMapping is true, the final
// lifecycle transition and mapping close share one store transaction; this is
// required by the confirmed-flat benign-close recovery path.
func (ti *TraderIntegration) finalizeCopyGuardCycleState(dec *decision.Decision, closeMapping bool) (bool, error) {
	if ti == nil || ti.store == nil || dec == nil || dec.LeaderPosID == "" {
		return false, fmt.Errorf("invalid Copy Guard cycle finalization")
	}
	if !ti.protectionAsync.Load() {
		ti.protectionMu.Lock()
		defer ti.protectionMu.Unlock()
	}

	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if keep, groupErr := ti.store.CopyTrade().FollowGroupKeepsProtection(cycle.ID); groupErr != nil {
		return false, groupErr
	} else if keep {
		// Source-member completion (or a paused source ending) does not end
		// the actual position protected by this immutable cycle.
		return false, nil
	}
	if !ti.protectionAsync.Load() {
		order, orderErr := ti.store.CopyTrade().GetCopyGuardProtectiveOrder(cycle.ID)
		switch {
		case orderErr == nil:
			mgr, ok := ti.executor.(ProtectiveStopManagerV4)
			if !ok {
				cancelErr := fmt.Errorf("executor cannot cancel and confirm protective order %s", order.AlgoID)
				ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_CANCEL_UNCONFIRMED", cancelErr, cycle.ProtectionCoverage, false)
				ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "PROTECTION_CANCEL_UNCONFIRMED", cancelErr.Error())
				return true, cancelErr
			}
			if cancelErr := ti.cancelProtectiveOrderForCycle(mgr, cycle, order); cancelErr != nil {
				ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_CANCEL_UNCONFIRMED", cancelErr, cycle.ProtectionCoverage, false)
				ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "PROTECTION_CANCEL_UNCONFIRMED", cancelErr.Error())
				return true, cancelErr
			}
			if healthErr := ti.store.CopyTrade().UpdateCopyGuardProtectionHealth(cycle.ID, store.CopyGuardProtectionCanceled, 0, "", cycle.FollowerPosID, cycle.EntryOrderID, false); healthErr != nil {
				ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "PROTECTION_CANCEL_PERSIST_FAILED", healthErr.Error())
				return true, healthErr
			}
		case errors.Is(orderErr, sql.ErrNoRows):
			// No exchange protection was ever persisted for this lifecycle.
		default:
			queryErr := fmt.Errorf("query protective order before cycle finalization: %w", orderErr)
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_QUERY_UNCONFIRMED", queryErr, cycle.ProtectionCoverage, false)
			ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "PROTECTION_QUERY_UNCONFIRMED", queryErr.Error())
			return true, queryErr
		}
	}
	// A source snapshot may report a close transition before its close price is
	// populated. Never feed zero into the short-return formula: that creates a
	// fictitious +100% no-Guard baseline. Prefer authoritative leader history,
	// then explicitly label the last observed mark as an estimate.
	closePrice, baselineSource := dec.EntryPrice, "leader_fill"
	leaderAccountScope := dec.IsCopyTrade && dec.LeaderExitScope == leaderAccountExitScope
	if leaderAccountScope && closePrice > 0 {
		baselineSource = "source_snapshot_mark"
		if dec.LeaderReversed {
			baselineSource = "leader_reversal_mark"
		}
	}
	if closePrice <= 0 && ti.engine != nil && !leaderAccountScope {
		if rec := ti.engine.lookupLeaderHistory(dec.LeaderPosID, cycle.Symbol, cycle.Side); rec != nil && rec.ExitPrice > 0 {
			closePrice, baselineSource = rec.ExitPrice, "leader_history"
		}
	}
	if closePrice <= 0 && cycle.LastObservedPrice > 0 {
		closePrice, baselineSource = cycle.LastObservedPrice, "last_observed"
	}
	if closePrice <= 0 {
		baselineSource = "missing"
	}
	// own-path 口径：每个 attempt 按自身名义持有到领航员平仓价的反事实盈亏。
	// attempt 数据不完整时回退旧口径（影子名义）；价格仍缺失时保持已实现
	// 部分但将基线标为 missing，汇总不得把它当成可评分保护效果。
	attempts, _ := ti.store.CopyTrade().ListCopyGuardAttempts(cycle.ID)
	baseline, ok := ComputeOwnPathBaseline(cycle, attempts, closePrice)
	if !ok {
		baseline = cycle.BaselineRealizedPnL
		if cycle.LeaderEntryPrice > 0 && closePrice > 0 {
			move := (closePrice - cycle.LeaderEntryPrice) / cycle.LeaderEntryPrice
			if cycle.Side == "short" {
				move = -move
			}
			baseline += cycle.BaselineNotional * move
		}
	}
	// 观察期收尾统计（挽回/错过、门控占比等）须在周期关闭前写入；
	// 领航员平仓价即 dec.EntryPrice（close 信号的成交价）
	emitWatchSummary(ti.store.CopyTrade(), ti.traderID, cycle, closePrice)
	if shadowErr := ti.finalizeCopyGuardPositionMarginShadow(cycle.ID, closePrice); shadowErr != nil {
		logger.Warnf("⚠️ [%s] 80%% 影子评测闭合失败 | cycle=%d: %v", ti.traderID, cycle.ID, shadowErr)
	}
	terminalStatus, terminalEvent := store.CopyGuardLeaderClosed, "LEADER_CLOSED"
	if dec.LeaderReversed {
		terminalStatus, terminalEvent = store.CopyGuardLeaderReversed, "LEADER_REVERSED"
	}
	if closeMapping {
		err = ti.store.CopyTrade().BeginCopyGuardAccountingAndCloseMapping(
			cycle.ID, ti.traderID, dec.LeaderPosID, terminalStatus, dec.ExchangeOrderID, baseline, closePrice,
		)
	} else {
		err = ti.store.CopyTrade().BeginCopyGuardAccounting(cycle.ID, terminalStatus, dec.ExchangeOrderID, baseline)
	}
	if err != nil {
		logger.Errorf("❌ [%s] failed to begin Copy Guard accounting cycle=%d: %v", ti.traderID, cycle.ID, err)
		ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "ACCOUNTING_COMMIT_PENDING", err.Error())
		return true, err
	}
	_ = ti.store.CopyTrade().SetCopyGuardBaselineSource(cycle.ID, baselineSource)
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: terminalEvent, Price: closePrice, Metadata: map[string]interface{}{"baseline_pnl": baseline, "baseline_source": baselineSource, "exit_order_id": dec.ExchangeOrderID, "accounting_status": store.CopyGuardAccountingPending, "old_side": cycle.Side, "new_side": oppositePositionSideOnReversal(cycle.Side, dec.LeaderReversed)}})
	if pending, err := ti.store.CopyTrade().GetCopyGuardCycle(cycle.ID); err == nil && !ti.protectionAsync.Load() {
		ti.reconcileV4CycleAccounting(pending)
	}
	return true, nil
}

func (ti *TraderIntegration) captureV4FollowerBeforeClose(dec *decision.Decision) {
	if dec == nil || ti.engine == nil || ti.engine.config == nil || !SupportsCopyGuard(ti.engine.config.ProviderType) || ti.engine.config.RiskPolicyVersion < 4 {
		return
	}
	if dec.Action != "close_long" && dec.Action != "close_short" {
		return
	}
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if err != nil {
		return
	}
	if !ti.copyGuardOwnsPosition(cycle) || ti.verifyCopyGuardContinuity(cycle) != nil {
		return
	}
	positions, err := ti.getFreshPositions()
	if err != nil {
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "ACCOUNTING_IDENTITY_CAPTURE_FAILED", Metadata: map[string]interface{}{"error": err.Error()}})
		return
	}
	for _, pos := range positions {
		if getStringField(pos, "symbol") != cycle.Symbol || !strings.EqualFold(getStringField(pos, "side"), cycle.Side) {
			continue
		}
		mode := getStringField(pos, "mgnMode", "marginMode")
		if cycle.MarginMode != "" && mode != "" && mode != cycle.MarginMode {
			continue
		}
		entry := getFloatField(pos, "entryPrice", "entry_price")
		quantity := absFloat(getFloatField(pos, "positionAmt", "quantity"))
		posID := getStringField(pos, "posId")
		_ = ti.store.CopyTrade().UpdateCopyGuardFollowerPosition(cycle.ID, posID, entry, entry*quantity)
		_ = ti.store.CopyTrade().UpdateCopyGuardAttemptPosition(cycle.ID, cycle.ReentryCount, entry, entry*quantity, quantity, cycle.ATRAtEntry)
		_ = ti.store.CopyTrade().UpdateCopyGuardAttemptIdentity(cycle.ID, cycle.ReentryCount, posID, "", "")
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "ACCOUNTING_IDENTITY_CAPTURED", Price: entry, Quantity: quantity, Metadata: map[string]interface{}{"follower_pos_id": posID}})
		return
	}
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "ACCOUNTING_IDENTITY_CAPTURE_FAILED", Metadata: map[string]interface{}{"error": "fresh follower position not found"}})
}

// ============================================================================
// 回调函数（获取跟随者账户信息）
// ============================================================================

// getBalanceFunc is the legacy/execution-capacity callback. Production
// proportional sizing receives authoritative total equity separately through
// WithFollowerEquity; available balance only limits the concrete attempt.
func (ti *TraderIntegration) getBalanceFunc() func() float64 {
	return func() float64 {
		info, err := ti.executor.GetAccountInfo()
		if err != nil {
			logger.Warnf("⚠️ [%s] 获取账户余额失败: %v", ti.traderID, err)
			return 0
		}

		// 🔑 优先使用可用余额（实际可开仓的资金）
		// 这样跟单金额会基于实际可用资金计算，避免因余额不足导致下单失败
		if avail, ok := info["available_balance"].(float64); ok && avail > 0 {
			return avail
		}

		// 回退：如果没有 available_balance 或为 0，使用 total_equity
		// (兼容老接口或特殊情况，如减仓/平仓时可用余额为0但仍需计算)
		if equity, ok := info["total_equity"].(float64); ok {
			return equity
		}
		return 0
	}
}

// getEquityFunc is intentionally separate from available balance. Margin already in use must not
// make an existing position's risk denominator shrink.
func (ti *TraderIntegration) getEquityFunc() func() float64 {
	return func() float64 {
		info, err := ti.executor.GetAccountInfo()
		if err != nil {
			logger.Warnf("⚠️ [%s] 获取账户权益失败: %v", ti.traderID, err)
			return 0
		}
		for _, key := range []string{"total_equity", "totalEquity", "totalWalletBalance", "wallet_balance"} {
			if equity, ok := info[key].(float64); ok && equity > 0 {
				return equity
			}
		}
		return 0
	}
}

// getPositionsFunc 返回获取持仓的函数
func (ti *TraderIntegration) getPositionsFunc() func() map[string]*Position {
	return func() map[string]*Position {
		positions := make(map[string]*Position)

		// 获取交易所持仓 (返回 []map[string]interface{})
		exchangePositions, err := ti.executor.GetPositions()
		if err != nil {
			logger.Warnf("⚠️ [%s] 获取持仓失败: %v", ti.traderID, err)
			return positions
		}

		// 转换为跟单模块的持仓格式
		// 兼容不同 trader 的字段名格式
		for _, pos := range exchangePositions {
			symbol, _ := pos["symbol"].(string)
			sideStr, _ := pos["side"].(string)

			// 数量字段: 优先 positionAmt (OKX), 回退 quantity (Binance)
			quantity := getFloatField(pos, "positionAmt", "quantity")

			// 入场价: 优先 entryPrice (OKX), 回退 entry_price (Binance)
			entryPrice := getFloatField(pos, "entryPrice", "entry_price")

			// 标记价: 优先 markPrice (OKX), 回退 mark_price (Binance)
			markPrice := getFloatField(pos, "markPrice", "mark_price")

			// 杠杆: float64 或 int
			leverage := getIntOrFloatField(pos, "leverage")

			// 未实现盈亏: 优先 unRealizedProfit (OKX), 回退 unrealized_pnl (Binance)
			unrealizedPnl := getFloatField(pos, "unRealizedProfit", "unrealized_pnl")

			// 保证金模式: OKX 特有，用于区分全仓/逐仓
			marginMode := getStringField(pos, "marginMode", "mgnMode")

			// 仓位唯一标识: OKX 特有，用于精确匹配仓位
			posId := getStringField(pos, "posId")

			if quantity == 0 {
				continue
			}

			side := SideLong
			if sideStr == "short" || sideStr == "sell" {
				side = SideShort
			}

			// 关键改进：使用 posId 作为 key（如果有），否则回退到 mgnMode key
			// posId 是 OKX 为每个仓位生成的唯一标识，100% 准确
			var key string
			if posId != "" {
				key = posId // 使用 posId 作为 key（推荐）
			} else {
				key = PositionKeyWithMode(symbol, side, marginMode) // 回退兼容
			}

			// 调试日志：显示每个持仓的详细信息
			logger.Debugf("📊 [%s] 持仓解析: %s | side=%s → %s | mgnMode=%s | posId=%s | 数量=%.4f 杠杆=%d",
				ti.traderID, symbol, sideStr, side, marginMode, posId, quantity, leverage)

			positions[key] = &Position{
				Symbol:        symbol,
				Side:          side,
				Size:          absFloat(quantity),
				EntryPrice:    entryPrice,
				MarkPrice:     markPrice,
				Leverage:      leverage,
				MarginMode:    marginMode,
				UnrealizedPnL: unrealizedPnl,
				PositionValue: absFloat(quantity) * markPrice,
				PosID:         posId,
			}
		}

		return positions
	}
}

func (ti *TraderIntegration) getPositionsResultFunc() func() (map[string]*Position, error) {
	return func() (map[string]*Position, error) {
		exchangePositions, err := ti.executor.GetPositions()
		if err != nil {
			return nil, err
		}
		return convertFollowerPositions(exchangePositions), nil
	}
}

func convertFollowerPositions(exchangePositions []map[string]interface{}) map[string]*Position {
	positions := make(map[string]*Position)
	for _, pos := range exchangePositions {
		symbol, _ := pos["symbol"].(string)
		sideStr, _ := pos["side"].(string)
		quantity := getFloatField(pos, "positionAmt", "quantity")
		if quantity == 0 {
			continue
		}
		side := SideLong
		if sideStr == "short" || sideStr == "sell" {
			side = SideShort
		}
		marginMode := getStringField(pos, "marginMode", "mgnMode")
		posID := getStringField(pos, "posId")
		key := posID
		if key == "" {
			key = PositionKeyWithMode(symbol, side, marginMode)
		}
		mark := getFloatField(pos, "markPrice", "mark_price")
		positions[key] = &Position{Symbol: symbol, Side: side, Size: absFloat(quantity), EntryPrice: getFloatField(pos, "entryPrice", "entry_price"), MarkPrice: mark, Leverage: getIntOrFloatField(pos, "leverage"), MarginMode: marginMode, UnrealizedPnL: getFloatField(pos, "unRealizedProfit", "unrealized_pnl"), PositionValue: absFloat(quantity) * mark, PosID: posID}
	}
	return positions
}

func absFloat(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// getFloatField 从 map 中获取 float64 字段，支持多个字段名回退
func getFloatField(m map[string]interface{}, keys ...string) float64 {
	for _, key := range keys {
		if val, ok := m[key]; ok {
			switch v := val.(type) {
			case float64:
				return v
			case float32:
				return float64(v)
			case int:
				return float64(v)
			case int64:
				return float64(v)
			}
		}
	}
	return 0
}

// getStringField 从 map 中获取 string 字段，支持多个字段名回退
func getStringField(m map[string]interface{}, keys ...string) string {
	for _, key := range keys {
		if val, ok := m[key]; ok {
			if s, ok := val.(string); ok {
				return s
			}
		}
	}
	return ""
}

// getIntOrFloatField 从 map 中获取 int 字段，支持 float64 类型转换
func getIntOrFloatField(m map[string]interface{}, key string) int {
	if val, ok := m[key]; ok {
		switch v := val.(type) {
		case int:
			return v
		case int64:
			return int(v)
		case float64:
			return int(v)
		case float32:
			return int(v)
		}
	}
	return 0
}

// ============================================================================
// Copy Guard 保护单管理钩子（v5）
//
// 设计原则：
//  1. SupportsCopyGuard 数据源生效（OKX/Binance；HL 不支持账户保护 SL）
//  2. 任何 SL 操作失败都不阻断主交易流程，但必须进入可保护性状态机
//     （clamp → GUARD_UNPROTECTABLE → warn/close），禁止静默裸跑
// ============================================================================

// shouldManageStopLoss 判断当前决策是否走 Copy Guard 保护单管理路径
// 返回 false 时跳过所有 SL 钩子（透明降级）
func (ti *TraderIntegration) shouldManageStopLoss(dec *decision.Decision) bool {
	if ti.riskExitGateActive(dec) {
		return false // Never re-arm an already triggered lifecycle after a late fill.
	}
	if ti.engine == nil || ti.engine.config == nil {
		return false
	}
	if !SupportsCopyGuard(ti.engine.config.ProviderType) {
		return false
	}
	// Copy Guard protective stops are a v4+ feature: cycles are only created for
	// v4 configs. Gating on the version here keeps this in lockstep with cycle
	// creation so we never try to attach a protective stop to a lifecycle that
	// was never opened (legacy configs, e.g. a Binance follower whose stored
	// risk_stop_loss_enabled defaults to true but risk_policy_version is 0).
	// For OKX this is a no-op: an OKX follower with stop loss enabled is always
	// upgraded to v4 (upgradeLegacyRiskPolicy).
	if ti.engine.config.RiskPolicyVersion < 4 {
		return false
	}
	if dec == nil || dec.Symbol == "" {
		return false
	}
	if !(ti.engine.config.RiskStopLossEnabled || ti.engine.config.RiskLiquidationGuardEnabled) {
		if dec.LeaderPosID == "" || ti.store == nil {
			return false
		}
		if _, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID); err != nil {
			return false
		}
	}
	return true
}

// stopTriggerReferencePrice returns the price the venue will actually compare
// the protective trigger against, plus a label for diagnostics.
//
// The stop is armed with slTriggerPxType = RiskTriggerPriceType (mark by
// default), so checking "is this stop already crossed?" against the last traded
// price asks the wrong question. Mark and last routinely diverge by 0.1-0.5%
// during the volatility spikes that produce these stops, which is the same
// order of magnitude as the stop distance itself at high leverage — the check
// would clear a stop the venue then rejects, or reject one it would accept.
//
// positionMarkPrice comes from the fresh position read the caller already
// performed. MARK_PRICE triggers may only use that value or the authoritative
// mark-price provider; last price is intentionally forbidden because a local
// false crossing would submit a real reduce-only market exit.
func (ti *TraderIntegration) stopTriggerReferencePrice(symbol string, positionMarkPrice float64) (float64, string) {
	triggerType := ""
	if ti.engine != nil && ti.engine.config != nil {
		triggerType = ti.engine.config.RiskTriggerPriceType
	}
	return ti.stopTriggerReferencePriceForType(symbol, positionMarkPrice, triggerType)
}

func (ti *TraderIntegration) stopTriggerReferencePriceForType(symbol string, positionMarkPrice float64, triggerType string) (float64, string) {
	if strings.EqualFold(triggerType, "mark") {
		if positionMarkPrice > 0 {
			return positionMarkPrice, "mark_position"
		}
		if priceProvider, ok := ti.executor.(trader.MarkPriceProvider); ok {
			if current, err := priceProvider.GetMarkPrice(symbol); err == nil && current > 0 {
				return current, "mark_endpoint"
			}
		}
		return 0, ""
	}
	if priceProvider, ok := ti.executor.(StopLossManager); ok {
		if current, err := priceProvider.GetMarketPrice(symbol); err == nil && current > 0 {
			return current, "last"
		}
	}
	// Index-triggered stops have no local index feed; the position mark price
	// tracks the index far more closely than the last trade does.
	if positionMarkPrice > 0 {
		return positionMarkPrice, "mark"
	}
	return 0, ""
}

func (ti *TraderIntegration) recordPositionMarginMarkUnavailable(cycle *store.CopyGuardCycle, symbol, phase string, cause error) {
	if ti == nil || cycle == nil {
		return
	}
	detail := "exchange mark price is unavailable"
	if cause != nil {
		detail = cause.Error()
	}
	key := fmt.Sprintf("attempt=%d phase=%s", cycle.ReentryCount, phase)
	if !ti.shouldRecordProtectionEvent(cycle.ID, "POSITION_MARGIN_MARK_UNAVAILABLE", key) {
		return
	}
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
		CycleID: cycle.ID, TraderID: ti.traderID, Type: "POSITION_MARGIN_MARK_UNAVAILABLE",
		Metadata: map[string]interface{}{
			"attempt_no": cycle.ReentryCount, "symbol": symbol, "phase": phase,
			"reason": detail, "last_price_fallback_forbidden": true,
		},
	})
	logger.Errorf("🚨 [%s] fixed Copy Guard 缺少权威标记价，禁止用最新成交价判断穿越 | cycle=%d %s phase=%s reason=%s",
		ti.traderID, cycle.ID, symbol, phase, detail)
	ti.notifyProtection(cycle, "Copy Guard 标记价暂不可用",
		"固定比例止损不会使用最新成交价代替标记价，也不会据此主动市价平仓；系统将保留现有交易所托管保护并持续重试。原因: "+detail,
		fmt.Sprintf("position_margin_mark_unavailable_%d_%s", cycle.ReentryCount, phase))
}

// refreshStopLossAfterExecute 执行成功后用实际成交均价精确重挂保护单
//
// 调用时机：跟单开仓/加仓/部分减仓执行成功 + mapping 更新完成后（Copy Guard 数据源）
// 平仓（close_long/close_short）不重挂（仓位已清空，只撤本周期保护单）
//
// 实现细节：
//  1. 通过 GetPositionsFresh() 拿到最新本地持仓的 EntryPrice / Quantity
//  2. 用 calcStopLossPrice 算 SL 价（含 clamp / 不可保护判定）
//  3. 经 upsertV4Protection 状态机挂 algo 单并验证
//
// 失败处理：进入可保护性状态机（重试退避 → 封顶后 GUARD_UNPROTECTABLE 处置），
// 禁止静默裸跑
func (ti *TraderIntegration) refreshStopLossAfterExecute(dec *decision.Decision) {
	if !ti.shouldManageStopLoss(dec) {
		return
	}
	ti.protectionMu.Lock()
	defer ti.protectionMu.Unlock()
	positions, err := ti.getFreshPositions()
	ti.refreshStopLossAfterExecuteLocked(dec, positions, err)
}

// refreshStopLossAfterExecuteLocked is the common planner for synchronous
// position transitions and the periodic fixed-stop safety sweep. The caller
// must hold protectionMu and supply one authoritative position snapshot. This
// lets a 15-second sweep revalidate every active cycle with a single exchange
// request instead of one request per position.
func (ti *TraderIntegration) refreshStopLossAfterExecuteLocked(dec *decision.Decision, positions []map[string]interface{}, positionsErr error) {
	if !ti.shouldManageStopLoss(dec) {
		return
	}
	var err error

	if c, err := ti.protectionCycleForDecision(dec); err == nil && !ti.copyGuardOwnsPosition(c) {
		if stored, readErr := ti.store.CopyTrade().GetCopyGuardProtectiveOrder(c.ID); readErr == nil {
			if mgr, ok := ti.executor.(ProtectiveStopManagerV4); ok {
				_ = ti.cancelProtectiveOrderForCycle(mgr, c, stored)
			}
		}
		return
	}

	// close: cancel only the order belonging to this lifecycle, after close succeeds.
	switch dec.Action {
	case "close_long", "close_short":
		ti.cancelV4Protection(dec)
		return
	}

	// 拿最新持仓
	if positionsErr != nil {
		logger.Warnf("⚠️ [%s] 重挂 SL 失败（GetPositions 错误）: %v | %s", ti.traderID, positionsErr, dec.Symbol)
		ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionUnknown, "PROTECTION_VERIFY_UNKNOWN", positionsErr, 0)
		return
	}

	// 匹配本次决策对应的本地仓位
	// 优先按 posId 匹配（OKX 精确），fallback 按 symbol+side+marginMode
	expectedSide := ""
	switch dec.Action {
	case "open_long", "reduce_long":
		expectedSide = "long"
	case "open_short", "reduce_short":
		expectedSide = "short"
	default:
		return
	}

	// 本地仓位匹配：用 symbol+side+marginMode 三元组
	// 关键认知：跟随者账户的本地 posId（pos["posId"]）与领航员的 posId（dec.LeaderPosID）
	// 属于不同账户，永远不会相等，因此不能用 posId 跨账户匹配
	var matchedPos map[string]interface{}
	for _, pos := range positions {
		symbol, _ := pos["symbol"].(string)
		sideStr, _ := pos["side"].(string)
		marginMode := getStringField(pos, "marginMode", "mgnMode")
		quantity := getFloatField(pos, "positionAmt", "quantity")

		if symbol != dec.Symbol || sideStr != expectedSide || quantity == 0 {
			continue
		}

		// 优先按 marginMode 严格匹配（OKX 全仓/逐仓是独立 posId，必须区分）
		if dec.MarginMode != "" && marginMode != "" && marginMode == dec.MarginMode {
			matchedPos = pos
			break
		}
		// 仅在任一侧缺失 marginMode 时降级，不能拿另一个保证金模式的仓位挂保护。
		if matchedPos == nil && (dec.MarginMode == "" || marginMode == "") {
			matchedPos = pos
		}
	}

	if matchedPos == nil {
		if cycle, err := ti.protectionCycleForDecision(dec); err == nil {
			if cycle.ProtectionStatus == store.CopyGuardProtectionPositionAbsent || ti.confirmCopyGuardFollowerAbsent(cycle) {
				return
			}
		}
		logger.Warnf("⚠️ [%s] 重挂 SL：找不到本地仓位 | %s %s posId=%s", ti.traderID, dec.Symbol, expectedSide, dec.LeaderPosID)
		ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionDegraded, "PROTECTION_DEGRADED", fmt.Errorf("fresh follower position not found"), 0)
		return
	}

	entryPrice := getFloatField(matchedPos, "entryPrice", "entry_price")
	quantity := absFloat(getFloatField(matchedPos, "positionAmt", "quantity"))
	liquidationPrice := getFloatField(matchedPos, "liquidationPrice", "liquidation_price")
	positionMarkPrice := getFloatField(matchedPos, "markPrice", "mark_price")
	leverage := getIntOrFloatField(matchedPos, "leverage")
	if leverage <= 0 {
		leverage = dec.Leverage
	}
	if entryPrice <= 0 || quantity <= 0 {
		logger.Warnf("⚠️ [%s] 重挂 SL：本地仓位数据异常 | entry=%.4f qty=%.4f", ti.traderID, entryPrice, quantity)
		ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionDegraded, "PROTECTION_DEGRADED", fmt.Errorf("invalid fresh position entry or quantity"), 0)
		return
	}
	cycle, cycleErr := ti.protectionCycleForDecision(dec)
	if cycleErr != nil {
		logger.Errorf("❌ [%s] Copy Guard lifecycle missing before stop planning: %v", ti.traderID, cycleErr)
		ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionUnknown, "PROTECTION_CYCLE_UNAVAILABLE", cycleErr, 0)
		return
	}
	cycleConfig := copyGuardLifecycleConfig(cycle, ti.engine.config)
	if cycleConfig == nil {
		ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionUnknown, "PROTECTION_POLICY_UNAVAILABLE", fmt.Errorf("lifecycle policy unavailable"), 0)
		return
	}
	if err := ti.verifyCopyGuardContinuity(cycle); err != nil {
		if !errors.Is(err, errCopyPositionEnded) {
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "POSITION_CONTINUITY_UNVERIFIED", err, cycle.ProtectionCoverage, false)
		}
		return
	}
	if cycle.ProtectionStatus == store.CopyGuardProtectionFlatReconciling {
		// A real, continuous residual has appeared. Protection is needed again;
		// errors/empty snapshots alone must never undo a confirmed flat fact.
		if err := ti.store.CopyTrade().UpdateCopyGuardProtectionHealth(cycle.ID, store.CopyGuardProtectionPending, 0, "continuous residual position observed", cycle.FollowerPosID, cycle.EntryOrderID, false); err != nil {
			return
		}
		cycle.ProtectionStatus = store.CopyGuardProtectionPending
	}
	if err := ti.reconcileManualStop(cycle, quantity, 0); err != nil {
		if !errors.Is(err, errCopyGuardRiskExitGate) {
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "MANUAL_STOP_RECONCILING", err, cycle.ProtectionCoverage, false)
		}
		return
	}
	stopControl, controlErr := ti.store.CopyTrade().GetCopyGuardStopControl(cycle.ID, cycle.ReentryCount)
	if controlErr != nil {
		return
	}
	if liquidationOnly(cycleConfig) {
		ti.refreshLiquidationOnly(dec, cycle, matchedPos, stopControl.ManualPrice)
		return
	}
	if cycleConfig.RiskLiquidationGuardEnabled && (invalidPositive(liquidationPrice) || invalidPositive(positionMarkPrice) || (expectedSide == "long" && liquidationPrice > positionMarkPrice) || (expectedSide == "short" && liquidationPrice < positionMarkPrice)) {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "LIQUIDATION_SAFETY_UNVERIFIED", fmt.Errorf("fresh liquidation and mark prices unavailable"), cycle.ProtectionCoverage, false)
		return
	}
	protectionMode, positionMarginPct := copyGuardProtectionSettings(cycle, cycleConfig)
	fixedPositionMargin := protectionMode == store.RiskProtectionModePositionMarginPct
	if fixedPositionMargin && (cycle.ReentryCount != 0 || isAIReentryDecision(dec)) {
		err := fmt.Errorf("position_margin_pct lifecycle forbids reentry attempt %d", cycle.ReentryCount)
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "POSITION_MARGIN_REENTRY_BLOCKED", Metadata: map[string]interface{}{"attempt_no": cycle.ReentryCount, "reason": err.Error()}})
		ti.transitionExecutionIntent(dec, store.ExecutionIntentFailed, "POSITION_MARGIN_REENTRY_BLOCKED", err.Error())
		return
	}

	followerEquity := ti.getEquityFunc()()
	if followerEquity <= 0 && !fixedPositionMargin {
		if cycleConfig.RiskLiquidationGuardEnabled {
			ti.refreshLiquidationOnly(dec, cycle, matchedPos, stopControl.ManualPrice)
			return
		}
		logger.Warnf("⚠️ [%s] 重挂 SL：跟随者权益为零", ti.traderID)
		ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionUnknown, "PROTECTION_VERIFY_UNKNOWN", fmt.Errorf("account equity unavailable"), 0)
		return
	}

	side := SideLong
	if expectedSide == "short" {
		side = SideShort
	}
	effectiveStopPct := store.DefaultCopyGuardMaxPositionLossPct
	stopPctSource := "account_default_fallback"
	if fixedPositionMargin {
		effectiveStopPct = 0
		stopPctSource = "not_applicable_position_margin_pct"
	} else if policy, policyErr := ti.store.CopyTrade().EffectiveCopyGuardStopPolicy(ti.traderID, cycleConfig.RiskStopMaxAccountLossPct); policyErr == nil {
		effectiveStopPct = policy.MaxPositionLossPct
		stopPctSource = policy.Source
	} else {
		// Absence of an account override is already represented by a successful
		// default policy result. A returned error is infrastructure failure and
		// must never widen a configured tight stop to the 10% default.
		cause := fmt.Errorf("load effective account protection policy: %w", policyErr)
		logger.Errorf("❌ [%s] 账户止损策略读取失败，禁止放宽保护: %v", ti.traderID, cause)
		ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionDegraded, "PROTECTION_POLICY_UNAVAILABLE", cause, 0)
		return
	}

	slInput := &StopLossCalcInput{
		Symbol:                dec.Symbol,
		Side:                  side,
		EntryPrice:            entryPrice,
		Leverage:              leverage,
		PositionValue:         entryPrice * quantity,
		FollowerEquity:        followerEquity,
		LiquidationPrice:      liquidationPrice,
		MaxAccountLossPct:     effectiveStopPct,
		StructureInvalidation: 0,
	}
	if !fixedPositionMargin {
		slInput.StructureInvalidation = structuralInvalidationPrice(dec.Symbol, side, entryPrice)
	}
	// Protective order precision belongs to the execution contract, not the
	// source venue. AutoTrader exposes the underlying Binance/OKX resolver, so
	// BTCUSDC and BTCUSD1 retain their exact settlement asset and tick/step.
	if resolver, ok := ti.executor.(trader.ExecutionInstrumentResolver); ok {
		inst, resolveErr := resolver.ResolveExecutionInstrument(dec.Symbol)
		if resolveErr != nil || inst == nil || inst.PriceTickSize <= 0 || inst.BaseQuantityStep <= 0 {
			if resolveErr == nil {
				resolveErr = fmt.Errorf("execution instrument precision is incomplete")
			}
			ti.handleUnprotectableForDecision(dec, expectedSide, quantity, entryPrice, fmt.Errorf("resolve protective execution contract: %w", resolveErr))
			return
		}
		slInput.PriceTickSize = inst.PriceTickSize
		slInput.BaseQuantityStep = inst.BaseQuantityStep
	}
	if !fixedPositionMargin {
		ti.syncPositionMarginStopShadow(dec, cycle, side, entryPrice, quantity, leverage, slInput.PriceTickSize, slInput.BaseQuantityStep, positionMarkPrice)
	}

	var slResult *StopLossCalcResult
	var fixedAnchor *store.CopyGuardStopAnchor
	var fixedAnchorPlan *PositionMarginStopAnchorPlan
	var fixedMarkObservation trader.MarkPriceObservation
	var fixedEvaluation *PositionMarginStopEvaluation
	fixedExistingQuantity := float64(0)
	if fixedPositionMargin {
		if slInput.PriceTickSize <= 0 || slInput.BaseQuantityStep <= 0 {
			cause := fmt.Errorf("position_margin_pct requires exact execution tick and quantity precision")
			ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionUnknown, "PROTECTION_PRECISION_UNAVAILABLE", cause, 0)
			return
		}
		fixedAnchor, err = ti.store.CopyTrade().GetCopyGuardStopAnchor(cycle.ID, cycle.ReentryCount)
		created := false
		if errors.Is(err, sql.ErrNoRows) {
			evidence, evidenceErr := ti.store.CopyTrade().GetCopyGuardInitialFillEvidence(cycle.ID)
			if evidenceErr == nil && evidence.Leverage <= 0 && dec.ExecutionIntentID == cycle.InitialIntentID {
				mapping, mappingErr := ti.store.CopyTrade().GetMapping(ti.traderID, cycle.LeaderPosID)
				if mappingErr == nil && positionMarginAnchorInitializationAllowed(dec, mapping, cycle.ReentryCount) {
					evidenceErr = ti.store.CopyTrade().CompleteInitialFillLeverage(cycle.ID, cycle.InitialIntentID, float64(leverage))
					if evidenceErr == nil {
						evidence, evidenceErr = ti.store.CopyTrade().GetCopyGuardInitialFillEvidence(cycle.ID)
					}
				}
			}
			if evidenceErr != nil || evidence.IntentID != cycle.InitialIntentID || evidence.Leverage <= 0 {
				ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionUnknown, "POSITION_MARGIN_ANCHOR_MISSING", fmt.Errorf("verified immutable initial fill evidence unavailable: %v", evidenceErr), 0)
				return
			}
			anchorPlan, planErr := BuildPositionMarginStopAnchor(side, evidence.EntryPrice, evidence.Quantity, evidence.Leverage, positionMarginPct, slInput.PriceTickSize)
			if planErr != nil {
				ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionDegraded, "POSITION_MARGIN_ANCHOR_INVALID", planErr, 0)
				return
			}
			fixedAnchorPlan = anchorPlan
			fixedAnchor, created, err = ti.store.CopyTrade().InitializeCopyGuardStopAnchor(cycle.ID, cycle.ReentryCount, store.CopyGuardStopAnchor{
				EntryPrice: anchorPlan.EntryPrice, Leverage: anchorPlan.Leverage,
				InitialMargin: anchorPlan.InitialMargin, Price: anchorPlan.StopPrice,
				ConfiguredMarginLossPct: anchorPlan.ConfiguredMarginLossPct,
				Source:                  store.CopyGuardAnchorSourceInitialFill,
				SourceIntentID:          evidence.IntentID,
			})
		}
		if err != nil {
			ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionUnknown, "POSITION_MARGIN_ANCHOR_PERSIST_FAILED", err, 0)
			return
		}
		if created {
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
				CycleID: cycle.ID, TraderID: ti.traderID, Type: "POSITION_MARGIN_STOP_ANCHOR_FROZEN",
				Price: fixedAnchor.Price, Quantity: quantity, Notional: entryPrice * quantity,
				Metadata: map[string]interface{}{
					"attempt_no": cycle.ReentryCount, "stop_anchor_entry_price": fixedAnchor.EntryPrice,
					"stop_anchor_leverage": fixedAnchor.Leverage, "stop_anchor_initial_margin": fixedAnchor.InitialMargin,
					"stop_anchor_price": fixedAnchor.Price, "configured_margin_loss_pct": fixedAnchor.ConfiguredMarginLossPct,
					"configured_risk_usd":            fixedAnchorPlan.ConfiguredRiskUSD,
					"raw_formula_stop_price":         fixedAnchorPlan.RawStopPrice,
					"aligned_price_risk_usd":         fixedAnchorPlan.AlignedPriceRiskUSD,
					"equivalent_price_move_pct":      fixedAnchorPlan.EquivalentPriceMovePct,
					"fees_funding_slippage_excluded": true,
				},
			})
		}
		existingStop := float64(0)
		if stored, storedErr := ti.store.CopyTrade().GetCopyGuardProtectiveOrder(cycle.ID); storedErr == nil {
			existingStop = stored.TriggerPrice
			fixedExistingQuantity = stored.Quantity
		}
		if durableStop, durableErr := ti.store.CopyTrade().GetCopyGuardAttemptFinalStop(cycle.ID, cycle.ReentryCount); durableErr == nil {
			keepDurable := existingStop <= 0 ||
				(side == SideLong && durableStop > existingStop) ||
				(side == SideShort && durableStop < existingStop)
			if keepDurable {
				existingStop = durableStop
			}
		}
		anchorPrice := fixedAnchor.Price
		if stopControl.ManualPrice > 0 {
			anchorPrice = stopControl.ManualPrice
			existingStop, _ = ti.store.CopyTrade().GetCopyGuardAttemptFinalStop(cycle.ID, cycle.ReentryCount)
		}
		markObservation := ti.fixedStopMarkObservation(dec.Symbol, positionMarkPrice)
		fixedMarkObservation = markObservation
		markPrice := markObservation.Price
		fixedEvaluationInput := PositionMarginStopEvaluationInput{
			Side: side, CurrentEntryPrice: entryPrice, CurrentQuantity: quantity,
			CurrentLeverage: float64(leverage), AnchorStopPrice: anchorPrice,
			ExistingStopPrice: existingStop, MarkPrice: markPrice,
			LiquidationPrice: liquidationPrice, PriceTickSize: slInput.PriceTickSize,
			BaseQuantityStep: slInput.BaseQuantityStep, ATRValue: cycle.ATRAtEntry,
			LiquidationBufferATR: copyGuardLiquidationBufferATR(cycle, cycleConfig),
			FollowerEquity:       followerEquity,
		}
		fixedEvaluation, err = EvaluatePositionMarginStop(fixedEvaluationInput)
		if err != nil {
			ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionDegraded, "POSITION_MARGIN_STOP_PLAN_FAILED", err, 0)
			return
		}
		// Persist the mutable position audit and the current effective stop before
		// any exchange action. In particular, an already-crossed first stop may
		// market-exit without ever entering upsertV4Protection; recovery must still
		// know the exact tightened trigger after a process restart. The store update
		// is an atomic MAX (long) / MIN (short), so another process or an overlapping
		// recovery can never replace a tighter stop with this caller's stale plan.
		if updateErr := ti.store.CopyTrade().UpdateCopyGuardFollowerPosition(cycle.ID, "", entryPrice, entryPrice*quantity); updateErr != nil {
			ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionUnknown, "POSITION_MARGIN_STOP_AUDIT_FAILED", fmt.Errorf("persist current follower position: %w", updateErr), 0)
			return
		}
		if updateErr := ti.store.CopyTrade().UpdateCopyGuardAttemptPosition(cycle.ID, cycle.ReentryCount, entryPrice, entryPrice*quantity, quantity, cycle.ATRAtEntry); updateErr != nil {
			ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionUnknown, "POSITION_MARGIN_STOP_AUDIT_FAILED", fmt.Errorf("persist current stop attempt position: %w", updateErr), 0)
			return
		}
		durableStop, auditErr := ti.store.CopyTrade().TightenCopyGuardPositionMarginStopAuditWithMark(
			cycle.ID, cycle.ReentryCount, expectedSide, float64(leverage),
			fixedEvaluation.CurrentMargin, entryPrice, markPrice, fixedEvaluation.StopPrice,
			fixedEvaluation.GovernedBy, markObservation.ObservedAt,
		)
		if auditErr != nil {
			ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionUnknown, "POSITION_MARGIN_STOP_AUDIT_FAILED", auditErr, 0)
			return
		}
		// Re-evaluate all display/trigger facts from the durable winner. This is
		// normally identical to the candidate, but is essential when a concurrent
		// process has already persisted a safer liquidation clamp.
		fixedEvaluationInput.ExistingStopPrice = durableStop
		fixedEvaluation, err = EvaluatePositionMarginStop(fixedEvaluationInput)
		if err != nil {
			ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionDegraded, "POSITION_MARGIN_STOP_PLAN_FAILED", err, 0)
			return
		}
		slResult = &StopLossCalcResult{
			SLPrice: fixedEvaluation.StopPrice, ATRValue: cycle.ATRAtEntry,
			GovernedBy: fixedEvaluation.GovernedBy, TickSize: slInput.PriceTickSize,
			QuantityStep: slInput.BaseQuantityStep, ExpectedLossUSD: fixedEvaluation.CurrentRiskUSD,
			ExpectedLossPct:       fixedEvaluation.CurrentAccountLossPct,
			ExpectedMarginLossPct: fixedEvaluation.CurrentEffectiveMarginLossPct,
			DistanceATRRatio:      fixedEvaluation.DistanceATRRatio, Clamped: fixedEvaluation.Clamped,
			LiquidationPriceIgnored: fixedEvaluation.LiquidationPriceIgnored,
		}
		if quantity > 0 {
			slResult.SLDistance = fixedEvaluation.CurrentRiskUSD / quantity
		}
		if fixedEvaluation.AlreadyCrossed {
			ti.handlePositionMarginStopCrossed(dec, cycle, expectedSide, quantity, markPrice, fixedEvaluation)
			return
		}
	} else if stopControl.ManualPrice > 0 {
		existingStop, _ := ti.store.CopyTrade().GetCopyGuardAttemptFinalStop(cycle.ID, cycle.ReentryCount)
		manualPlan, planErr := EvaluatePositionMarginStop(PositionMarginStopEvaluationInput{
			Side: side, CurrentEntryPrice: entryPrice, CurrentQuantity: quantity, CurrentLeverage: float64(leverage),
			AnchorStopPrice: stopControl.ManualPrice, ExistingStopPrice: existingStop, LiquidationPrice: liquidationPrice, MarkPrice: positionMarkPrice,
			PriceTickSize: slInput.PriceTickSize, BaseQuantityStep: slInput.BaseQuantityStep, ATRValue: cycle.ATRAtEntry,
			LiquidationBufferATR: copyGuardLiquidationBufferATR(cycle, cycleConfig), FollowerEquity: followerEquity,
		})
		if planErr != nil {
			ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionUnknown, "MANUAL_STOP_PLAN_FAILED", planErr, 0)
			return
		}
		slResult = &StopLossCalcResult{SLPrice: manualPlan.StopPrice, SLDistance: math.Abs(entryPrice - manualPlan.StopPrice),
			ATRValue: cycle.ATRAtEntry, GovernedBy: "manual_exchange", TickSize: slInput.PriceTickSize, QuantityStep: slInput.BaseQuantityStep,
			Clamped: manualPlan.Clamped, ExpectedLossUSD: manualPlan.CurrentRiskUSD, ExpectedLossPct: manualPlan.CurrentAccountLossPct, ExpectedMarginLossPct: manualPlan.CurrentEffectiveMarginLossPct}
	} else if isAIReentryDecision(dec) {
		if dec.StopLoss <= 0 {
			ti.handleUnprotectableForDecision(dec, expectedSide, quantity, entryPrice, fmt.Errorf("AI absolute stop is missing"))
			return
		}
		cycle, cycleErr := ti.protectionCycleForDecision(dec)
		if cycleErr != nil {
			ti.handleUnprotectableForDecision(dec, expectedSide, quantity, entryPrice, fmt.Errorf("AI protection cycle unavailable: %w", cycleErr))
			return
		}
		atr := cycle.ATRAtStop
		if candidate, candidateErr := ti.store.ReentryAI().GetReentryCandidateByCycle(cycle.ID); candidateErr == nil && candidate.ATR > 0 {
			atr = candidate.ATR
		}
		if atr <= 0 {
			atr, _ = market.GetOKXATRWithMaxAge(dec.Symbol, cycleConfig.RiskATRTimeframe, cycleConfig.RiskATRPeriod, riskATRCacheMaxAge(cycleConfig))
			if atr <= 0 {
				atr = entryPrice * cycleConfig.RiskATRFallbackPct
			}
		}
		usage, usageErr := ti.store.ReentryAI().GetCopyGuardRiskUsageExcludingAttempt(ti.traderID, cycle.ID, cycle.ReentryCount)
		availableRisk, capacityErr := AvailableCopyGuardRiskUSD(cycleConfig, followerEquity, usage)
		currentPrice := entryPrice
		if mgr, ok := ti.executor.(StopLossManager); ok {
			if current, currentErr := mgr.GetMarketPrice(dec.Symbol); currentErr == nil && current > 0 {
				currentPrice = current
			}
		}
		if usageErr != nil || capacityErr != nil {
			if usageErr != nil {
				capacityErr = usageErr
			}
			ti.handleUnprotectableForDecision(dec, expectedSide, quantity, entryPrice, fmt.Errorf("AI risk capacity unavailable: %w", capacityErr))
			return
		}
		aiPlan, planErr := BuildAIProtectionPlanFromStop(cycleConfig, AIProtectionPlanInput{
			Side: side, EntryPrice: entryPrice, CurrentPrice: currentPrice, AIStopPrice: dec.StopLoss,
			ATR: atr, Equity: followerEquity, AvailableRiskUSD: availableRisk,
			PlannedNotional: slInput.PositionValue, PriceTickSize: slInput.PriceTickSize,
			LiquidationPrice: liquidationPrice, Leverage: leverage,
		})
		if planErr != nil {
			ti.handleUnprotectableForDecision(dec, expectedSide, quantity, entryPrice, fmt.Errorf("AI stop post-fill validation failed: %w", planErr))
			return
		}
		slResult = &StopLossCalcResult{
			SLPrice: aiPlan.StopPrice, SLDistance: aiPlan.StopDistance, ATRDistance: aiPlan.StopDistance,
			ATRValue: aiPlan.ATR, GovernedBy: aiPlan.GovernedBy, TickSize: slInput.PriceTickSize,
			QuantityStep: slInput.BaseQuantityStep, ExpectedLossUSD: aiPlan.ExpectedLossUSD,
			ExpectedLossPct: aiPlan.ExpectedLossPct, ExpectedMarginLossPct: aiPlan.ExpectedMarginLossPct,
			DistanceATRRatio:  aiPlan.StopDistance / aiPlan.ATR,
			MarginCapExceeded: aiPlan.MarginCapExceeded,
		}
	} else {
		if cycleConfig.RiskLiquidationGuardEnabled {
			// Independent guard composes the fixed safety boundary below. ATR
			// remains the strategy input, not a second liquidation clamp.
			strategyInput := *slInput
			strategyInput.LiquidationPrice = 0
			slResult, err = calcStopLossPrice(cycleConfig, &strategyInput)
		} else {
			slResult, err = calcStopLossPrice(cycleConfig, slInput)
		}
	}
	if cycleConfig.RiskLiquidationGuardEnabled && !fixedPositionMargin {
		if err != nil || slResult == nil || slResult.SLPrice <= 0 {
			ti.refreshLiquidationOnly(dec, cycle, matchedPos, stopControl.ManualPrice)
			return
		}
		existing, _ := ti.store.CopyTrade().GetCopyGuardAttemptFinalStop(cycle.ID, cycle.ReentryCount)
		evaluation, safetyErr := EvaluatePositionMarginStop(PositionMarginStopEvaluationInput{
			Side: side, CurrentEntryPrice: entryPrice, CurrentQuantity: quantity, CurrentLeverage: float64(leverage),
			AnchorStopPrice: slResult.SLPrice, ExistingStopPrice: existing, LiquidationPrice: liquidationPrice, MarkPrice: positionMarkPrice,
			PriceTickSize: slInput.PriceTickSize, BaseQuantityStep: slInput.BaseQuantityStep, FollowerEquity: followerEquity,
		})
		if safetyErr != nil {
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "LIQUIDATION_SAFETY_UNVERIFIED", safetyErr, cycle.ProtectionCoverage, false)
			return
		}
		slResult.SLPrice, slResult.SLDistance = evaluation.StopPrice, math.Abs(entryPrice-evaluation.StopPrice)
		slResult.Clamped = slResult.Clamped || evaluation.Clamped
		if evaluation.Clamped {
			slResult.GovernedBy = "liquidation_guard"
		}
		if evaluation.AlreadyCrossed {
			if auditErr := ti.store.CopyTrade().UpdateCopyGuardAttemptRiskAudit(cycle.ID, cycle.ReentryCount, float64(leverage), evaluation.CurrentMargin, 0, 0, "", 0, evaluation.StopPrice, evaluation.CurrentEffectiveMarginLossPct, slResult.GovernedBy); auditErr != nil {
				return
			}
			ti.handlePositionMarginStopCrossed(dec, cycle, expectedSide, quantity, positionMarkPrice, evaluation)
			return
		}
	}
	if err != nil {
		logger.Warnf("⚠️ [%s] 重挂 SL：算法失败: %v | %s", ti.traderID, err, dec.Symbol)
		if usesV4CopyGuardRisk(cycleConfig) {
			ti.handleUnprotectableForDecision(dec, expectedSide, quantity, entryPrice, err)
			return
		}
		ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionDegraded, "PROTECTION_DEGRADED", err, 0)
		return
	}
	// Adds and reductions may change the weighted entry and quantity, but an
	// existing verified stop may never be widened. Keep the tighter trigger and
	// only synchronize its covered quantity.
	if cycle != nil {
		if !fixedPositionMargin && stopControl.ManualPrice <= 0 {
			if stored, storedErr := ti.store.CopyTrade().GetCopyGuardProtectiveOrder(cycle.ID); storedErr == nil && stored.Status == "live" && stored.TriggerPrice > 0 {
				keepExisting := (side == SideLong && stored.TriggerPrice > slResult.SLPrice) ||
					(side == SideShort && stored.TriggerPrice < slResult.SLPrice)
				if keepExisting {
					slResult.SLPrice = stored.TriggerPrice
					slResult.SLDistance = math.Abs(entryPrice - stored.TriggerPrice)
					slResult.GovernedBy = "existing_tighter"
					friction := (cycleConfig.RiskSlippageBufferBPS + cycleConfig.RiskRoundTripFeeBPS) / 10000
					slResult.ExpectedLossUSD = slInput.PositionValue * (slResult.SLDistance/entryPrice + math.Max(friction, 0))
					slResult.ExpectedLossPct = slResult.ExpectedLossUSD / followerEquity
					slResult.AccountRiskThresholdExceeded = effectiveStopPct > 0 && slResult.ExpectedLossPct > effectiveStopPct+1e-9
					if slResult.ATRValue > 0 {
						slResult.DistanceATRRatio = slResult.SLDistance / slResult.ATRValue
					}
				}
			}
		}
		// Throttled: the retry chain replans on every poll, so an unstable cycle
		// used to write one PROTECTION_PLAN row every 3 seconds.
		planSignature := fmt.Sprintf("%s|%d|%d", slResult.GovernedBy, protectionSignatureBucket(quantity), protectionSignatureBucket(slResult.SLPrice))
		if ti.shouldRecordProtectionEvent(cycle.ID, "PROTECTION_PLAN", planSignature) {
			metadata := map[string]interface{}{
				"protection_mode": protectionMode, "governed_by": slResult.GovernedBy,
				"max_account_loss_pct": effectiveStopPct, "max_account_loss_source": stopPctSource,
				"structure_invalidation": slInput.StructureInvalidation,
				"expected_loss_usd":      slResult.ExpectedLossUSD, "expected_loss_pct": slResult.ExpectedLossPct,
				"expected_margin_loss_pct": slResult.ExpectedMarginLossPct,
				"margin_cap_exceeded":      slResult.MarginCapExceeded,
				"distance_atr_ratio":       slResult.DistanceATRRatio,
				"min_stop_atr_ratio":       cycleConfig.RiskMinStopATRRatio,
			}
			if fixedPositionMargin && fixedAnchor != nil && fixedEvaluation != nil {
				metadata["configured_margin_loss_pct"] = fixedAnchor.ConfiguredMarginLossPct
				metadata["stop_anchor_entry_price"] = fixedAnchor.EntryPrice
				metadata["stop_anchor_leverage"] = fixedAnchor.Leverage
				metadata["stop_anchor_initial_margin"] = fixedAnchor.InitialMargin
				metadata["stop_anchor_price"] = fixedAnchor.Price
				metadata["current_entry_price"] = entryPrice
				metadata["current_quantity"] = quantity
				metadata["current_leverage"] = leverage
				metadata["current_margin"] = fixedEvaluation.CurrentMargin
				metadata["current_risk_usd"] = fixedEvaluation.CurrentRiskUSD
				metadata["current_effective_margin_loss_pct"] = fixedEvaluation.CurrentEffectiveMarginLossPct
				metadata["equivalent_price_move_pct"] = fixedEvaluation.EquivalentPriceMovePct
				metadata["requested_stop_price"] = fixedEvaluation.StopPrice
				metadata["mark_source"] = fixedMarkObservation.Source
				metadata["mark_observed_at"] = fixedMarkObservation.ObservedAt
				metadata["liquidation_safety_tightened"] = fixedEvaluation.Clamped
				metadata["fees_funding_slippage_excluded"] = true
			}
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
				CycleID: cycle.ID, TraderID: ti.traderID, Type: "PROTECTION_PLAN",
				Price: slResult.SLPrice, Quantity: quantity, Notional: slInput.PositionValue,
				Metadata: metadata,
			})
		}
		if fixedPositionMargin && fixedEvaluation != nil {
			quantityChange := "unchanged"
			switch {
			case fixedExistingQuantity <= 0:
				quantityChange = "initial"
			case quantity > fixedExistingQuantity+math.Max(slInput.BaseQuantityStep/2, 1e-12):
				quantityChange = "expanded"
			case quantity < fixedExistingQuantity-math.Max(slInput.BaseQuantityStep/2, 1e-12):
				quantityChange = "reduced"
			}
			if quantityChange != "unchanged" {
				key := fmt.Sprintf("%s|%d|%d", quantityChange, protectionSignatureBucket(fixedExistingQuantity), protectionSignatureBucket(quantity))
				if ti.shouldRecordProtectionEvent(cycle.ID, "POSITION_MARGIN_PROTECTION_QUANTITY_SYNCED", key) {
					_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "POSITION_MARGIN_PROTECTION_QUANTITY_SYNCED", Price: fixedEvaluation.StopPrice, Quantity: quantity, Metadata: map[string]interface{}{"change": quantityChange, "previous_quantity": fixedExistingQuantity, "current_quantity": quantity, "fixed_stop_price": fixedAnchor.Price, "requested_stop_price": fixedEvaluation.StopPrice}})
				}
			}
			if fixedEvaluation.Clamped {
				key := fmt.Sprintf("%d", protectionSignatureBucket(fixedEvaluation.StopPrice))
				if ti.shouldRecordProtectionEvent(cycle.ID, "POSITION_MARGIN_LIQUIDATION_TIGHTENED", key) {
					_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "POSITION_MARGIN_LIQUIDATION_TIGHTENED", Price: fixedEvaluation.StopPrice, Quantity: quantity, Metadata: map[string]interface{}{"anchor_stop_price": fixedAnchor.Price, "requested_stop_price": fixedEvaluation.StopPrice, "liquidation_price": liquidationPrice, "one_way_tightening": true}})
				}
			}
		}
		// Announce the threshold breach on state transitions only; passing
		// exceeded=false also rearms the notice for a later re-crossing.
		if alertStopRisk, tier := ti.shouldAlertStopRiskThreshold(cycle.ID, cycle.ReentryCount, slResult.AccountRiskThresholdExceeded, slResult.ExpectedLossPct, effectiveStopPct); !fixedPositionMargin && alertStopRisk {
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
				CycleID: cycle.ID, TraderID: ti.traderID, Type: "STOP_RISK_THRESHOLD_EXCEEDED",
				Price: slResult.SLPrice, Quantity: quantity, Notional: slInput.PositionValue,
				Metadata: map[string]interface{}{
					"expected_loss_usd":     slResult.ExpectedLossUSD,
					"expected_loss_pct":     slResult.ExpectedLossPct,
					"warning_threshold_pct": effectiveStopPct,
					"distance_atr_ratio":    slResult.DistanceATRRatio,
					"risk_stop_priority":    cycleConfig.RiskStopPriority,
					"attempt_no":            cycle.ReentryCount,
					"overshoot_tier":        tier,
				},
			})
			if store.ShouldSendCopyGuardEmail(cycleConfig.RiskNotificationLevel, "STOP_RISK_THRESHOLD_EXCEEDED") {
				traderName := ti.traderDisplayName()
				// Keyed on the overshoot tier rather than the raw percentages: those
				// drift with every price tick, which defeated the notifier's dedupe and
				// turned one standing condition into a continuous mail stream. The hour
				// bucket lets the periodic reminder through (notifier dedupe is
				// once-per-process) while still collapsing the poll cadence.
				rateKey := fmt.Sprintf("stop_risk_threshold|%s|%d|%d|%d", ti.traderID, cycle.ID, cycle.ReentryCount, tier)
				dedupKey := fmt.Sprintf("%s|%d", rateKey, time.Now().Unix()/int64(stopRiskAlertReminder.Seconds()))
				notifier.Notify(notifier.Alert{
					Category: "copy_guard", TraderID: ti.traderID, TraderName: traderName,
					Title: fmt.Sprintf("%s | %s 预计止损损失超过预警线", traderName, dec.Symbol),
					Body: fmt.Sprintf("合约: %s\n方向: %s\n预计损失: %.2f USDT（账户 %.2f%%）\n预警线: %.2f%%\n止损距离: %.2f×ATR\n策略: %s；普通跟单目标和 ATR/结构止损未被缩量。\n说明: 此提示不改变止损距离；同一超限状态只在首次越线、超限程度显著加深或每 %.0f 小时提醒一次。",
						dec.Symbol, expectedSide, slResult.ExpectedLossUSD, slResult.ExpectedLossPct*100,
						effectiveStopPct*100, slResult.DistanceATRRatio, cycleConfig.RiskStopPriority,
						stopRiskAlertReminder.Hours()),
					RateKey: rateKey, DedupKey: dedupKey,
				})
			}
		}
	}
	// 可保护性状态机：算不出可挂的止损价（clamp 后仍不可行 / 开仓即触发）
	// → 不再无限重试，按普通跟单 warn/close 配置处置；AI 重入强制离场。
	if slResult.SLPrice <= 0 {
		cause := fmt.Errorf("no valid protective trigger price")
		switch {
		case slResult.UnprotectableStructural:
			cause = fmt.Errorf("%w: distance %.4f ATR below the %.2f ATR floor (leverage=%d liq=%.4f)",
				errUnprotectableStructuralNoise, slResult.DistanceATRRatio, cycleConfig.RiskMinStopATRRatio, leverage, liquidationPrice)
		case slResult.Unprotectable:
			cause = fmt.Errorf("%w even after clamp (liq=%.4f)", errUnprotectableLiquidationBuffer, liquidationPrice)
		case slResult.OpenImmediateHit:
			cause = fmt.Errorf("stop distance below 0.1%% of entry (entry=%.4f)", entryPrice)
		}
		if slResult.Unprotectable || slResult.OpenImmediateHit {
			ti.handleUnprotectableForDecision(dec, expectedSide, quantity, entryPrice, cause)
			return
		}
		ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionDegraded, "PROTECTION_DEGRADED", cause, 0)
		return
	}
	referenceType := cycleConfig.RiskTriggerPriceType
	if fixedPositionMargin {
		referenceType = "mark"
	}
	current, priceKind := float64(0), ""
	if fixedPositionMargin {
		current, priceKind = ti.fixedStopReferencePrice(dec.Symbol, positionMarkPrice)
	} else {
		current, priceKind = ti.stopTriggerReferencePriceForType(dec.Symbol, positionMarkPrice, referenceType)
	}
	if current > 0 {
		crossed := (expectedSide == "long" && current <= slResult.SLPrice) || (expectedSide == "short" && current >= slResult.SLPrice)
		if crossed {
			if fixedPositionMargin && fixedEvaluation != nil {
				fixedEvaluation.AlreadyCrossed = true
				ti.handlePositionMarginStopCrossed(dec, cycle, expectedSide, quantity, current, fixedEvaluation)
				return
			}
			ti.handleUnprotectableForDecision(dec, expectedSide, quantity, entryPrice,
				fmt.Errorf("%w: stop %.8f vs %s price %.8f", errUnprotectableStopCrossed, slResult.SLPrice, priceKind, current))
			return
		}
	} else if fixedPositionMargin {
		// The venue-managed MARK_PRICE stop can still be armed and remains the
		// primary protection. Missing mark data only disables the local emergency
		// crossing path; last trade must never substitute for it.
		ti.recordPositionMarginMarkUnavailable(cycle, dec.Symbol, "pre_arm_crossing_check", nil)
	}
	if slResult.LiquidationPriceIgnored {
		logger.Warnf("⚠️ [%s] 强平价方向异常已忽略 | %s %s entry=%.4f liq=%.4f mode=%s", ti.traderID, dec.Symbol, expectedSide, entryPrice, liquidationPrice, protectionMode)
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "LIQ_PRICE_IGNORED", Price: entryPrice, Metadata: map[string]interface{}{"liquidation_price": liquidationPrice, "side": expectedSide, "reason": "direction implausible", "protection_mode": protectionMode}})
	}
	dec.Leverage = leverage
	ti.upsertV4ProtectionWithFollowerPosition(
		dec, expectedSide, quantity, entryPrice, slResult,
		getStringField(matchedPos, "posId", "positionId"), true,
	)
}

// enforceAIReentryProtection is the final commit barrier for AI reentry. A
// filled order is not considered successful until a freshly verified stop
// covers the whole position. If protection cannot be proven synchronously,
// the deterministic layer exits immediately; the AI decision never gets to
// leave an unprotected position running.
func (ti *TraderIntegration) enforceAIReentryProtection(dec *decision.Decision) {
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if err != nil {
		return
	}
	candidate, candidateErr := ti.store.ReentryAI().GetReentryCandidateByCycle(cycle.ID)
	protected := cycleFullyProtected(cycle)
	if protected {
		// A protected position is safe to keep, but it is not an auditable AI
		// success unless the exact ENTRY_PENDING candidate can be committed. Do
		// not manufacture candidate=0 success mail when storage is missing.
		if candidateErr != nil || candidate == nil {
			reason := "AI reentry is protected but its candidate cannot be loaded"
			if candidateErr != nil {
				reason += ": " + candidateErr.Error()
			}
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_RECOVERY_PENDING", Metadata: map[string]interface{}{"attempt_no": cycle.ReentryCount, "reason": reason, "protection_coverage": cycle.ProtectionCoverage}})
			ti.notifyProtection(cycle, "AI 重入保护成功但审计关联缺失", reason+"；仓位已有完整保护，系统不会重复入场，但需恢复候选关联。", fmt.Sprintf("reentry_candidate_missing_%d", cycle.ReentryCount))
			return
		}
		if candidate.Status == store.ReentryCandidateReentered {
			return
		}
		if candidate.Status != store.ReentryCandidateEntryPending {
			reason := fmt.Sprintf("protected AI reentry has unexpected candidate status %s", candidate.Status)
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_RECOVERY_PENDING", Metadata: map[string]interface{}{"attempt_no": cycle.ReentryCount, "candidate_id": candidate.ID, "reason": reason, "protection_coverage": cycle.ProtectionCoverage}})
			ti.notifyProtection(cycle, "AI 重入候选状态异常", reason+"；仓位已有完整保护，系统不会重复入场。", fmt.Sprintf("reentry_candidate_state_%d", cycle.ReentryCount))
			return
		}
		completed, completeErr := ti.store.ReentryAI().CompleteReentryCandidate(candidate.ID)
		if completeErr != nil {
			logger.Warnf("[CopyGuard] trader=%s cycle=%d candidate=%d event=AI_CANDIDATE_COMPLETE_FAILED reason=%v", ti.traderID, cycle.ID, candidate.ID, completeErr)
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_RECOVERY_PENDING", Metadata: map[string]interface{}{"attempt_no": cycle.ReentryCount, "candidate_id": candidate.ID, "reason": "candidate completion failed", "error": completeErr.Error(), "protection_coverage": cycle.ProtectionCoverage}})
			ti.notifyProtection(cycle, "AI 重入已保护但候选提交失败", "仓位已有完整保护；候选完成状态落库失败，保护巡检会继续幂等重试。错误: "+completeErr.Error(), fmt.Sprintf("reentry_candidate_complete_%d", cycle.ReentryCount))
			return
		}
		if !completed {
			return
		}
		generation := candidate.DecisionGeneration
		candidateID := candidate.ID
		attemptNo := cycle.ReentryCount
		if !store.ShouldSendCopyGuardEmail(ti.engine.config.RiskNotificationLevel, "REENTRY_FILLED") {
			return
		}
		key := fmt.Sprintf("REENTRY_FILLED|%s|%d|%d|%d", ti.traderID, cycle.ID, attemptNo, generation)
		traderName := ti.traderDisplayName()
		notifier.Notify(notifier.Alert{
			Category: "copy_trade", TraderID: ti.traderID, TraderName: traderName,
			Title:   fmt.Sprintf("%s | AI 重入成交且保护生效 %s %s", traderName, cycle.Symbol, cycle.Side),
			Body:    fmt.Sprintf("Trader Name: %s\nTrader ID: %s\nCycle: %d\nAttempt: %d\nCandidate: %d\nActual Notional: %.2f USDT\nStop Price: verified on exchange\nProtection Coverage: %.2f%%", traderName, ti.traderID, cycle.ID, attemptNo, candidateID, cycle.FollowerNotional, cycle.ProtectionCoverage*100),
			RateKey: key, DedupKey: key,
			Fields: map[string]string{"TraderName": traderName, "CycleID": fmt.Sprint(cycle.ID), "AttemptNo": fmt.Sprint(attemptNo), "CandidateID": fmt.Sprint(candidateID), "Generation": fmt.Sprint(generation), "ProtectionCoverage": fmt.Sprintf("%.4f", cycle.ProtectionCoverage)},
		})
		return
	}

	reason := fmt.Sprintf("AI reentry protection not verified (status=%s coverage=%.4f)", cycle.ProtectionStatus, cycle.ProtectionCoverage)
	candidateID := int64(0)
	if candidateErr == nil && candidate != nil {
		candidateID = candidate.ID
	}
	if candidateErr == nil && candidate != nil {
		_ = ti.store.ReentryAI().MarkReentryCandidateStatus(candidate.ID, store.ReentryCandidateInvalidated, reason)
	}
	_, ok := ti.executor.(EmergencyPositionCloser)
	if !ok {
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "GUARD_FORCED_EXIT_FAILED", Metadata: map[string]interface{}{"attempt_no": cycle.ReentryCount, "candidate_id": candidateID, "reason": reason, "error": "executor does not support emergency close"}})
		ti.notifyProtection(cycle, "AI 重入保护失败且无法自动退出", reason, fmt.Sprintf("ai_reentry_unprotected_%d", cycle.ReentryCount))
		return
	}
	if _, closeErr := ti.closeCopyGuardPosition(cycle); closeErr != nil {
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "GUARD_FORCED_EXIT_FAILED", Metadata: map[string]interface{}{"attempt_no": cycle.ReentryCount, "error": closeErr.Error(), "reason": reason}})
		ti.notifyProtection(cycle, "AI 重入保护失败且强制退出失败", reason+": "+closeErr.Error(), fmt.Sprintf("ai_reentry_forced_exit_failed_%d", cycle.ReentryCount))
		return
	}
	_ = ti.store.ReentryAI().ConsumeCopyGuardRisk(cycle.ID, cycle.ReentryCount)
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "FORCED_EXIT", Price: dec.EntryPrice, Notional: dec.PositionSizeUSD, Metadata: map[string]interface{}{"attempt_no": cycle.ReentryCount, "candidate_id": candidateID, "reason": reason}})
}

func (ti *TraderIntegration) enforceAIGuardedPositionProtection(dec *decision.Decision) {
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if err != nil || (cycle.Status != store.CopyGuardFollowing && cycle.Status != store.CopyGuardFollowingReentry) {
		return
	}
	if cycleFullyProtected(cycle) {
		return
	}
	ti.handleUnprotectableCycle(cycle, fmt.Errorf("new AI-guarded position is not fully protected (status=%s coverage=%.4f)", cycle.ProtectionStatus, cycle.ProtectionCoverage), true)
}

func isAIReentryDecision(dec *decision.Decision) bool {
	if dec == nil {
		return false
	}
	if dec.CopyTradeAction == "ai_reentry" {
		return true
	}
	// Compatibility with decisions persisted before CopyTradeAction existed.
	return strings.Contains(strings.ToLower(dec.Reasoning), "reentry") ||
		strings.Contains(dec.Reasoning, "二次进场")
}

func (ti *TraderIntegration) usesAIGuardedLifecycle(dec *decision.Decision) bool {
	if ti == nil || dec == nil || ti.store == nil || ti.engine == nil || ti.engine.config == nil || !isAIReentryDecision(dec) {
		return false
	}
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if err != nil {
		return false
	}
	cfg := copyGuardLifecycleConfig(cycle, ti.engine.config)
	return cfg != nil && cfg.RiskProtectionMode != store.RiskProtectionModePositionMarginPct &&
		cfg.RiskReentryEnabled && cfg.RiskReentryDecisionMode == "ai_guarded"
}

// rejectPositionMarginReentryBeforeOrder is the final runtime barrier for a
// stale queued AI/manual/legacy reentry decision. Scheduling and API checks are
// not sufficient: a decision may already be buffered when configuration or a
// process restarts. Fixed first-entry protection never permits a second entry,
// so the immutable cycle snapshot must be checked before any venue call.
func (ti *TraderIntegration) rejectPositionMarginReentryBeforeOrder(dec *decision.Decision) error {
	if ti == nil || dec == nil || !isAIReentryDecision(dec) || ti.store == nil || ti.engine == nil || ti.engine.config == nil || ti.engine.config.RiskPolicyVersion < 4 {
		return nil
	}
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if err != nil {
		return aiReentryPreflightError("CYCLE_STATE_CHANGED", "reentry lifecycle is unavailable: %v", err)
	}
	cfg := copyGuardLifecycleConfig(cycle, ti.engine.config)
	if cfg == nil {
		return aiReentryPreflightError("EXECUTION_CONTEXT_UNAVAILABLE", "reentry lifecycle policy is unavailable")
	}
	if cfg.RiskProtectionMode == store.RiskProtectionModePositionMarginPct {
		return aiReentryPreflightError("POSITION_MARGIN_REENTRY_BLOCKED", "fixed first-entry position-margin protection forbids every secondary entry")
	}
	return nil
}

func (ti *TraderIntegration) upsertV4Protection(dec *decision.Decision, side string, quantity, entryPrice float64, result *StopLossCalcResult) {
	ti.upsertV4ProtectionWithFollowerPosition(dec, side, quantity, entryPrice, result, "", false)
}

// upsertV4ProtectionWithFollowerPosition accepts the identity already proven by
// refreshStopLossAfterExecuteLocked. Direct recovery/test callers retain the
// wrapper above, which fetches identity itself. This avoids a second positions
// request per cycle during the periodic account-wide safety sweep.
func (ti *TraderIntegration) upsertV4ProtectionWithFollowerPosition(dec *decision.Decision, side string, quantity, entryPrice float64, result *StopLossCalcResult, followerPosID string, positionSnapshotKnown bool) {
	incrementRetry := dec.Reasoning != "Copy Guard protection retry"
	mgr, ok := ti.executor.(ProtectiveStopManagerV4)
	if !ok {
		ti.markProtectionIssueForDecision(dec, store.CopyGuardProtectionDegraded, "PROTECTION_CREATE_FAILED", fmt.Errorf("executor lacks ProtectiveStopManagerV4"), 0)
		return
	}
	cycle, err := ti.protectionCycleForDecision(dec)
	if err != nil {
		logger.Errorf("❌ [%s] Copy Guard lifecycle missing: %v", ti.traderID, err)
		return
	}
	if !ti.copyGuardOwnsPosition(cycle) {
		return
	}
	conflicts, conflictErr := ti.store.CopyTrade().ProtectionScopeConflicts(cycle.ID)
	if conflictErr != nil || len(conflicts) > 0 {
		if conflictErr == nil {
			conflictErr = fmt.Errorf("multiple protection anchors cover the same position: cycles %v", conflicts)
		}
		ti.recordProtectionFollowup(dec, "PROTECTION_SCOPE_CONFLICT", conflictErr)
		return
	}
	cycleConfig := copyGuardLifecycleConfig(cycle, ti.engine.config)
	if cycleConfig == nil {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_POLICY_UNAVAILABLE", fmt.Errorf("lifecycle policy unavailable"), 0, incrementRetry)
		return
	}
	triggerType := cycleConfig.RiskTriggerPriceType
	if mode, _ := copyGuardProtectionSettings(cycle, cycleConfig); mode == store.RiskProtectionModePositionMarginPct {
		triggerType = "mark"
	}
	// 回填开仓时因 API 限流缺失的权益快照（account_equity=0 会让账户级
	// 保护与周期熔断判定失效）
	if cycle.AccountEquity <= 0 {
		if equity := ti.getEquityFunc()(); equity > 0 {
			if ti.store.CopyTrade().BackfillCopyGuardAccountEquity(cycle.ID, equity) == nil {
				cycle.AccountEquity = equity
			}
		}
	}
	riskPromoted := false
	if usesV4CopyGuardRisk(cycleConfig) && isAIReentryDecision(dec) && dec.ExecutionIntentID > 0 {
		equity := cycle.AccountEquity
		if equity <= 0 {
			equity = ti.getEquityFunc()()
		}
		promoted, promoteErr := ti.store.ReentryAI().PromoteCopyGuardIntentRisk(
			ti.traderID, dec.ExecutionIntentID, cycle.ID, cycle.ReentryCount,
			result.ExpectedLossUSD, equity, cycleConfig.RiskAccountPct,
			cycleConfig.RiskCycleLossBudgetPct, cycleConfig.RiskPortfolioLossBudgetPct,
			dec.QuantityStepOverride && result.ExpectedLossUSD > equity*cycleConfig.RiskAccountPct+1e-9,
		)
		if promoteErr != nil {
			ti.handleUnprotectableForDecision(dec, side, quantity, entryPrice, fmt.Errorf("pre-submit risk promotion failed: %w", promoteErr))
			return
		}
		riskPromoted = promoted
		if promoted && result.ExpectedLossUSD > equity*cycleConfig.RiskAccountPct+1e-9 {
			dec.QuantityStepOverride = true
		}
	}
	if !positionSnapshotKnown {
		followerPosID = ""
		if positions, posErr := ti.getFreshPositions(); posErr == nil {
			for _, pos := range positions {
				if getStringField(pos, "symbol") == dec.Symbol && getStringField(pos, "side") == side && (dec.MarginMode == "" || getStringField(pos, "mgnMode", "marginMode") == dec.MarginMode) {
					followerPosID = getStringField(pos, "posId", "positionId")
					break
				}
			}
		}
	}
	_ = ti.store.CopyTrade().UpdateCopyGuardFollowerPosition(cycle.ID, followerPosID, entryPrice, entryPrice*quantity)
	_ = ti.store.CopyTrade().UpdateCopyGuardAttemptPosition(cycle.ID, cycle.ReentryCount, entryPrice, entryPrice*quantity, quantity, result.ATRValue)
	_ = ti.store.CopyTrade().UpdateCopyGuardAttemptIdentity(cycle.ID, cycle.ReentryCount, followerPosID, cycle.EntryOrderID, "")
	// 风控审计对普通跟单与 AI 重入同样必要：governed_by / actual_leverage 是
	// 事后判断止损距离由 ATR、保证金上限还是强平钳位决定的唯一依据。此前只在
	// AI 分支写入，线上 496 条 attempt 的这些列全为空，止损策略无法复盘。
	// 固定比例模式已在计算分支通过原子单向更新写入；这里不能再用普通 UPDATE
	// 覆盖，否则跨进程恢复时可能把更安全的 final_stop_price 放宽。
	if mode, _ := copyGuardProtectionSettings(cycle, cycleConfig); mode != store.RiskProtectionModePositionMarginPct {
		actualNotional := entryPrice * quantity
		initialMargin := 0.0
		if dec.Leverage > 0 {
			initialMargin = actualNotional / float64(dec.Leverage)
		}
		// AI 定量字段仅在 AI 路径有意义；普通跟单的名义即领航员名义，
		// 不存在"计划 vs 提升"的差异，留零以免制造虚假的提升记录。
		plannedNotional, executionNotional, promotionReason, aiStop := 0.0, 0.0, "", 0.0
		if isAIReentryDecision(dec) {
			plannedNotional, executionNotional = dec.AIPlannedNotional, dec.AIExecutionNotional
			if plannedNotional <= 0 {
				plannedNotional = actualNotional
			}
			if executionNotional <= 0 {
				executionNotional = actualNotional
			}
			promotionReason, aiStop = dec.AIPromotionReason, dec.StopLoss
		}
		if err := ti.store.CopyTrade().UpdateCopyGuardAttemptRiskAudit(cycle.ID, cycle.ReentryCount,
			float64(dec.Leverage), initialMargin, plannedNotional, executionNotional, promotionReason,
			aiStop, result.SLPrice, result.ExpectedMarginLossPct, result.GovernedBy); err != nil {
			logger.Warnf("⚠️ [%s] 保存尝试风控审计失败: %v", ti.traderID, err)
		}
	}
	// M9：upsert 每个 poll 周期都会经过这里；持续故障期间无去重会把事件表
	// 刷爆（同 cycle 27 PROTECTION_COVERAGE_LOW 前科）。复用统一去重：
	// 同 attempt + 同参数 60 秒内只落一条，参数变化（数量/止损价）立即记录。
	pendingKey := fmt.Sprintf("attempt=%d qty=%.8f stop=%.8f", cycle.ReentryCount, quantity, result.SLPrice)
	if ti.shouldRecordProtectionEvent(cycle.ID, "PROTECTION_PENDING", pendingKey) {
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "PROTECTION_PENDING", Price: result.SLPrice, Quantity: quantity, Metadata: map[string]interface{}{
			"attempt_no": cycle.ReentryCount, "planned_qty": quantity, "stop_price": result.SLPrice,
		}})
	}
	coverageMode := trader.ProtectiveStopCoverageExactQuantity
	if provider, ok := ti.executor.(trader.ProtectiveStopCoverageModeProvider); ok {
		if reported := provider.ProtectiveStopCoverageMode(); reported == trader.ProtectiveStopCoverageCloseAll || reported == trader.ProtectiveStopCoverageExactQuantity {
			coverageMode = reported
		}
	}
	clientID, identityErr := ti.store.CopyTrade().CopyGuardProtectionClientID(cycle.ID, cycle.ReentryCount, false)
	if identityErr != nil {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_IDENTITY_PERSIST_FAILED", identityErr, 0, false)
		return
	}
	req := trader.ProtectiveStopRequest{Symbol: dec.Symbol, PositionSide: side, MarginMode: dec.MarginMode, Quantity: quantity, TriggerPrice: result.SLPrice, TriggerType: triggerType, ClientID: clientID, CoverageMode: coverageMode}
	stored, storedErr := ti.store.CopyTrade().GetCopyGuardProtectiveOrder(cycle.ID)
	// 上一次替换尚未完成退休：新单已确认 live，仓位实际受保护。此时若再走
	// Place/Ensure，Binance（无 amend）每轮都会新建 closePosition 保护单并把
	// 旧单挤出跟踪，形成连环孤儿挂单。这里只推进退休流程；未完成则本轮返回，
	// 由巡检（pollV4ProtectiveStops）与后续重试继续收敛。
	if storedErr == nil && stored.ReplacementPending && stored.PreviousAlgoID != "" {
		if !ti.retryRetiringProtectiveStop(mgr, cycle, stored) {
			return
		}
		stored, storedErr = ti.store.CopyTrade().GetCopyGuardProtectiveOrder(cycle.ID)
	}
	var live *trader.ProtectiveStopOrder
	reuseCloseAll := false

	// Resolve the actual exchange-side state before acting so we never amend a
	// triggered order, re-place a live one (51068), or invalidate tracking on a
	// transient query failure (root cause of the cycle-10 dead loop).
	amendAlgoID, amendClientID := "", ""
	var amendExisting *trader.ProtectiveStopOrder
	if storedErr == nil && stored.AlgoID != "" && stored.Status == "live" {
		actual, resolveErr := ti.resolveProtectiveOrder(mgr, stored.AlgoID, stored.AlgoClientID, dec.Symbol)
		switch {
		case resolveErr != nil:
			// State unknown: keep the tracked order untouched and retry later.
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_VERIFY_UNKNOWN", resolveErr, protectiveOrderCoverage(stored.CoverageMode, stored.Quantity, quantity), incrementRetry)
			return
		case actual == nil:
			// OKX confirmed the order no longer exists: safe to rebuild.
			_ = ti.store.CopyTrade().UpdateCopyGuardProtectiveOrderStatus(cycle.ID, "invalid")
		case isProtectiveStopFired(actual.State):
			ti.observeTrustedProtectiveTrigger(cycle, stored, actual)
			logger.Infof("🛑 [%s] Copy Guard 保护单已触发(state=%s)，跳过重挂 | cycle=%d algoId=%s", ti.traderID, actual.State, cycle.ID, actual.AlgoID)
			return
		case strings.EqualFold(actual.State, "live"):
			if actual.CoverageMode == trader.ProtectiveStopCoverageCloseAll {
				coverageMode, req.CoverageMode = actual.CoverageMode, actual.CoverageMode
			}
			closeAllIdentityMatches := coverageMode == trader.ProtectiveStopCoverageCloseAll &&
				actual.CoverageMode == trader.ProtectiveStopCoverageCloseAll &&
				strings.EqualFold(actual.PositionSide, side) &&
				protectiveMarginScopeMatches(actual, dec.MarginMode) &&
				strings.EqualFold(actual.TriggerType, triggerType) &&
				sameProtectivePrice(actual.TriggerPrice, result.SLPrice, result.TickSize)
			if closeAllIdentityMatches {
				// Binance closePosition=true follows the whole side automatically.
				// Quantity changes only update our audit ledger; replacing this live
				// order would create a needless unprotected retirement window.
				actual.Quantity = quantity
				live, reuseCloseAll = actual, true
			} else {
				amendAlgoID, amendClientID = actual.AlgoID, actual.ClientID
				amendExisting = actual
			}
		default:
			// canceled / order_failed and similar terminal states: rebuild.
			_ = ti.store.CopyTrade().UpdateCopyGuardProtectiveOrderStatus(cycle.ID, strings.ToLower(actual.State))
		}
	}

	previousPrice := float64(0)
	if storedErr == nil {
		previousPrice = stored.TriggerPrice
	}
	if amendExisting != nil {
		previousPrice = amendExisting.TriggerPrice
	}
	if err := ti.store.CopyTrade().PrepareCopyGuardStopRequest(cycle.ID, cycle.ReentryCount, req.TriggerPrice, previousPrice); err != nil {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_REQUEST_PERSIST_FAILED", err, 0, false)
		return
	}
	if !ti.copyGuardOwnsPosition(cycle) {
		return
	}
	if reuseCloseAll {
		// Exchange mutation intentionally skipped; common verification below
		// still proves the order remains live and persists the new audit quantity.
	} else if amendAlgoID != "" {
		if ensurer, supportsEnsure := ti.executor.(trader.ProtectiveStopEnsurer); supportsEnsure {
			ensured, ensureErr := ensurer.EnsureProtectiveStop(amendExisting, req)
			err = ensureErr
			if ensured != nil {
				live = ensured.Current
				if live != nil && ensured.ReplacementPending && ensured.Retiring != nil {
					pending := &store.CopyGuardProtectiveOrder{
						CycleID: cycle.ID, TraderID: ti.traderID, AlgoID: live.AlgoID, AlgoClientID: live.ClientID,
						Symbol: dec.Symbol, Side: side, MarginMode: dec.MarginMode, Quantity: live.Quantity,
						QuantityStep: result.QuantityStep, CoverageMode: coverageMode, TriggerPrice: live.TriggerPrice, TriggerType: triggerType,
						Status: "live", PreviousAlgoID: ensured.Retiring.AlgoID, PreviousAlgoClientID: ensured.Retiring.ClientID, ReplacementPending: true,
					}
					persistErr := ti.store.CopyTrade().UpsertCopyGuardProtectiveOrder(pending)
					if persistErr != nil {
						if err != nil {
							err = fmt.Errorf("%v; persist replacement state: %w", err, persistErr)
						} else {
							err = fmt.Errorf("persist replacement state: %w", persistErr)
						}
					} else if !ti.retryRetiringProtectiveStop(mgr, cycle, pending) {
						// Both ids are durable. Keep the replacement pending and let
						// the poller finish retirement without creating another order.
						return
					}
				}
			}
		} else {
			err = mgr.AmendProtectiveStop(amendAlgoID, req)
			if err == nil {
				live = &trader.ProtectiveStopOrder{AlgoID: amendAlgoID, ClientID: amendClientID, State: "live"}
			}
		}
	} else {
		live, err = mgr.PlaceProtectiveStop(req)
		if err != nil && trader.IsOKXAlgoAlreadyExists(err) {
			// 51068: an algo with the same client id already exists on OKX.
			// Adopt it instead of looping on failed placements.
			adopted, adoptErr := ti.adoptProtectiveOrderByClientID(mgr, cycle, req, result.TickSize, result.QuantityStep)
			switch {
			case adoptErr != nil:
				err = fmt.Errorf("%v; adoption by client id failed: %v", err, adoptErr)
			case adopted == nil:
				// The conflicting order is terminal (canceled/failed) but OKX
				// still reserves its client id: place with a fresh unique id.
				req.ClientID, err = ti.store.CopyTrade().CopyGuardProtectionClientID(cycle.ID, cycle.ReentryCount, true)
				if err != nil {
					ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_IDENTITY_PERSIST_FAILED", err, 0, false)
					return
				}
				live, err = mgr.PlaceProtectiveStop(req)
			case isProtectiveStopFired(adopted.State):
				// The adopted order already fired; poll will record the stop.
				logger.Infof("🛑 [%s] Copy Guard 接管的保护单已触发(state=%s) | cycle=%d algoId=%s", ti.traderID, adopted.State, cycle.ID, adopted.AlgoID)
				return
			default:
				live, err = adopted, nil
			}
		}
	}
	if err != nil {
		coverage := 0.0
		if storedErr == nil {
			coverage = protectiveOrderCoverage(stored.CoverageMode, stored.Quantity, quantity)
		}
		// A venue that rejects the trigger as already-crossed will reject it
		// identically on every retry, so the generic backoff would spend its
		// whole budget re-submitting a doomed order while the position runs
		// naked. Go straight to the disposition, which re-derives the stop from
		// a fresh price on the next recheck.
		if trader.IsProtectiveStopAlreadyTriggerable(err) {
			if mode, _ := copyGuardProtectionSettings(cycle, cycleConfig); mode == store.RiskProtectionModePositionMarginPct {
				current, _ := ti.fixedStopReferencePrice(dec.Symbol, 0)
				if current <= 0 {
					ti.recordPositionMarginMarkUnavailable(cycle, dec.Symbol, "venue_rejected_already_triggerable", err)
					ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "POSITION_MARGIN_MARK_UNAVAILABLE", err, coverage, incrementRetry)
					return
				}
				ti.handlePositionMarginStopCrossed(dec, cycle, side, quantity, current, &PositionMarginStopEvaluation{
					StopPrice: result.SLPrice, CurrentRiskUSD: result.ExpectedLossUSD,
					CurrentEffectiveMarginLossPct: result.ExpectedMarginLossPct,
					DistanceATRRatio:              result.DistanceATRRatio, Clamped: result.Clamped,
					AlreadyCrossed: true, GovernedBy: result.GovernedBy,
				})
				return
			}
			ti.handleUnprotectableForDecision(dec, side, quantity, entryPrice,
				fmt.Errorf("%w: %v", errUnprotectableStopCrossed, err))
			return
		}
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionDegraded, "PROTECTION_CREATE_FAILED", err, coverage, incrementRetry)
		return
	}
	if live == nil {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_VERIFY_UNKNOWN", fmt.Errorf("protective stop acknowledgement is empty"), 0, incrementRetry)
		return
	}
	// Verify against OKX BEFORE recording the new quantity locally: a failed
	// verification must leave the DB row consistent with the actual exchange
	// order, otherwise the poll loop compares against polluted numbers.
	verified, verifyErr := ti.verifyProtectiveStopWithGrace(
		mgr, live.AlgoID, dec.Symbol, side, dec.MarginMode,
		quantity, result.SLPrice, result.QuantityStep, result.TickSize, coverageMode, triggerType,
	)
	if verifyErr != nil {
		status, event := store.CopyGuardProtectionUnknown, "PROTECTION_VERIFY_UNKNOWN"
		if errors.Is(verifyErr, trader.ErrProtectiveStopNotFound) {
			// OKX confirmed the just-placed/amended order is gone.
			status, event = store.CopyGuardProtectionDegraded, "PROTECTION_DEGRADED"
		}
		ti.markProtectionIssue(cycle, status, event, verifyErr, 0, incrementRetry)
		return
	}
	if verified == nil {
		return
	}
	if !ti.copyGuardOwnsPosition(cycle) {
		_ = ti.cancelProtectiveOrderForCycle(mgr, cycle, &store.CopyGuardProtectiveOrder{CycleID: cycle.ID, AlgoID: verified.AlgoID, Symbol: dec.Symbol})
		return
	}
	if sameProtectivePrice(verified.TriggerPrice, req.TriggerPrice, result.TickSize) {
		_ = ti.store.CopyTrade().ConfirmCopyGuardStopRequest(cycle.ID, cycle.ReentryCount, req.TriggerPrice)
	}
	verifiedCoverageMode := verified.CoverageMode
	if verifiedCoverageMode == "" {
		verifiedCoverageMode = coverageMode
	}
	coverage := protectiveOrderCoverage(verifiedCoverageMode, verified.Quantity, quantity)
	if isProtectiveStopFired(verified.State) {
		ti.observeTrustedProtectiveTrigger(cycle, &store.CopyGuardProtectiveOrder{TriggerPrice: result.SLPrice, Quantity: quantity}, verified)
		return
	}
	valid := protectiveTriggerMatches(verified, dec.Symbol, triggerType) && strings.EqualFold(verified.PositionSide, side) && protectiveMarginScopeMatches(verified, dec.MarginMode) && sameProtectivePrice(verified.TriggerPrice, result.SLPrice, result.TickSize) && verifiedCoverageMode == coverageMode && protectiveOrderQuantityMatches(verifiedCoverageMode, verified.Quantity, quantity, result.QuantityStep) && strings.EqualFold(verified.State, "live")
	if !valid {
		// Record what actually exists on OKX (not the requested quantity) so
		// local tracking stays truthful while retries converge.
		_ = ti.store.CopyTrade().UpsertCopyGuardProtectiveOrder(&store.CopyGuardProtectiveOrder{CycleID: cycle.ID, TraderID: ti.traderID, AlgoID: verified.AlgoID, AlgoClientID: verified.ClientID, Symbol: verified.Symbol, Side: verified.PositionSide, MarginMode: verified.MarginMode, Quantity: verified.Quantity, QuantityStep: result.QuantityStep, CoverageMode: verifiedCoverageMode, TriggerPrice: verified.TriggerPrice, TriggerType: verified.TriggerType, Status: strings.ToLower(verified.State)})
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionDegraded, "PROTECTION_DEGRADED", fmt.Errorf("protective stop verification mismatch state=%s coverage=%.4f", verified.State, coverage), coverage, incrementRetry)
		return
	}
	auditQuantity := verified.Quantity
	if verifiedCoverageMode == trader.ProtectiveStopCoverageCloseAll {
		auditQuantity = quantity
	}
	_ = ti.store.CopyTrade().UpsertCopyGuardProtectiveOrder(&store.CopyGuardProtectiveOrder{CycleID: cycle.ID, TraderID: ti.traderID, AlgoID: verified.AlgoID, AlgoClientID: verified.ClientID, Symbol: verified.Symbol, Side: verified.PositionSide, MarginMode: verified.MarginMode, Quantity: auditQuantity, QuantityStep: result.QuantityStep, CoverageMode: verifiedCoverageMode, TriggerPrice: verified.TriggerPrice, TriggerType: verified.TriggerType, Status: "live"})
	if usesV4CopyGuardRisk(cycleConfig) && isAIReentryDecision(dec) && !riskPromoted {
		equity := cycle.AccountEquity
		if equity <= 0 {
			equity = ti.getEquityFunc()()
		}
		var reserveErr error
		if dec.QuantityStepOverride && result.ExpectedLossUSD > equity*cycleConfig.RiskAccountPct+1e-9 {
			reserveErr = ti.store.ReentryAI().ReserveCopyGuardRiskFollowFirst(ti.traderID, cycle.ID, cycle.ReentryCount, result.ExpectedLossUSD, equity, cycleConfig.RiskAccountPct, cycleConfig.RiskCycleLossBudgetPct, cycleConfig.RiskPortfolioLossBudgetPct)
		} else {
			reserveErr = ti.store.ReentryAI().ReserveCopyGuardRisk(ti.traderID, cycle.ID, cycle.ReentryCount, result.ExpectedLossUSD, equity, cycleConfig.RiskAccountPct, cycleConfig.RiskCycleLossBudgetPct, cycleConfig.RiskPortfolioLossBudgetPct)
		}
		if reserveErr != nil {
			ti.handleUnprotectableForDecision(dec, side, quantity, entryPrice, fmt.Errorf("risk reservation failed after fill: %w", reserveErr))
			return
		}
		if dec.QuantityStepOverride && result.ExpectedLossUSD > equity*cycleConfig.RiskAccountPct+1e-9 {
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "RISK_STEP_OVERRIDE_ACCEPTED", Price: entryPrice, Quantity: quantity, Notional: entryPrice * quantity, Metadata: map[string]interface{}{"attempt_no": cycle.ReentryCount, "expected_loss_usd": result.ExpectedLossUSD, "attempt_budget_usd": equity * cycleConfig.RiskAccountPct, "cycle_hard_budget_usd": equity * cycleConfig.RiskCycleLossBudgetPct, "portfolio_hard_budget_usd": equity * cycleConfig.RiskPortfolioLossBudgetPct}})
		}
	}
	// v5 可保护性状态机：clamp 挂出的保护单是"已保护但降级"，健康状态记
	// CLAMPED（UI 醒目提示随时可能被扫损），不算 VERIFIED。
	healthStatus, healthMsg := store.CopyGuardProtectionVerified, ""
	if result.Clamped {
		healthStatus = store.CopyGuardProtectionClamped
		healthMsg = fmt.Sprintf("trigger clamped to liquidation safety line (sl=%.4f, distance %.2f%%)", result.SLPrice, (result.SLDistance/entryPrice)*100)
		logger.Warnf("⚠️ [%s] Copy Guard 保护单已 clamp 到强平安全线 | cycle=%d %s %s SL=%.4f 距离=%.4f", ti.traderID, cycle.ID, dec.Symbol, side, result.SLPrice, result.SLDistance)
	}
	_ = ti.store.CopyTrade().UpdateCopyGuardProtectionHealth(cycle.ID, healthStatus, coverage, healthMsg, followerPosID, "", false)
	_ = ti.store.CopyTrade().UpdateCopyGuardAttemptProtection(cycle.ID, cycle.ReentryCount, result.SLPrice, verified.AlgoID, healthStatus, coverage)
	_ = ti.store.CopyTrade().ResolveRuntimeIssue(ti.traderID, "protection", dec.LeaderPosID)
	slDistancePct := float64(0)
	if entryPrice > 0 {
		slDistancePct = result.SLDistance / entryPrice
	}
	// Throttled: the retry chain re-arms and re-verifies on every poll, so an
	// unstable cycle used to write one PROTECTION_ACTIVE row every 3 seconds. A
	// materially different order (new algo id, quantity, or trigger) still records
	// immediately.
	activeSignature := fmt.Sprintf("%s|%d|%d", live.AlgoID, protectionSignatureBucket(verified.Quantity), protectionSignatureBucket(result.SLPrice))
	if ti.shouldRecordProtectionEvent(cycle.ID, "PROTECTION_ACTIVE", activeSignature) {
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "PROTECTION_ACTIVE", Price: result.SLPrice, Quantity: quantity, Metadata: map[string]interface{}{
			"attempt_no":                      cycle.ReentryCount,
			"actual_qty":                      verified.Quantity,
			"planned_qty":                     quantity,
			"quantity_step":                   result.QuantityStep,
			"stop_price":                      result.SLPrice,
			"risk_budget":                     result.ExpectedLossUSD,
			"algo_id":                         live.AlgoID,
			"expected_loss_pct":               result.ExpectedLossPct,
			"expected_loss_usd":               result.ExpectedLossUSD,
			"expected_margin_loss_pct":        result.ExpectedMarginLossPct,
			"distance_atr_ratio":              result.DistanceATRRatio,
			"governed_by":                     result.GovernedBy,
			"noise_conflict":                  result.NoiseConflict,
			"account_risk_threshold_exceeded": result.AccountRiskThresholdExceeded,
			"clamped":                         result.Clamped,
			"entry_price":                     entryPrice,
			"sl_distance":                     result.SLDistance,
			"sl_distance_pct":                 slDistancePct,
			"atr_value":                       result.ATRValue,
			"atr_distance":                    result.ATRDistance,
			"leverage":                        dec.Leverage,
			"account_equity":                  cycle.AccountEquity,
		}})
	}
	protectionReason := ""
	if result.Clamped {
		protectionReason = "PROTECTION_CLAMPED"
	}
	// Protection coverage and proportional quantity completion are independent.
	// A partial ordinary/AI fill may already have 100% stop coverage while its
	// exchange order or ordinary catch-up remains unfinished. Keep the intent
	// PARTIALLY_FILLED so reconciliation continues; the cycle/protective-order
	// records above are the authoritative protection state.
	if dec.ExecutionStatus != store.ExecutionIntentPartiallyFilled {
		ti.transitionExecutionIntent(dec, store.ExecutionIntentProtected, protectionReason, "")
	}
	if cycleConfig.RiskReentryDecisionMode == "ai_guarded" && cycle.Status == store.CopyGuardFollowingReentry {
		ti.enforceAIReentryProtection(dec)
	}
	if result.Clamped {
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "PROTECTION_CLAMPED", Price: result.SLPrice, Quantity: quantity, Metadata: map[string]interface{}{
			"algo_id":         live.AlgoID,
			"entry_price":     entryPrice,
			"sl_distance_pct": slDistancePct,
			"governed_by":     result.GovernedBy,
		}})
	}
}

// isProtectiveStopFired reports whether the OKX algo state means the stop has
// been triggered (order sent / filled). Matches the states handled by
// pollV4ProtectiveStops when recording a stop.
func isProtectiveStopFired(state string) bool {
	switch strings.ToLower(state) {
	case "effective", "triggered", "filled":
		return true
	}
	return false
}

// verifyProtectiveStopWithGrace waits for the requested target, not only for a
// successful lookup. Exact-quantity venues must settle both quantity and price;
// CLOSE_ALL venues settle by identity and price because the exchange follows the
// live side quantity automatically. OKX may briefly return the pre-amend quantity or
// trigger after acknowledging an amend; treating that stale success as final
// caused healthy positions to be force-closed one second after execution.
func (ti *TraderIntegration) verifyProtectiveStopWithGrace(
	mgr ProtectiveStopManagerV4,
	algoID, symbol, side, marginMode string,
	quantity, triggerPrice, quantityStep, tickSize float64,
	coverageMode string,
	triggerTypes ...string,
) (*trader.ProtectiveStopOrder, error) {
	var lastErr error
	var lastObserved *trader.ProtectiveStopOrder
	const attempts = 10
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		verified, err := mgr.GetProtectiveStop(algoID, symbol)
		if err == nil {
			if verified != nil && isProtectiveStopFired(verified.State) {
				// A trigger is not an unsettled amend. Return it immediately so
				// the caller installs the risk gate before any further I/O.
				return verified, nil
			}
			lastObserved = verified
			verifiedCoverageMode := coverageMode
			if verified != nil && verified.CoverageMode != "" {
				verifiedCoverageMode = verified.CoverageMode
			}
			if verified != nil &&
				(len(triggerTypes) == 0 || protectiveTriggerMatches(verified, symbol, triggerTypes[0])) &&
				strings.EqualFold(verified.PositionSide, side) &&
				protectiveMarginScopeMatches(verified, marginMode) &&
				sameProtectivePrice(verified.TriggerPrice, triggerPrice, tickSize) &&
				protectiveOrderQuantityMatches(verifiedCoverageMode, verified.Quantity, quantity, quantityStep) &&
				strings.EqualFold(verified.State, "live") {
				return verified, nil
			}
			lastErr = fmt.Errorf(
				"protective stop target not settled state=%s quantity=%.12f trigger=%.12f",
				getProtectiveState(verified), getProtectiveQuantity(verified), getProtectiveTrigger(verified),
			)
			continue
		}
		lastErr = err
	}
	if lastObserved != nil {
		// Return the last truthful exchange state. The caller persists it and
		// enters the existing degraded-protection state machine.
		return lastObserved, nil
	}
	return nil, lastErr
}

func getProtectiveState(order *trader.ProtectiveStopOrder) string {
	if order == nil {
		return ""
	}
	return order.State
}

func getProtectiveQuantity(order *trader.ProtectiveStopOrder) float64 {
	if order == nil {
		return 0
	}
	return order.Quantity
}

func getProtectiveTrigger(order *trader.ProtectiveStopOrder) float64 {
	if order == nil {
		return 0
	}
	return order.TriggerPrice
}

// resolveProtectiveOrder returns the actual exchange-side protective order.
// Contract:
//   - (order, nil): the order exists on OKX (any state)
//   - (nil, nil): OKX confirmed the order no longer exists
//   - (nil, err): state unknown because the lookups failed; the caller must
//     keep local tracking untouched and retry later
func (ti *TraderIntegration) resolveProtectiveOrder(mgr ProtectiveStopManagerV4, algoID, clientID, symbol string) (*trader.ProtectiveStopOrder, error) {
	confirmedAbsent := false
	var queryErr error
	if algoID != "" {
		order, err := mgr.GetProtectiveStop(algoID, symbol)
		if err == nil {
			return order, nil
		}
		if errors.Is(err, trader.ErrProtectiveStopNotFound) {
			confirmedAbsent = true
		} else {
			queryErr = err
		}
	}
	if clientID != "" {
		order, err := mgr.GetProtectiveStopByClientID(clientID, symbol)
		if err == nil {
			return order, nil
		}
		if errors.Is(err, trader.ErrProtectiveStopNotFound) {
			confirmedAbsent = true
		} else {
			queryErr = err
		}
	}
	if queryErr != nil {
		return nil, queryErr
	}
	if confirmedAbsent {
		return nil, nil
	}
	return nil, fmt.Errorf("protective stop identifiers are empty")
}

func (ti *TraderIntegration) retryRetiringProtectiveStop(mgr ProtectiveStopManagerV4, cycle *store.CopyGuardCycle, stored *store.CopyGuardProtectiveOrder) bool {
	// Re-confirm the promoted replacement before touching the retiring order.
	// A process may have crashed after persistence, and the new order may have
	// since been canceled/rejected. The old live stop is the safety anchor.
	current, currentErr := ti.resolveProtectiveOrder(mgr, stored.AlgoID, stored.AlgoClientID, stored.Symbol)
	if currentErr != nil {
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_REPLACEMENT_PENDING", fmt.Errorf("replacement protective stop state unknown: %w", currentErr), cycle.ProtectionCoverage, false)
		return false
	}
	if current != nil && isProtectiveStopFired(current.State) {
		// Let the normal poll path reconcile the fired current stop. The retiring
		// order remains tracked and is canceled when the lifecycle closes.
		return false
	}
	if current == nil || !strings.EqualFold(current.State, "live") {
		old, oldErr := ti.resolveProtectiveOrder(mgr, stored.PreviousAlgoID, stored.PreviousAlgoClientID, stored.Symbol)
		if oldErr != nil {
			ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_REPLACEMENT_PENDING", fmt.Errorf("replacement is not live and retiring stop state is unknown: %w", oldErr), cycle.ProtectionCoverage, false)
			return false
		}
		if old != nil && strings.EqualFold(old.State, "live") {
			coverageMode := old.CoverageMode
			if coverageMode == "" {
				coverageMode = stored.CoverageMode
			}
			quantity := old.Quantity
			if coverageMode == trader.ProtectiveStopCoverageCloseAll || quantity <= 0 {
				quantity = stored.Quantity
			}
			triggerPrice := old.TriggerPrice
			if triggerPrice <= 0 {
				triggerPrice = stored.TriggerPrice
			}
			if restoreErr := ti.store.CopyTrade().UpsertCopyGuardProtectiveOrder(&store.CopyGuardProtectiveOrder{
				CycleID: stored.CycleID, TraderID: stored.TraderID, AlgoID: old.AlgoID, AlgoClientID: old.ClientID,
				Symbol: stored.Symbol, Side: stored.Side, MarginMode: stored.MarginMode, Quantity: quantity,
				QuantityStep: stored.QuantityStep, CoverageMode: coverageMode, TriggerPrice: triggerPrice, TriggerType: stored.TriggerType, Status: "live",
			}); restoreErr != nil {
				ti.markProtectionIssue(cycle, store.CopyGuardProtectionUnknown, "PROTECTION_REPLACEMENT_PENDING", fmt.Errorf("restore retiring protective stop tracking: %w", restoreErr), cycle.ProtectionCoverage, false)
				return false
			}
		}
		state := "absent"
		if current != nil {
			state = current.State
		}
		ti.markProtectionIssue(cycle, store.CopyGuardProtectionDegraded, "PROTECTION_REPLACEMENT_ROLLED_BACK", fmt.Errorf("replacement is not live (state=%s); retained previous protection", state), cycle.ProtectionCoverage, false)
		return false
	}

	old, err := ti.resolveProtectiveOrder(mgr, stored.PreviousAlgoID, stored.PreviousAlgoClientID, stored.Symbol)
	if err != nil {
		ti.markReplacementRetirementPending(cycle, fmt.Errorf("retiring protective stop state unknown: %w", err))
		return false
	}
	if old == nil || strings.EqualFold(old.State, "canceled") || strings.EqualFold(old.State, "order_failed") {
		_ = ti.store.CopyTrade().CompleteCopyGuardProtectiveReplacement(stored.CycleID)
		return true
	}
	if err := mgr.CancelProtectiveStop(stored.PreviousAlgoID, stored.Symbol); err != nil && !errors.Is(err, trader.ErrProtectiveStopNotFound) {
		ti.markReplacementRetirementPending(cycle, fmt.Errorf("new stop is live but retiring stop cancellation failed: %w", err))
		return false
	}
	old, err = ti.resolveProtectiveOrder(mgr, stored.PreviousAlgoID, stored.PreviousAlgoClientID, stored.Symbol)
	if err == nil && (old == nil || strings.EqualFold(old.State, "canceled") || strings.EqualFold(old.State, "order_failed")) {
		_ = ti.store.CopyTrade().CompleteCopyGuardProtectiveReplacement(stored.CycleID)
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: stored.CycleID, TraderID: ti.traderID, Type: "PROTECTION_REPLACEMENT_COMPLETED", Metadata: map[string]interface{}{"current_algo_id": stored.AlgoID, "retired_algo_id": stored.PreviousAlgoID}})
		return true
	}
	if err != nil {
		ti.markReplacementRetirementPending(cycle, fmt.Errorf("retiring protective stop termination unconfirmed: %w", err))
		return false
	}
	ti.markReplacementRetirementPending(cycle, fmt.Errorf("retiring protective stop remains state=%s", old.State))
	return false
}

// markReplacementRetirementPending 记录"新保护单已确认 live、旧单退休未完成"
// 的状态。仓位实际处于受保护状态，健康态记 VERIFIED（并复位重试计数），
// 不得标 DEGRADED——那会把周期送回 retryDegradedV4Protections → upsert 链路，
// 在 Binance（无 amend）上每轮重挂新单造成连环孤儿挂单，重试耗尽后还会被
// 误升级为 unprotectable 强平。退休进度由 pollV4ProtectiveStops 每轮继续推进。
func (ti *TraderIntegration) markReplacementRetirementPending(cycle *store.CopyGuardCycle, cause error) {
	message := fmt.Sprintf("replacement live; retiring stop pending: %v", cause)
	_ = ti.store.CopyTrade().UpdateCopyGuardProtectionHealth(cycle.ID, store.CopyGuardProtectionVerified, cycle.ProtectionCoverage, message, cycle.FollowerPosID, cycle.EntryOrderID, false)
	if ti.shouldRecordProtectionEvent(cycle.ID, "PROTECTION_REPLACEMENT_PENDING", message) {
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "PROTECTION_REPLACEMENT_PENDING", Metadata: map[string]interface{}{"error": message, "leader_pos_id": cycle.LeaderPosID, "symbol": cycle.Symbol, "side": cycle.Side}})
	}
	logger.Warnf("⚠️ [%s] Copy Guard 替换退休未完成（新单已生效，巡检继续撤旧单） | cycle=%d %s %s: %v", ti.traderID, cycle.ID, cycle.Symbol, cycle.Side, cause)
}

// adoptProtectiveOrderByClientID takes over an existing OKX algo order that
// conflicts with our client id (error 51068). Returns:
//   - (order, nil): adopted; when live it has been amended to the requested
//     trigger price/quantity if they diverged
//   - (nil, nil): the existing order is terminal (canceled/failed) and cannot
//     be adopted; the caller should place with a fresh client id
//   - (nil, err): lookup or amend failed; retry later
func (ti *TraderIntegration) adoptProtectiveOrderByClientID(mgr ProtectiveStopManagerV4, cycle *store.CopyGuardCycle, req trader.ProtectiveStopRequest, tickSize, quantityStep float64) (*trader.ProtectiveStopOrder, error) {
	existing, err := mgr.GetProtectiveStopByClientID(req.ClientID, req.Symbol)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("conflicting client identity has no confirmed terminal order")
	}
	state := strings.ToLower(existing.State)
	if state != "live" && !isProtectiveStopFired(existing.State) {
		if state == "canceled" || state == "order_failed" {
			return nil, nil
		}
		return nil, fmt.Errorf("conflicting protective order state is unknown: %s", state)
	}
	if isProtectiveStopFired(existing.State) {
		ti.observeTrustedProtectiveTrigger(cycle, &store.CopyGuardProtectiveOrder{TriggerPrice: req.TriggerPrice, Quantity: req.Quantity}, existing)
	}
	// Take over bookkeeping first so even a follow-up amend failure leaves the
	// tracked algoId pointing at the real order (poll can then manage it).
	existingCoverageMode := existing.CoverageMode
	if existingCoverageMode == "" {
		existingCoverageMode = req.CoverageMode
	}
	_ = ti.store.CopyTrade().UpsertCopyGuardProtectiveOrder(&store.CopyGuardProtectiveOrder{CycleID: cycle.ID, TraderID: ti.traderID, AlgoID: existing.AlgoID, AlgoClientID: existing.ClientID, Symbol: existing.Symbol, Side: existing.PositionSide, MarginMode: existing.MarginMode, Quantity: existing.Quantity, QuantityStep: quantityStep, CoverageMode: existingCoverageMode, TriggerPrice: existing.TriggerPrice, TriggerType: existing.TriggerType, Status: strings.ToLower(existing.State)})
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "PROTECTIVE_STOP_ADOPTED", Price: existing.TriggerPrice, Quantity: existing.Quantity, Metadata: map[string]interface{}{"algo_id": existing.AlgoID, "algo_client_id": existing.ClientID, "state": existing.State}})
	if isProtectiveStopFired(existing.State) {
		return existing, nil
	}
	priceOK := sameProtectivePrice(existing.TriggerPrice, req.TriggerPrice, tickSize) && protectiveTriggerMatches(existing, req.Symbol, req.TriggerType)
	if !priceOK || !protectiveOrderQuantityMatches(existingCoverageMode, existing.Quantity, req.Quantity, quantityStep) {
		if amendErr := mgr.AmendProtectiveStop(existing.AlgoID, req); amendErr != nil {
			return nil, amendErr
		}
	}
	return &trader.ProtectiveStopOrder{AlgoID: existing.AlgoID, ClientID: existing.ClientID, Symbol: req.Symbol, PositionSide: req.PositionSide, MarginMode: req.MarginMode, Quantity: req.Quantity, TriggerPrice: req.TriggerPrice, TriggerType: req.TriggerType, CoverageMode: existingCoverageMode, State: "live"}, nil
}

// followerPositionQuantity returns the follower position size attributable to
// one protection scope (symbol + side + marginMode, narrowed by posID when the
// caller knows it). ok is false when the size cannot be determined; callers must
// treat that as unknown, never as flat and never as insufficient coverage.
//
// Attribution is load-bearing. A leader running two positions on the same
// symbol/side (e.g. one cross, one isolated) produces two independent Copy Guard
// cycles, each protecting only its own slice. Measuring one slice against the
// account-wide total makes coverage permanently irreconcilable and would let one
// cycle's residual close reach into the other cycle's position. This is what a
// dropped mgnMode field caused in production: the margin-mode filter below
// silently matched everything and summed cross+isolated into one baseline.
//
// fresh 语义：
//   - true：强制绕过交易所持仓缓存（GetPositionsFresh）。仅用于"误判代价高"
//     的事件路径（如保护单消失后的空仓判定——误把有仓判成无仓会漏报降级，
//     误把无仓判成有仓会重建无仓保护单，v5 修过这个坑）。
//   - false：走带 TTL 的缓存读。用于每 3s 的例行巡检（如保护单覆盖率基准），
//     15s 内的数据足够；例行巡检若强制刷新会持续击穿缓存，是 OKX 50011
//     限流（跟单执行失败）的根因之一。
func (ti *TraderIntegration) followerPositionQuantity(symbol, side, marginMode, posID string, fresh bool) (float64, bool) {
	var positions []map[string]interface{}
	var err error
	if fresh {
		positions, err = ti.getFreshPositions()
	} else {
		positions, err = ti.executor.GetPositions()
	}
	if err != nil {
		return 0, false
	}

	posID = strings.TrimSpace(posID)
	scopedQty, scopedFound := 0.0, false
	total := 0.0
	matched := 0
	modeUnreported := false
	for _, pos := range positions {
		if getStringField(pos, "symbol") != symbol {
			continue
		}
		if !strings.EqualFold(getStringField(pos, "side"), side) {
			continue
		}
		amount, known := knownQuantityField(pos, "positionAmt", "quantity")
		if !known {
			return 0, false
		}
		qty := absFloat(amount)
		if posID != "" && getStringField(pos, "posId", "positionId") == posID {
			scopedQty, scopedFound = qty, true
		}
		if marginMode != "" {
			mode := getStringField(pos, "mgnMode", "marginMode")
			if mode == "" {
				modeUnreported = true
				continue
			}
			if !strings.EqualFold(mode, marginMode) {
				continue
			}
		}
		matched++
		total += qty
	}

	// Exchange-assigned position identity is the strongest signal available.
	if scopedFound {
		return scopedQty, true
	}
	// A scope we were asked to honour but cannot evaluate: fail closed rather
	// than fall back to an account-wide sum.
	if modeUnreported {
		return 0, false
	}
	// Several distinct positions share the scope and nothing tells them apart.
	if matched > 1 {
		return 0, false
	}
	return total, true
}

// isFollowerPositionFlat reports whether the follower currently has no open
// position for the given protection scope. Returns false when positions cannot
// be fetched or attributed (unknown must not be treated as flat).
func (ti *TraderIntegration) isFollowerPositionFlat(symbol, side, marginMode, posID string) bool {
	// 空仓判定必须用最新数据：结果直接决定"止损已触发"与"保护降级"的分流
	qty, ok := ti.followerPositionQuantity(symbol, side, marginMode, posID, true)
	return ok && qty == 0
}

// cancelProtectiveOrderForCycle cancels the tracked protective order and
// normalizes OKX 51400 (already filled/canceled/purged) into a normal terminal
// state when the follower position is flat, instead of raising a protection
// issue on an already-finished lifecycle. Returns nil when the order reached a
// terminal state either way.
func (ti *TraderIntegration) cancelProtectiveOrderForCycle(mgr ProtectiveStopManagerV4, cycle *store.CopyGuardCycle, order *store.CopyGuardProtectiveOrder) error {
	terminalCancel := func(algoID string, requireFlatForMissing bool) error {
		if strings.TrimSpace(algoID) == "" {
			return nil
		}
		err := mgr.CancelProtectiveStop(algoID, order.Symbol)
		if err == nil {
			// Exchange ACK only proves that the cancellation request was
			// accepted. Keep lifecycle state live until bounded read-after-write
			// verification observes a terminal order.
			var lastState string
			for attempt := 0; attempt < 3; attempt++ {
				live, queryErr := mgr.GetProtectiveStop(algoID, order.Symbol)
				if errors.Is(queryErr, trader.ErrProtectiveStopNotFound) || (queryErr == nil && live == nil) {
					return nil
				}
				if queryErr != nil {
					if attempt == 2 {
						return fmt.Errorf("protective stop cancellation terminal query failed: %w", queryErr)
					}
					time.Sleep(100 * time.Millisecond)
					continue
				}
				lastState = strings.ToLower(strings.TrimSpace(live.State))
				if cycle.ClosedAt == nil && isProtectiveStopFired(lastState) {
					ti.observeTrustedProtectiveTrigger(cycle, order, live)
				}
				switch lastState {
				case "canceled", "cancelled", "order_failed", "failed", "expired":
					return nil
				case "filled", "triggered", "effective":
					if !requireFlatForMissing || cycle.ClosedAt != nil || ti.isFollowerPositionFlat(cycle.Symbol, cycle.Side, cycle.MarginMode, cycle.FollowerPosID) {
						return nil
					}
				}
				time.Sleep(100 * time.Millisecond)
			}
			return fmt.Errorf("protective stop cancellation unconfirmed; exchange state=%s", lastState)
		}
		if errors.Is(err, trader.ErrProtectiveStopNotFound) || trader.IsOKXAlgoTerminalCancelError(err) {
			if !requireFlatForMissing || cycle.ClosedAt != nil || ti.isFollowerPositionFlat(cycle.Symbol, cycle.Side, cycle.MarginMode, cycle.FollowerPosID) {
				return nil
			}
			return fmt.Errorf("protective stop is missing/terminal but follower flatness is not confirmed: %w", err)
		}
		return err
	}
	var currentErr error
	switch strings.ToLower(strings.TrimSpace(order.Status)) {
	case "canceled", "cancelled", "order_failed", "failed", "expired", "filled", "triggered", "effective":
		// Already verified venue outcomes need no new cancellation.
	default:
		// Legacy internal reasons (e.g. mark_crossed_exit) are not venue
		// outcomes. Never turn an unknown state into a cancellation locally.
		if strings.TrimSpace(order.AlgoID) == "" && strings.TrimSpace(order.AlgoClientID) != "" {
			currentErr = fmt.Errorf("protective stop %s has no confirmed venue identity", order.AlgoClientID)
		} else {
			currentErr = terminalCancel(order.AlgoID, true)
		}
	}
	var retiringErr error
	if order.ReplacementPending && order.PreviousAlgoID != "" {
		// The promoted current order is tracked independently; absence of the
		// retiring order is the desired terminal state and needs no flat check.
		retiringErr = terminalCancel(order.PreviousAlgoID, false)
	}
	if retiringErr != nil {
		return fmt.Errorf("retiring protective stop cancellation failed: %w", retiringErr)
	}
	if currentErr == nil {
		_ = ti.store.CopyTrade().UpdateCopyGuardProtectiveOrderStatus(cycle.ID, "canceled")
		_ = ti.store.CopyTrade().CompleteCopyGuardProtectiveReplacement(cycle.ID)
		detail := "canceled"
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "PROTECTIVE_STOP_TERMINAL", Metadata: map[string]interface{}{"algo_id": order.AlgoID, "detail": detail}})
		return nil
	}
	return currentErr
}

func (ti *TraderIntegration) getFreshPositions() ([]map[string]interface{}, error) {
	if fresh, ok := ti.executor.(FreshPositionsProvider); ok {
		return fresh.GetPositionsFresh()
	}
	return ti.executor.GetPositions()
}

func (ti *TraderIntegration) markProtectionIssueForDecision(dec *decision.Decision, status, eventType string, cause error, coverage float64) {
	message := "unknown protection error"
	if cause != nil {
		message = cause.Error()
	}
	cycle, err := ti.protectionCycleForDecision(dec)
	if err != nil {
		logger.Errorf("❌ [%s] Copy Guard protection issue without lifecycle | %s: %v", ti.traderID, dec.Symbol, cause)
		if cause == nil {
			message = "protection lifecycle is unavailable"
		}
		if isAIReentryDecision(dec) {
			ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, "COPY_GUARD_CYCLE_MISSING", message)
		}
		return
	}
	ti.markProtectionIssue(cycle, status, eventType, cause, coverage, dec.Reasoning != "Copy Guard protection retry")
	if !isAIReentryDecision(dec) {
		// Protection health must not change the already committed leader fill or
		// its independent partial-fill/catch-up state.
		return
	}
	ti.transitionExecutionIntent(dec, store.ExecutionIntentReconciling, eventType, message)
}

func (ti *TraderIntegration) markProtectionIssue(cycle *store.CopyGuardCycle, status, eventType string, cause error, coverage float64, incrementRetry bool) {
	current, err := ti.store.CopyTrade().GetCopyGuardCycle(cycle.ID)
	if err != nil || current.ClosedAt != nil || current.ReentryCount != cycle.ReentryCount || current.ProtectionStatus == store.CopyGuardProtectionFlatReconciling {
		return
	}
	message := "unknown protection error"
	if cause != nil {
		message = cause.Error()
	}
	_ = ti.store.CopyTrade().UpdateCopyGuardProtectionHealth(cycle.ID, status, coverage, message, cycle.FollowerPosID, cycle.EntryOrderID, incrementRetry)
	metadata := map[string]interface{}{"error": message, "coverage": coverage, "retry": cycle.ProtectionRetries + 1, "leader_pos_id": cycle.LeaderPosID, "follower_pos_id": cycle.FollowerPosID, "symbol": cycle.Symbol, "side": cycle.Side, "margin_mode": cycle.MarginMode}
	protectionAlgoID := ""
	protectionTrigger := float64(0)
	if cycle.ProtectionMissingAt != nil {
		metadata["first_failure_at"] = cycle.ProtectionMissingAt.UTC().Format(time.RFC3339)
		metadata["failure_duration_seconds"] = time.Since(*cycle.ProtectionMissingAt).Seconds()
	} else {
		metadata["first_failure_at"] = time.Now().UTC().Format(time.RFC3339)
		metadata["failure_duration_seconds"] = 0
	}
	if order, err := ti.store.CopyTrade().GetCopyGuardProtectiveOrder(cycle.ID); err == nil {
		protectionAlgoID = order.AlgoID
		protectionTrigger = order.TriggerPrice
		metadata["algo_id"] = order.AlgoID
		metadata["algo_client_id"] = order.AlgoClientID
		metadata["protected_quantity"] = order.Quantity
		metadata["trigger_price"] = order.TriggerPrice
	}
	_ = ti.store.CopyTrade().UpdateCopyGuardAttemptProtection(cycle.ID, cycle.ReentryCount, protectionTrigger, protectionAlgoID, status, coverage)
	// 事件限频：poll 每 3 秒跑一轮，同一错误持续期间会把事件表刷爆
	// （实盘 cycle 27 积累了 3000+ 条重复 PROTECTION_COVERAGE_LOW）。
	// 健康状态照常每轮更新，只有"同 cycle + 同事件类型 + 同错误"的重复
	// 事件在 60 秒内只落一条；错误内容变化时立即记录。
	recorded := ti.shouldRecordProtectionEvent(cycle.ID, eventType, message)
	if recorded {
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: eventType, Metadata: metadata})
	}
	if eventType == liquidationPriceNotReportedEvent {
		// Not a failure: log at most once per dedupe window, never as an error.
		if recorded {
			logger.Infof("ℹ️ [%s] Copy Guard 强平保护待命 | cycle=%d posId=%s %s %s | %s", ti.traderID, cycle.ID, cycle.LeaderPosID, cycle.Symbol, cycle.Side, message)
		}
		return
	}
	logger.Errorf("❌ [%s] Copy Guard protection %s | cycle=%d posId=%s %s %s coverage=%.2f%% error=%s", ti.traderID, status, cycle.ID, cycle.LeaderPosID, cycle.Symbol, cycle.Side, coverage*100, message)
	// 首次失败只记日志+事件，不发邮件：自动重试大多能在数轮内自愈；
	// 邮件只保留两类——持续缺失超过 10 分钟的升级告警（retryDegradedV4Protections）
	// 与恢复通知（pollV4ProtectiveStops），避免瞬时故障刷屏。
}

// protectionEventDedupeWindow: minimum interval between two identical
// protection-issue events for the same cycle.
const protectionEventDedupeWindow = time.Minute

type stopRiskAlertState struct {
	// tier is the deepest overshoot band reported so far; a shallower reading is
	// an improvement and must not re-alert.
	tier       int
	notifiedAt time.Time
}

const (
	// stopRiskAlertTierStep quantizes the overshoot (expected loss ÷ warning line)
	// into 25% bands.
	stopRiskAlertTierStep = 0.25

	// stopRiskAlertReminder re-states the warning while the condition persists, so
	// a long-lived position is not silently forgotten.
	stopRiskAlertReminder = 6 * time.Hour
)

// shouldAlertStopRiskThreshold reports whether "expected stop loss exceeds the
// account warning line" warrants a fresh notice for this cycle attempt, and
// returns the overshoot tier to key that notice on.
//
// This condition is a state, not an event: it holds for as long as the position
// is open and is recomputed from live price/ATR on every 3s poll. Under the
// default volatility_first priority it does not change the stop distance at all,
// so it is purely a heads-up. Announcing it per evaluation produced 698 events and
// a matching stream of emails in 38 minutes. Instead it is announced when first
// crossed, again only when the overshoot deepens by a full tier or the reminder
// interval elapses, and rearmed once the condition clears.
func (ti *TraderIntegration) shouldAlertStopRiskThreshold(cycleID int64, attemptNo int, exceeded bool, expectedLossPct, thresholdPct float64) (bool, int) {
	key := fmt.Sprintf("%d|%d", cycleID, attemptNo)
	ti.protectionEventMu.Lock()
	defer ti.protectionEventMu.Unlock()
	if !exceeded {
		delete(ti.stopRiskAlerts, key)
		return false, 0
	}
	tier := 0
	if thresholdPct > 0 && expectedLossPct > 0 {
		tier = int(math.Floor(expectedLossPct / thresholdPct / stopRiskAlertTierStep))
	}
	now := time.Now()
	state, tracked := ti.stopRiskAlerts[key]
	if tracked && tier <= state.tier && now.Sub(state.notifiedAt) < stopRiskAlertReminder {
		return false, state.tier
	}
	if !tracked {
		state = &stopRiskAlertState{}
		if len(ti.stopRiskAlerts) > 512 {
			for k, v := range ti.stopRiskAlerts {
				if now.Sub(v.notifiedAt) > 24*time.Hour {
					delete(ti.stopRiskAlerts, k)
				}
			}
		}
		ti.stopRiskAlerts[key] = state
	}
	if tier > state.tier {
		state.tier = tier
	}
	state.notifiedAt = now
	return true, state.tier
}

// protectionSignatureBucket quantizes a price or quantity into a scale-free
// bucket (~0.1% wide) for de-duplication keys.
//
// Raw floats must never be used as dedupe keys: a stop price recomputed from live
// ATR drifts on every poll, so the key changes every time and the de-duplication
// silently degrades to "record everything" — which is exactly how one cycle wrote
// hundreds of identical events and emails in production.
func protectionSignatureBucket(v float64) int64 {
	if v == 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return int64(math.Round(math.Log(math.Abs(v)) / math.Log(1.001)))
}

func (ti *TraderIntegration) shouldRecordProtectionEvent(cycleID int64, eventType, message string) bool {
	key := fmt.Sprintf("%d|%s|%s", cycleID, eventType, message)
	now := time.Now()
	ti.protectionEventMu.Lock()
	defer ti.protectionEventMu.Unlock()
	if last, ok := ti.lastProtectionEvent[key]; ok && now.Sub(last) < protectionEventDedupeWindow {
		return false
	}
	// Opportunistic pruning keeps the map bounded across long uptimes.
	if len(ti.lastProtectionEvent) > 512 {
		for k, v := range ti.lastProtectionEvent {
			if now.Sub(v) > 10*protectionEventDedupeWindow {
				delete(ti.lastProtectionEvent, k)
			}
		}
	}
	ti.lastProtectionEvent[key] = now
	return true
}

// protectionNotifyKeys 生成保护类告警的限流键与去重键（M8）。
// RateKey 不带时间桶：同 cycle 同类告警受 MinInterval 限流，压制短时风暴。
// DedupKey 带小时桶：notifier 的 DedupKey 是进程生命周期一次性去重，长生命
// 周期 cycle 内同类故障复发（如保护单再次缺失）若共用裸 key 将永远静默；
// 小时桶保证复发故障至多每小时提醒一次，与文件内既有的小时分桶告警模式一致。
func protectionNotifyKeys(traderID string, cycleID int64, kind string, now time.Time) (rateKey, dedupKey string) {
	rateKey = fmt.Sprintf("copy_guard_protection|%s|%d|%s", traderID, cycleID, kind)
	dedupKey = fmt.Sprintf("%s|%d", rateKey, now.Unix()/3600)
	return rateKey, dedupKey
}

// notifyProtection sends a protection alert unconditionally. Every remaining
// caller reports a condition that can lose capital (naked position, forced exit,
// ledger commit failure), so these are treated as critical regardless of the
// configured email level.
func (ti *TraderIntegration) notifyProtection(cycle *store.CopyGuardCycle, title, body, kind string) {
	ti.notifyProtectionForEvent(cycle, title, body, kind, "")
}

// notifyProtectionForEvent gates the alert on the trader's configured email level
// using the event type's declared level in copyGuardEventSpecs. Passing an empty
// eventType always sends.
//
// Without this, "邮件级别" was a setting with no effect on protection alerts: the
// class of alert most likely to repeat was also the class that ignored the
// setting.
func (ti *TraderIntegration) notifyProtectionForEvent(cycle *store.CopyGuardCycle, title, body, kind, eventType string) {
	if eventType != "" {
		level := ""
		if ti.engine != nil && ti.engine.config != nil {
			level = ti.engine.config.RiskNotificationLevel
		}
		if !store.ShouldSendCopyGuardEmail(level, eventType) {
			return
		}
	}
	key, dedupKey := protectionNotifyKeys(ti.traderID, cycle.ID, kind, time.Now())
	// 标题与字段带交易员显示名：保护类邮件此前只有 TraderID，多交易员场景
	// 下用户无法直接判断是哪个账户出的问题（小白可读性缺陷，全局修复）
	traderName := ti.traderDisplayName()
	alert := notifier.Alert{Category: "copy_trade", TraderID: ti.traderID, TraderName: traderName, Title: fmt.Sprintf("%s | %s | %s %s", traderName, title, cycle.Symbol, cycle.Side), Body: fmt.Sprintf("Trader Name: %s\nTrader ID:   %s\n\n%s", traderName, ti.traderID, body), RateKey: key, DedupKey: dedupKey, Fields: map[string]string{"TraderName": traderName, "CycleID": fmt.Sprint(cycle.ID), "LeaderPosID": cycle.LeaderPosID, "Symbol": cycle.Symbol, "Side": cycle.Side, "MarginMode": cycle.MarginMode}}
	if ti.attachProtectionIncident(&alert, cycle, kind) {
		notifier.Notify(alert)
	}
}

// ============================================================================
// v3 风控：邮件告警（SL 触发 + 二次进场）
//
// 设计：engine 内部检测到风控事件 → 推入 riskEventCh channel；
// integration 这层协程消费 → 发邮件告警（能拿 trader name，与现有 sendCopyActionAlert 风格一致）
//
// 触发邮件的事件：
//  1. SL 被交易所触发（engine.checkStoppedByRisk 标记 stopped_by_risk 后）
//  2. 二次进场决策已生成（engine.emitReentryDecision 推出决策后）
//
// 注意：决策执行成功的告警仍由 executeFullDecision 的成功分支处理（识别 reentry decision 后单独发）
// ============================================================================

// consumeRiskEvents 消费引擎推送的风控事件，转发为邮件告警
// 调用时机：StartCopyTrading 启动时作为独立协程运行，与 consumeDecisions 平行
func (ti *TraderIntegration) consumeRiskEvents() {
	if ti.engine == nil {
		return
	}
	eventCh := ti.engine.GetRiskEventChannel()
	for {
		select {
		case <-ti.ctx.Done():
			return
		case event, ok := <-eventCh:
			if !ok {
				return
			}
			if event == nil {
				continue
			}
			if !ti.lifecycleRunning() {
				return
			}
			switch event.Type {
			case RiskEventStopLossTriggered:
				ti.sendStopLossTriggerAlert(event)
			case RiskEventReentryInitiated:
				ti.sendReentryInitiatedAlert(event)
			default:
				logger.Debugf("[%s] 未知风控事件类型: %s", ti.traderID, event.Type)
			}
		}
	}
}

// cancelProtectionsOnDisable 关闭「账户保护止损」开关后的清理：
// 撤销该 trader 在交易所上仍 live 的全部 Copy Guard 保护单并记事件，
// 保证 UI"已关闭"与交易所实际状态一致。撤单失败仅告警（下次重启会再清理）。
func (ti *TraderIntegration) cancelProtectionsOnDisable() {
	mgr, ok := ti.executor.(ProtectiveStopManagerV4)
	if !ok {
		return
	}
	orders, err := ti.store.CopyTrade().ListActiveCopyGuardProtectiveOrders(ti.traderID)
	if err != nil || len(orders) == 0 {
		return
	}
	logger.Infof("🧹 [%s] 止损开关已关闭，撤销 %d 个存活保护单", ti.traderID, len(orders))
	for _, order := range orders {
		cycle, cerr := ti.store.CopyTrade().GetCopyGuardCycle(order.CycleID)
		if cerr != nil {
			logger.Warnf("⚠️ [%s] 保护单清理：读取周期失败 cycle=%d: %v", ti.traderID, order.CycleID, cerr)
			continue
		}
		if cancelErr := ti.cancelProtectiveOrderForCycle(mgr, cycle, order); cancelErr != nil {
			logger.Warnf("⚠️ [%s] 保护单清理：撤单失败 cycle=%d algoId=%s: %v", ti.traderID, cycle.ID, order.AlgoID, cancelErr)
			continue
		}
		_ = ti.store.CopyTrade().UpdateCopyGuardProtectionHealth(cycle.ID, store.CopyGuardProtectionCanceled, 0, "stop loss disabled by user", cycle.FollowerPosID, cycle.EntryOrderID, false)
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "PROTECTION_DISABLED_CANCELED", Metadata: map[string]interface{}{
			"algo_id": order.AlgoID, "symbol": order.Symbol, "reason": "risk_stop_loss_enabled=false",
		}})
	}
}

func (ti *TraderIntegration) cancelV4Protection(dec *decision.Decision) {
	mgr, ok := ti.executor.(ProtectiveStopManagerV4)
	if !ok {
		return
	}
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, dec.LeaderPosID)
	if err != nil {
		return
	}
	order, err := ti.store.CopyTrade().GetCopyGuardProtectiveOrder(cycle.ID)
	if err != nil {
		return
	}
	if err := ti.cancelProtectiveOrderForCycle(mgr, cycle, order); err != nil {
		logger.Warnf("⚠️ [%s] 撤销 v4 保护单失败: %v", ti.traderID, err)
	}
}

// sendStopLossTriggerAlert 发送账户保护止损触发邮件
//
// 去重按 cycle + attempt；同一领航员仓位的第二次止损不能被第一次压掉。
//
// 邮件正文：完整上下文，让用户能立刻判断后续动作（是否手动干预、是否启用二次进场等）
func (ti *TraderIntegration) lifecycleConfigForRiskEvent(event *RiskEvent) (*CopyConfig, *store.CopyGuardCycle) {
	if ti == nil || ti.store == nil || ti.engine == nil || ti.engine.config == nil || event == nil {
		return nil, nil
	}
	var cycle *store.CopyGuardCycle
	var err error
	if event.CycleID > 0 {
		cycle, err = ti.store.CopyTrade().GetCopyGuardCycle(event.CycleID)
	} else if event.LeaderPosID != "" {
		cycle, err = ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, event.LeaderPosID)
	}
	if err != nil || cycle == nil {
		return ti.engine.config, nil
	}
	return copyGuardLifecycleConfig(cycle, ti.engine.config), cycle
}

func (ti *TraderIntegration) sendStopLossTriggerAlert(event *RiskEvent) {
	lifecycleConfig, lifecycleCycle := ti.lifecycleConfigForRiskEvent(event)
	if lifecycleConfig != nil && !store.ShouldSendCopyGuardEmail(lifecycleConfig.RiskNotificationLevel, "STOP_FLAT_CONFIRMED") {
		return
	}
	traderName := ti.traderDisplayName()
	providerType := ""
	leaderID := ""
	if ti.engine != nil && ti.engine.config != nil {
		providerType = string(ti.engine.config.ProviderType)
		leaderID = ti.engine.config.LeaderID
	}

	cycleID, attemptNo := event.CycleID, event.ReentryCount
	if lifecycleCycle != nil {
		cycleID, attemptNo = lifecycleCycle.ID, lifecycleCycle.ReentryCount
	} else if cycleID == 0 {
		if cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, event.LeaderPosID); err == nil {
			cycleID, attemptNo = cycle.ID, cycle.ReentryCount
		}
	}
	alertKey := fmt.Sprintf("STOP_FLAT_CONFIRMED|%s|%d|%d|0", ti.traderID, cycleID, attemptNo)

	// 恢复条件文案（根据是否启用二次进场动态调整）
	recoveryHint := "等领航员完全平掉旧 posId 后，下次他重新开仓时跟单系统自动恢复跟随"
	if lifecycleConfig != nil && lifecycleConfig.RiskReentryEnabled {
		if lifecycleConfig.RiskReentryDecisionMode == "ai_guarded" {
			recoveryHint = "仓位确认完全平仓后冷却 5 分钟，系统进入持久 AI 观察；\n" +
				"  AI 只判断趋势反转与入场价值，下单前仍由确定性风控复核价格、仓位、风险预算和保护能力；\n" +
				"  也会在领航员平仓、反向或观察到期时自动结束。"
		} else {
			recoveryHint = fmt.Sprintf(
				"已启用旧规则重入：价格回归重入边界并连续确认、冷却期结束且重入后仓位可保护 → 自动按 %.0f%% 名义上限重入；\n"+
					"  或等领航员完全平掉旧 posId，下次他新开仓时自动恢复跟随",
				lifecycleConfig.RiskReentryRatio*100)
		}
	}

	body := fmt.Sprintf(
		"🛑 账户保护止损已触发 (Stop Loss Triggered by Exchange)\n\n"+
			"Trader Name:   %s\n"+
			"Trader ID:     %s\n"+
			"Provider:      %s\n"+
			"Leader ID:     %s\n"+
			"Symbol:        %s\n"+
			"Side:          %s\n"+
			"Margin Mode:   %s\n"+
			"Leader PosID:  %s\n\n"+
			"📊 SL 触发时领航员状态:\n"+
			"  浮亏 (PnL):    %.2f USDT\n"+
			"  持仓数量:      %.6f\n"+
			"  跟随加仓次数:  %d\n\n"+
			"📋 跟单状态:\n"+
			"  本地仓位:      已被 OKX algo 条件单兜底平仓\n"+
			"  Mapping:       已转为 stopped_by_risk，该 posId 后续信号被忽略\n\n"+
			"🔄 恢复条件:\n"+
			"  %s\n\n"+
			"💡 提示:\n"+
			"  此次触发是「价格反向走到账户风险线」导致，由交易所托管的 algo 条件单自动平仓。\n"+
			"  系统已自动避免在被打过的仓位上反复进出，保护账户。",
		traderName, ti.traderID, providerType, leaderID,
		event.Symbol, event.Side, event.MarginMode, event.LeaderPosID,
		event.LeaderPnL, event.LeaderSize, event.AddCount,
		recoveryHint)

	notifier.Notify(notifier.Alert{
		Time:       event.Timestamp,
		Category:   "copy_trade",
		TraderID:   ti.traderID,
		TraderName: traderName,
		Title:      fmt.Sprintf("%s | 账户保护止损触发 %s %s", traderName, event.Symbol, event.Side),
		Body:       body,
		RateKey:    alertKey,
		DedupKey:   alertKey,
		Fields: map[string]string{
			"TraderName":  traderName,
			"Provider":    providerType,
			"Leader":      leaderID,
			"Symbol":      event.Symbol,
			"Side":        event.Side,
			"MarginMode":  event.MarginMode,
			"LeaderPosID": event.LeaderPosID,
			"LeaderPnL":   fmt.Sprintf("%.2f", event.LeaderPnL),
			"LeaderSize":  fmt.Sprintf("%.6f", event.LeaderSize),
			"AddCount":    fmt.Sprintf("%d", event.AddCount),
			"CycleID":     fmt.Sprint(cycleID),
			"AttemptNo":   fmt.Sprint(attemptNo),
		},
	})

	logger.Infof("📧 [%s] 已发送 SL 触发告警邮件 | posId=%s", ti.traderID, event.LeaderPosID)
}

// sendReentryInitiatedAlert 发送二次进场决策已生成邮件
//
// legacy_rule 仍保留旧的“决策已生成”通知。ai_guarded 不发审批/建议邮件，
// 只在成交并验证保护覆盖后由 enforceAIReentryProtection 发一封结果邮件。
//
// 注意：这是"决策已生成"告警。实际执行成功/失败的告警分别走：
//   - 成功：executeFullDecision 成功分支（识别 reentry decision 后单独发 sendReentryExecutedAlert）
//   - 失败：execFailureDedupKey 路径（普通跟单失败告警）
func (ti *TraderIntegration) sendReentryInitiatedAlert(event *RiskEvent) {
	lifecycleConfig, lifecycleCycle := ti.lifecycleConfigForRiskEvent(event)
	if lifecycleConfig != nil && lifecycleConfig.RiskReentryDecisionMode == "ai_guarded" {
		return
	}
	traderName := ti.traderDisplayName()
	providerType := ""
	leaderID := ""
	copyRatio := float64(0)
	reentryRatio := float64(0)
	if ti.engine != nil && ti.engine.config != nil {
		providerType = string(ti.engine.config.ProviderType)
		leaderID = ti.engine.config.LeaderID
		copyRatio = ti.engine.config.CopyRatio
		if lifecycleConfig != nil {
			reentryRatio = lifecycleConfig.RiskReentryRatio
		} else {
			reentryRatio = ti.engine.config.RiskReentryRatio
		}
	}

	cycleID, attemptNo := event.CycleID, event.ReentryCount+1
	if lifecycleCycle != nil {
		cycleID, attemptNo = lifecycleCycle.ID, lifecycleCycle.ReentryCount+1
	} else if cycleID == 0 {
		if cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, event.LeaderPosID); err == nil {
			cycleID, attemptNo = cycle.ID, cycle.ReentryCount+1
		}
	}
	alertKey := fmt.Sprintf("REENTRY_REQUESTED|%s|%d|%d|0", ti.traderID, cycleID, attemptNo)

	body := fmt.Sprintf(
		"🔄 二次进场决策已触发 (Reentry Decision Initiated, Judge E)\n\n"+
			"Trader Name:   %s\n"+
			"Trader ID:     %s\n"+
			"Provider:      %s\n"+
			"Leader ID:     %s\n"+
			"Symbol:        %s\n"+
			"Side:          %s\n"+
			"Margin Mode:   %s\n"+
			"Leader PosID:  %s\n\n"+
			"📊 判据 E 满足条件:\n"+
			"  领航员仍持仓:  ✓ size=%.6f\n"+
			"  价格回归:      ✓\n"+
			"  浮亏收窄:      ✓ 当前 %.2f USDT (已收窄到 SL 触发时的 ≤50%%)\n"+
			"  未继续加仓:    ✓ 领航员 size 未超过 SL 触发时\n"+
			"  重入限 1 次:    ✓ 同 posId 仅此一次\n\n"+
			"💰 重入参数:\n"+
			"  入场价基准:    %.4f\n"+
			"  重入金额:      %.2f USDT (=跟单系数 %.0f%% × 重入系数 %.0f%%)\n\n"+
			"⚠️ 风控约束:\n"+
			"  - 同 posId 重入仅 1 次，重入后再次被 SL 触发将永久熔断该 posId\n"+
			"  - 重入决策已推送给执行器，实际执行结果将另行告警（成功/失败）",
		traderName, ti.traderID, providerType, leaderID,
		event.Symbol, event.Side, event.MarginMode, event.LeaderPosID,
		event.LeaderSize, event.LeaderPnL,
		event.ReentryEntryPrice, event.ReentrySize, copyRatio*100, reentryRatio*100)

	notifier.Notify(notifier.Alert{
		Time:       event.Timestamp,
		Category:   "copy_trade",
		TraderID:   ti.traderID,
		TraderName: traderName,
		Title:      fmt.Sprintf("%s | 二次进场触发 %s %s", traderName, event.Symbol, event.Side),
		Body:       body,
		RateKey:    alertKey,
		DedupKey:   alertKey,
		Fields: map[string]string{
			"TraderName":        traderName,
			"Provider":          providerType,
			"Leader":            leaderID,
			"Symbol":            event.Symbol,
			"Side":              event.Side,
			"LeaderPosID":       event.LeaderPosID,
			"LeaderPnL":         fmt.Sprintf("%.2f", event.LeaderPnL),
			"LeaderSize":        fmt.Sprintf("%.6f", event.LeaderSize),
			"ReentryEntryPrice": fmt.Sprintf("%.4f", event.ReentryEntryPrice),
			"ReentrySize":       fmt.Sprintf("%.2f", event.ReentrySize),
			"CycleID":           fmt.Sprint(cycleID),
			"AttemptNo":         fmt.Sprint(attemptNo),
		},
	})

	logger.Infof("📧 [%s] 已发送二次进场触发告警邮件 | posId=%s", ti.traderID, event.LeaderPosID)
}

// ============================================================================
// 人工重入（v5.1）已于 v7 退役：不再生成新信号、不再执行确认下单。
// 本段仅保留兼容边界（ConfirmManualReentry 恒返回 ErrManualReentryRetired）
// 与历史 EXECUTING 信号的结果回写（markManualReentryOutcome）。
// ============================================================================

// markManualReentryOutcome 重入执行成败后回写人工信号状态。
// 周期没有 EXECUTING 信号时（自动重入路径）静默跳过，零影响。
func (ti *TraderIntegration) markManualReentryOutcome(cycleID int64, status, errMsg string) {
	sig, err := ti.store.CopyTrade().GetExecutingManualReentrySignalByCycle(cycleID)
	if err != nil || sig == nil {
		return // 无 EXECUTING 信号 = 自动重入，无需回写
	}
	if err := ti.store.CopyTrade().MarkManualReentrySignalOutcome(sig.ID, status, errMsg); err != nil {
		logger.Warnf("⚠️ [%s] 人工重入信号结果回写失败: %v | signal=%d status=%s", ti.traderID, err, sig.ID, status)
		return
	}
	logger.Infof("✅ [%s] 人工重入信号结果已回写 | signal=%d cycle=%d status=%s", ti.traderID, sig.ID, cycleID, status)
}

// ErrManualReentryRetired is returned by every compatibility entry point for
// the removed per-order approval workflow. Keeping a typed error lets API and
// older callers fail explicitly instead of ever reaching the legacy executor.
var ErrManualReentryRetired = errors.New("manual reentry confirmation was retired in Copy Guard v7; use ai_guarded candidates")

// ConfirmManualReentry is retained as a binary/source compatibility boundary;
// v7 never permits it to execute a trade.
func (ti *TraderIntegration) ConfirmManualReentry(_ int64, _ string, _ float64) error {
	return ErrManualReentryRetired
}

// ExecuteAIReentry executes an ai_guarded candidate. The model owns the entry
// zone, size factor and absolute stop; deterministic code may promote an amount
// to the configured/venue minimum or veto unsafe execution, but never replaces
// the model stop. All authoritative state is rechecked before submission.
func (ti *TraderIntegration) ExecuteAIReentry(candidateID, analysisID int64) error {
	if ti.engine == nil || ti.engine.config == nil {
		return fmt.Errorf("跟单引擎未运行")
	}
	if _, persistedErr := ti.store.CopyTrade().GetByTraderID(ti.traderID); persistedErr != nil {
		return reasonError("EXECUTION_CONTEXT_UNAVAILABLE", "authoritative copy configuration is unavailable")
	}
	aiCfg, err := ti.store.ReentryAI().GetReentryAIConfig()
	if err != nil {
		return fmt.Errorf("AI execution configuration unavailable: %w", err)
	}
	if !aiCfg.Enabled || !aiCfg.AIEnabled || !aiCfg.AutoEntryEnabled {
		return reasonError("EXECUTION_DISABLED", "global AI execution disabled")
	}
	rs := ti.store.ReentryAI()
	candidate, err := rs.GetReentryCandidate(candidateID)
	if err != nil {
		return fmt.Errorf("候选不存在: %w", err)
	}
	if candidate.TraderID != ti.traderID || candidate.Status != store.ReentryCandidateEntryPending {
		return fmt.Errorf("候选状态不允许执行: %s", candidate.Status)
	}
	snapshotCycle, cycleErr := ti.store.CopyTrade().GetCopyGuardCycle(candidate.CycleID)
	if cycleErr != nil {
		return fmt.Errorf("Copy Guard lifecycle unavailable: %w", cycleErr)
	}
	cfg := copyGuardLifecycleConfig(snapshotCycle, ti.engine.config)
	if cfg == nil || cfg.RiskProtectionMode == store.RiskProtectionModePositionMarginPct {
		_ = rs.MarkReentryCandidateStatus(candidate.ID, store.ReentryCandidateInvalidated, "position_margin_pct forbids reentry")
		return reasonError("EXECUTION_DISABLED", "position_margin_pct forbids AI and secondary entry")
	}
	if cfg.RiskReentryDecisionMode != "ai_guarded" || !cfg.RiskReentryEnabled {
		return reasonError("EXECUTION_DISABLED", "lifecycle policy does not enable AI guarded reentry")
	}
	analysis, err := rs.GetReentryAnalysis(analysisID)
	if err != nil || analysis.CandidateID != candidate.ID || candidate.LastAnalysisID != analysis.ID {
		return fmt.Errorf("AI 分析与候选不匹配")
	}
	ttl := candidate.DecisionTTLSeconds
	if expired, age := aiDecisionExpired(analysis, ttl, time.Now()); expired {
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: candidate.CycleID, TraderID: ti.traderID, Type: "AI_RESULT_STALE", Price: candidate.TriggerPrice, Metadata: map[string]interface{}{"candidate_id": candidate.ID, "analysis_id": analysis.ID, "attempt_no": candidate.ReentryCount + 1, "age_seconds": age.Seconds(), "ttl_seconds": ttl, "reason_code": "SNAPSHOT_STALE"}})
		return reasonError("SNAPSHOT_STALE", "AI 结果已过期: %s", age.Truncate(time.Second))
	}
	if !candidate.Protectable {
		return reasonError("PROTECTION_UNAVAILABLE", "保护止损预检未通过")
	}
	cycle, err := ti.store.CopyTrade().GetOpenCopyGuardCycle(ti.traderID, candidate.LeaderPosID)
	if err != nil || cycle.ID != candidate.CycleID {
		return reasonError("CYCLE_STATE_CHANGED", "保护周期已结束")
	}
	if candidate.ReentryCount != cycle.ReentryCount {
		return fmt.Errorf("候选尝试次数已过期")
	}
	if cycle.ReentryCount >= cfg.RiskMaxReentries {
		return fmt.Errorf("已达到最大重入次数")
	}
	switch cycle.Status {
	case store.CopyGuardAIWatching, store.CopyGuardAIWaiting, store.CopyGuardAIReviewing, store.CopyGuardStoppedWatching, store.CopyGuardReentryPending:
	default:
		return fmt.Errorf("保护周期状态不允许重入: %s", cycle.Status)
	}
	leader := ti.engine.buildLeaderPosMap()[candidate.LeaderPosID]
	if leader == nil || leader.Size <= 0 || (leader.Side != "" && string(leader.Side) != candidate.Side) {
		return reasonError("LEADER_CLOSED", "领航员已平仓或反向")
	}
	positions, err := ti.getFreshPositions()
	if err != nil {
		return fmt.Errorf("查询跟随仓位失败: %w", err)
	}
	for _, pos := range positions {
		if getStringField(pos, "symbol") == candidate.Symbol && getStringField(pos, "side") == candidate.Side && math.Abs(getFloatField(pos, "positionAmt", "quantity")) > 0 {
			if candidate.MarginMode == "" || getStringField(pos, "marginMode", "mgnMode") == "" || getStringField(pos, "marginMode", "mgnMode") == candidate.MarginMode {
				return reasonError("POSITION_EXISTS", "跟随账户已有同向仓位")
			}
		}
	}
	price := leader.MarkPrice
	if mgr, ok := ti.executor.(StopLossManager); ok {
		if p, e := mgr.GetMarketPrice(candidate.Symbol); e == nil && p > 0 {
			price = p
		}
	}
	if price <= 0 {
		return fmt.Errorf("实时价格不可用")
	}
	if candidate.EntryPriceLow <= 0 || candidate.EntryPriceHigh < candidate.EntryPriceLow || price < candidate.EntryPriceLow || price > candidate.EntryPriceHigh {
		return reasonError("PRICE_OUT_OF_RANGE", "实时价 %.8f 已离开 AI 入场区间 [%.8f, %.8f]", price, candidate.EntryPriceLow, candidate.EntryPriceHigh)
	}
	snapshotPrice := analysis.SnapshotPrice
	if snapshotPrice <= 0 {
		snapshotPrice = (candidate.EntryPriceLow + candidate.EntryPriceHigh) / 2
	}
	if candidate.ATR <= 0 || math.Abs(price-snapshotPrice) > 0.25*candidate.ATR {
		return reasonError("PRICE_OUT_OF_RANGE", "价格相对 AI 快照漂移超过 0.25 ATR")
	}
	side := SideLong
	if candidate.Side == string(SideShort) {
		side = SideShort
	}
	if err := ValidateAIStopAgainstEntryZone(side, candidate.AIStopPrice, candidate.EntryPriceLow, candidate.EntryPriceHigh); err != nil {
		return reasonError("AI_STOP_ENTRY_ZONE_CONFLICT", "AI 止损与入场区间冲突: %v", err)
	}
	resolver, ok := ti.executor.(trader.ExecutionInstrumentResolver)
	if !ok {
		return reasonError("PROTECTION_UNAVAILABLE", "执行交易所未提供合约精度")
	}
	inst, err := resolver.ResolveExecutionInstrument(candidate.Symbol)
	if err != nil || inst == nil || inst.PriceTickSize <= 0 || inst.BaseQuantityStep <= 0 {
		return reasonError("PROTECTION_UNAVAILABLE", "执行合约规格不可用: %v", err)
	}
	attempts, err := ti.store.CopyTrade().ListCopyGuardAttempts(cycle.ID)
	if err != nil {
		return fmt.Errorf("读取原止损仓位失败: %w", err)
	}
	stoppedNotional := stoppedAttemptNotional(attempts, cycle.ReentryCount, cycle.FollowerNotional)
	sizing, err := PlanAIReentryNotional(stoppedNotional, cfg.RiskReentryRatio, candidate.SizeFactor, cfg.RiskReentryMinNotional, price, inst)
	if err != nil {
		if ReasonCodeOf(err) == "INELIGIBLE_PROMOTION_CEILING" {
			_ = rs.MarkReentryCandidateStatus(candidate.ID, store.ReentryCandidateInvalidated, err.Error())
			_ = ti.store.CopyTrade().UpdateCopyGuardObservation(cycle.ID, store.CopyGuardAIAbandoned, leader.EntryPrice, price, candidate.ATR)
			_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "INELIGIBLE_PROMOTION_CEILING", Price: price, Notional: stoppedNotional, Metadata: map[string]interface{}{"candidate_id": candidate.ID, "analysis_id": analysis.ID, "configured_minimum": cfg.RiskReentryMinNotional, "exchange_minimum": inst.MinNotional, "stopped_notional": stoppedNotional}})
		}
		return err
	}
	equity := ti.getEquityFunc()()
	if equity <= 0 {
		equity = cycle.AccountEquity
	}
	if equity <= 0 {
		return fmt.Errorf("账户权益不可用")
	}
	usage, err := rs.GetCopyGuardRiskUsageExcludingAttempt(ti.traderID, cycle.ID, cycle.ReentryCount+1)
	if err != nil {
		return fmt.Errorf("风险占用查询失败: %w", err)
	}
	availableRisk, err := AvailableCopyGuardRiskUSD(cfg, equity, usage)
	if err != nil {
		return reasonError("WAITING_RISK_CAP", "风险预算不足，等待预算释放: %v", err)
	}
	plan, err := BuildAIProtectionPlanFromStop(cfg, AIProtectionPlanInput{
		Side: side, EntryPrice: price, CurrentPrice: price, AIStopPrice: candidate.AIStopPrice,
		ATR: candidate.ATR, Equity: equity, AvailableRiskUSD: availableRisk,
		PlannedNotional: sizing.ExecutionNotional, PriceTickSize: inst.PriceTickSize,
		Leverage: plannedAIReentryLeverage(cfg, leader),
	})
	if err != nil {
		code := "PROTECTION_UNAVAILABLE"
		if strings.Contains(err.Error(), "exceeds available risk") || strings.Contains(err.Error(), "exceeds position cap") {
			code = "WAITING_RISK_CAP"
		}
		return reasonError(code, "AI 止损安全校验失败: %v", err)
	}
	notional := sizing.ExecutionNotional
	attemptNo := cycle.ReentryCount + 1
	if err := rs.ReserveCopyGuardRisk(ti.traderID, cycle.ID, attemptNo, plan.ExpectedLossUSD, equity, cfg.RiskAccountPct, cfg.RiskCycleLossBudgetPct, cfg.RiskPortfolioLossBudgetPct); err != nil {
		return reasonError("WAITING_RISK_CAP", "风险预算并发校验拒绝，等待预算释放: %v", err)
	}
	mapping, err := ti.store.CopyTrade().GetMapping(ti.traderID, candidate.LeaderPosID)
	if err != nil || mapping == nil || mapping.Status != "stopped_by_risk" {
		_ = rs.ReleaseCopyGuardRisk(cycle.ID, attemptNo)
		return fmt.Errorf("仓位映射不是止损观察态")
	}
	action := "open_long"
	if candidate.Side == string(SideShort) {
		action = "open_short"
	}
	canonicalKey := fmt.Sprintf("ai|%s|%d|%d|%d", ti.traderID, cycle.ID, attemptNo, candidate.DecisionGeneration)
	intentRevision := int64(1_000_000_000) + cycle.ID*1000 + int64(attemptNo)
	clientOrderID := stableClientOrderID(ti.traderID, canonicalKey, action)
	intent, claimed, reserveErr := ti.store.CopyTrade().ReserveExecutionIntent(&store.CopyTradeExecutionIntent{
		TraderID: ti.traderID, LeaderPosID: candidate.LeaderPosID, SourceRevision: intentRevision,
		SourceFillID: fmt.Sprintf("ai_candidate_%d_analysis_%d", candidate.ID, analysis.ID), SourceKind: "AI_REENTRY", CanonicalKey: canonicalKey,
		CycleID: cycle.ID, CandidateID: candidate.ID, AnalysisID: analysis.ID, AttemptNo: attemptNo, DecisionGeneration: candidate.DecisionGeneration,
		Action: action, Symbol: candidate.Symbol, Side: candidate.Side, MarginMode: candidate.MarginMode,
		LeaderTargetSize: leader.Size, RequestedNotional: notional, ClientOrderID: clientOrderID,
	})
	if reserveErr != nil {
		_ = rs.ReleaseCopyGuardRisk(cycle.ID, attemptNo)
		return fmt.Errorf("AI execution intent reservation failed: %w", reserveErr)
	}
	replayingLease := false
	if !claimed {
		if intent.Status == store.ExecutionIntentReconciling &&
			intent.ReasonCode == "AI_ENTRY_LEASE_WAITING_PRICE" &&
			ti.canReplayAIEntryLease(intent) {
			replayingLease = true
		} else {
			return fmt.Errorf("%w: status=%s intent=%d", ErrAIReentryAlreadyReserved, intent.Status, intent.ID)
		}
	}
	_ = ti.store.CopyTrade().UpdateCopyGuardObservation(cycle.ID, store.CopyGuardReentryPending, leader.EntryPrice, price, candidate.ATR)
	metadata := map[string]interface{}{"intent_id": intent.ID, "client_order_id": intent.ClientOrderID, "candidate_id": candidate.ID, "analysis_id": analysis.ID, "attempt_no": attemptNo, "decision_generation": candidate.DecisionGeneration, "size_factor": candidate.SizeFactor, "base_target_notional": sizing.BaseTargetNotional, "configured_minimum": sizing.ConfiguredMinimum, "exchange_minimum": sizing.ExchangeMinimum, "effective_minimum": sizing.EffectiveMinimum, "execution_notional": sizing.ExecutionNotional, "stopped_notional": sizing.StoppedNotional, "promotion_multiplier": sizing.PromotionMultiplier, "promotion_reason": sizing.PromotionReason, "risk_budget": plan.ExpectedLossUSD, "max_risk_usd": plan.MaxRiskUSD, "ai_stop_price": candidate.AIStopPrice, "final_stop_price": plan.StopPrice, "stop_distance": plan.StopDistance, "expected_loss_usd": plan.ExpectedLossUSD, "expected_loss_pct": plan.ExpectedLossPct, "expected_margin_loss_pct": plan.ExpectedMarginLossPct, "governed_by": plan.GovernedBy}
	_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "REENTRY_REQUESTED", Price: price, Notional: notional, Metadata: metadata})
	if sizing.Promoted {
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{CycleID: cycle.ID, TraderID: ti.traderID, Type: "AI_REENTRY_PROMOTED_TO_MINIMUM", Price: price, Notional: notional, Metadata: metadata})
	}
	if !ti.engine.emitReentryDecision(mapping, leader, notional, price, intent, sizing, cfg) {
		if replayingLease {
			_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentReconciling, "AI_ENTRY_LEASE_WAITING_PRICE", "execution channel busy while replaying AI ENTER lease", "", 0, 0, 0)
		} else {
			_ = rs.ReleaseCopyGuardRisk(cycle.ID, attemptNo)
			_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentFailed, "DECISION_CHANNEL_BUSY", "execution channel busy", "", 0, 0, 0)
			_ = ti.store.CopyTrade().UpdateCopyGuardObservation(cycle.ID, store.CopyGuardAIWaiting, leader.EntryPrice, price, candidate.ATR)
		}
		return fmt.Errorf("执行通道繁忙")
	}
	return nil
}

// ExecuteAIReentryForTrader 供 ReentryAdvisor 调用运行中的标准执行链。
func ExecuteAIReentryForTrader(traderID string, candidateID, analysisID int64) error {
	ti, ok := runningIntegration(traderID)
	if !ok || !ti.IsRunning() {
		return fmt.Errorf("该交易员跟单未运行")
	}
	return ti.ExecuteAIReentry(candidateID, analysisID)
}

// GetExecutionMarketPriceForTrader exposes only a public market price from the
// running follower exchange adapter. It never exposes account credentials or
// private position data and lets the AI datapack label the execution venue as
// the primary price source.
func GetExecutionMarketPriceForTrader(traderID, symbol string) (float64, error) {
	ti, ok := runningIntegration(traderID)
	if !ok || !ti.IsRunning() {
		return 0, fmt.Errorf("copy trader is not running")
	}
	mgr, ok := ti.executor.(StopLossManager)
	if !ok {
		return 0, fmt.Errorf("executor does not provide market price")
	}
	price, err := mgr.GetMarketPrice(symbol)
	if err != nil {
		return 0, fmt.Errorf("execution market price unavailable: %w", err)
	}
	if price <= 0 {
		return 0, fmt.Errorf("execution market returned a non-positive price")
	}
	return price, nil
}

type ExecutionRiskPosition struct {
	Symbol      string  `json:"symbol"`
	Side        string  `json:"side"`
	MarginMode  string  `json:"margin_mode"`
	Quantity    float64 `json:"quantity"`
	EntryPrice  float64 `json:"entry_price"`
	MarkPrice   float64 `json:"mark_price"`
	NotionalUSD float64 `json:"notional_usd"`
}

type ExecutionRiskSnapshot struct {
	EquityUSD                     float64                 `json:"equity_usd"`
	AttemptBudgetUSD              float64                 `json:"attempt_budget_usd"`
	CycleRemainingUSD             float64                 `json:"cycle_remaining_usd"`
	PortfolioRemainingUSD         float64                 `json:"portfolio_remaining_usd"`
	Positions                     []ExecutionRiskPosition `json:"positions"`
	ExecutionConstraintsAvailable bool                    `json:"execution_constraints_available"`
	ExecutionConstraintReason     string                  `json:"execution_constraint_reason,omitempty"`
	QuantityStep                  float64                 `json:"quantity_step"`
	MinQuantity                   float64                 `json:"min_quantity"`
	MinNotional                   float64                 `json:"min_notional"`
	MinExecutableNotional         float64                 `json:"min_executable_notional"`
	MaxExecutableQuantity         float64                 `json:"max_executable_quantity"`
	MaxExecutableNotional         float64                 `json:"max_executable_notional"`
	ConfiguredMinNotional         float64                 `json:"configured_min_notional"`
	EffectiveMinNotional          float64                 `json:"effective_min_notional"`
	StoppedPositionNotional       float64                 `json:"stopped_position_notional"`
	ReentryRatio                  float64                 `json:"reentry_ratio"`
	BaseTargetNotional            float64                 `json:"base_target_notional_at_size_factor_1"`
	PromotionCandidateNotional    float64                 `json:"promotion_candidate_notional_at_size_factor_1"`
	MaxSafeStopDistancePct        float64                 `json:"max_safe_stop_distance_pct"`
	MaxSafeStopDistancePrice      float64                 `json:"max_safe_stop_distance_price"`
	PlannedLeverage               int                     `json:"planned_leverage"`
}

// GetExecutionRiskSnapshotForTrader returns a credential-free private account
// snapshot for the AI datapack. It is deliberately not an HTTP endpoint.
func GetExecutionRiskSnapshotForTrader(traderID string, cycleID int64) (*ExecutionRiskSnapshot, error) {
	ti, ok := runningIntegration(traderID)
	if !ok || !ti.IsRunning() || ti.engine == nil || ti.engine.config == nil {
		return nil, fmt.Errorf("copy trader is not running")
	}
	equity := ti.getEquityFunc()()
	if equity <= 0 {
		return nil, fmt.Errorf("account equity unavailable")
	}
	cfg := ti.engine.config
	usage, err := ti.store.ReentryAI().GetCopyGuardRiskUsage(traderID, cycleID)
	if err != nil {
		return nil, err
	}
	snapshot := &ExecutionRiskSnapshot{
		EquityUSD: equity, AttemptBudgetUSD: equity * cfg.RiskAccountPct,
		CycleRemainingUSD:     equity*cfg.RiskCycleLossBudgetPct - usage.CycleUsedUSD,
		PortfolioRemainingUSD: equity*cfg.RiskPortfolioLossBudgetPct - usage.PortfolioUsedUSD,
		Positions:             []ExecutionRiskPosition{},
	}
	if cycle, cycleErr := ti.store.CopyTrade().GetCopyGuardCycle(cycleID); cycleErr == nil {
		leader := ti.engine.buildLeaderPosMap()[cycle.LeaderPosID]
		snapshot.PlannedLeverage = plannedAIReentryLeverage(cfg, leader)
		price := cycle.LastObservedPrice
		if mgr, ok := ti.executor.(StopLossManager); ok {
			if livePrice, priceErr := mgr.GetMarketPrice(cycle.Symbol); priceErr == nil && livePrice > 0 {
				price = livePrice
			}
		}
		if resolver, ok := ti.executor.(trader.ExecutionInstrumentResolver); ok {
			if inst, resolveErr := resolver.ResolveExecutionInstrument(cycle.Symbol); resolveErr == nil && inst != nil {
				snapshot.ExecutionConstraintsAvailable = true
				snapshot.QuantityStep = inst.BaseQuantityStep
				snapshot.MinQuantity = inst.MinBaseQuantity
				snapshot.MinNotional = inst.MinNotional
				if price > 0 {
					snapshot.MinExecutableNotional = math.Max(inst.MinNotional, inst.MinBaseQuantity*price)
					cycleMax := cycle.FollowerNotional
					if attempts, attemptsErr := ti.store.CopyTrade().ListCopyGuardAttempts(cycle.ID); attemptsErr == nil {
						cycleMax = stoppedAttemptNotional(attempts, cycle.ReentryCount, cycleMax)
					}
					if cycleMax <= 0 {
						cycleMax = snapshot.MinExecutableNotional
					}
					snapshot.MaxExecutableNotional = cycleMax
					snapshot.MaxExecutableQuantity = cycleMax / price
					snapshot.StoppedPositionNotional = cycleMax
					snapshot.ConfiguredMinNotional = cfg.RiskReentryMinNotional
					snapshot.EffectiveMinNotional = math.Max(snapshot.ConfiguredMinNotional, snapshot.MinExecutableNotional)
					snapshot.ReentryRatio = cfg.RiskReentryRatio
					snapshot.BaseTargetNotional = cycleMax * cfg.RiskReentryRatio
					snapshot.PromotionCandidateNotional = math.Max(snapshot.BaseTargetNotional, snapshot.EffectiveMinNotional)
					// Only real budgets narrow the distance advertised to the model.
					// The position margin ceiling used to be folded in here as well,
					// which at 100x reported a 0.67 ATR "max safe" distance and
					// steered the model into the noise band — the exact behaviour
					// the v8 stop rework removed from ordinary copying.
					availableRisk := math.Min(snapshot.AttemptBudgetUSD, math.Min(snapshot.CycleRemainingUSD, snapshot.PortfolioRemainingUSD))
					friction := math.Max((cfg.RiskRoundTripFeeBPS+cfg.RiskSlippageBufferBPS)/10000, 0)
					if snapshot.PromotionCandidateNotional > 0 && availableRisk > 0 {
						snapshot.MaxSafeStopDistancePct = math.Max(availableRisk/snapshot.PromotionCandidateNotional-friction, 0)
						snapshot.MaxSafeStopDistancePrice = price * snapshot.MaxSafeStopDistancePct
					}
				}
			} else if resolveErr != nil {
				snapshot.ExecutionConstraintReason = resolveErr.Error()
			}
		} else {
			snapshot.ExecutionConstraintReason = "execution instrument resolver unavailable"
		}
	}
	if snapshot.CycleRemainingUSD < 0 {
		snapshot.CycleRemainingUSD = 0
	}
	if snapshot.PortfolioRemainingUSD < 0 {
		snapshot.PortfolioRemainingUSD = 0
	}
	positions, err := ti.getFreshPositions()
	if err != nil {
		return nil, err
	}
	for _, pos := range positions {
		quantity := math.Abs(getFloatField(pos, "positionAmt", "quantity"))
		if quantity <= 0 {
			continue
		}
		entry := getFloatField(pos, "entryPrice", "entry_price")
		mark := getFloatField(pos, "markPrice", "mark_price")
		if mark <= 0 {
			mark = entry
		}
		snapshot.Positions = append(snapshot.Positions, ExecutionRiskPosition{Symbol: getStringField(pos, "symbol"), Side: getStringField(pos, "side"), MarginMode: getStringField(pos, "marginMode", "mgnMode"), Quantity: quantity, EntryPrice: entry, MarkPrice: mark, NotionalUSD: quantity * mark})
	}
	return snapshot, nil
}

// ConfirmManualReentryForTrader 包级导出：API 层确认人工重入信号。
// 需要运行中的跟单引擎（实时复核领航员持仓 + 复用决策执行链）。
// overrideNotional <=0 表示用信号建议金额（见 ConfirmManualReentry）。
func ConfirmManualReentryForTrader(traderID string, signalID int64, operator string, overrideNotional float64) error {
	integration, exists := runningIntegration(traderID)
	if !exists || !integration.IsRunning() {
		return fmt.Errorf("该交易员跟单未运行，无法执行人工重入（请先启动跟单）")
	}
	return integration.ConfirmManualReentry(signalID, operator, overrideNotional)
}

// ============================================================================
// 全局集成管理
// ============================================================================

var (
	integrationsMu       sync.RWMutex
	integrations         = make(map[string]*TraderIntegration)
	integrationsStarting = make(map[string]struct{})
	integrationsEpoch    uint64
)

func runningIntegration(traderID string) (*TraderIntegration, bool) {
	integrationsMu.RLock()
	integration, exists := integrations[traderID]
	integrationsMu.RUnlock()
	return integration, exists
}

// StartCopyTradingForTrader 为指定 trader 启动跟单
// 这是外部调用的主入口
func StartCopyTradingForTrader(
	traderID string,
	executor DecisionExecutor,
	st *store.Store,
) error {
	generation := int64(0)
	if st != nil {
		if lifecycle, err := st.Trader().GetLifecycle(traderID); err == nil {
			generation = lifecycle.Generation
		}
	}
	return StartCopyTradingForTraderWithGeneration(traderID, generation, executor, st)
}

func StartCopyTradingForTraderWithGeneration(
	traderID string,
	generation int64,
	executor DecisionExecutor,
	st *store.Store,
) error {
	integrationsMu.Lock()
	if existing, exists := integrations[traderID]; exists && existing != nil && existing.IsRunning() {
		integrationsMu.Unlock()
		return fmt.Errorf("copy trading already running for trader %s", traderID)
	}
	if _, starting := integrationsStarting[traderID]; starting {
		integrationsMu.Unlock()
		return fmt.Errorf("copy trading is already starting for trader %s", traderID)
	}
	integrationsStarting[traderID] = struct{}{}
	startEpoch := integrationsEpoch
	integrationsMu.Unlock()

	integration := NewTraderIntegrationWithGeneration(traderID, generation, executor, st)
	if err := integration.StartCopyTrading(); err != nil {
		integrationsMu.Lock()
		delete(integrationsStarting, traderID)
		integrationsMu.Unlock()
		return err
	}
	integrationsMu.Lock()
	if integrationsEpoch != startEpoch {
		delete(integrationsStarting, traderID)
		integrationsMu.Unlock()
		integration.Stop()
		return fmt.Errorf("copy trading start canceled by global stop for trader %s", traderID)
	}
	delete(integrationsStarting, traderID)
	integrations[traderID] = integration
	integrationsMu.Unlock()
	return nil
}

// StopCopyTradingForTrader 停止指定 trader 的跟单
func StopCopyTradingForTrader(traderID string) error {
	integrationsMu.Lock()
	if _, starting := integrationsStarting[traderID]; starting {
		integrationsMu.Unlock()
		return fmt.Errorf("copy trading lifecycle transition already in progress for trader %s", traderID)
	}
	integration, exists := integrations[traderID]
	if !exists {
		integrationsMu.Unlock()
		return nil
	}
	delete(integrations, traderID)
	integrationsStarting[traderID] = struct{}{}
	integrationsMu.Unlock()
	integration.Stop()
	integrationsMu.Lock()
	delete(integrationsStarting, traderID)
	integrationsMu.Unlock()
	return nil
}

// PrepareStop cancels only risk-increasing orders with durable client-order
// identity. A cancel ACK is never treated as terminal: readback must prove a
// terminal zero-fill state. Any fill or uncertain state remains a structured
// STOPPING blocker and is not disguised as locally completed work.
func (ti *TraderIntegration) PrepareStop() []store.TraderLifecycleBlocker {
	if ti == nil || ti.store == nil {
		return nil
	}
	intents, err := ti.store.CopyTrade().ListUnfinishedExecutionIntents(ti.traderID)
	if err != nil {
		return []store.TraderLifecycleBlocker{{
			Code: "INTENT_LIST_FAILED", ResourceID: ti.traderID, Status: err.Error(),
		}}
	}
	provider, canQuery := ti.executor.(ClientOrderStatusProvider)
	canceler, canCancel := ti.executor.(ClientOrderCanceler)
	for _, intent := range intents {
		if intent.Action != "open_long" && intent.Action != "open_short" {
			continue
		}
		if intent.SubmittedAt == nil && strings.TrimSpace(intent.ExchangeOrderID) == "" &&
			intent.FilledQuantity <= 0 {
			continue
		}
		if !canQuery {
			_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID,
				store.ExecutionIntentReconciling, "TRADER_STOP_ORDER_LOOKUP_UNAVAILABLE",
				"cannot prove submitted risk-increasing order terminal", "", 0, 0, intent.FilledQuantity)
			continue
		}
		order, actualClientID, lookupErr := ti.lookupExecutionIntentOrder(provider, intent)
		if lookupErr != nil {
			_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID,
				store.ExecutionIntentReconciling, "TRADER_STOP_ORDER_LOOKUP_FAILED",
				lookupErr.Error(), "", 0, 0, intent.FilledQuantity)
			continue
		}
		state := strings.ToUpper(getStringField(order, "status", "state"))
		if !isTerminalExchangeOrderState(state) {
			if !canCancel {
				_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID,
					store.ExecutionIntentReconciling, "TRADER_STOP_ORDER_CANCEL_UNAVAILABLE",
					"venue cannot cancel by client order id", "", 0, 0, intent.FilledQuantity)
				continue
			}
			if cancelErr := canceler.CancelOrderByClientID(intent.Symbol, actualClientID); cancelErr != nil {
				_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID,
					store.ExecutionIntentReconciling, "TRADER_STOP_ORDER_CANCEL_FAILED",
					cancelErr.Error(), "", 0, 0, intent.FilledQuantity)
				continue
			}
			order, actualClientID, lookupErr = ti.lookupExecutionIntentOrder(provider, intent)
			if lookupErr != nil {
				_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID,
					store.ExecutionIntentReconciling, "TRADER_STOP_CANCEL_CONFIRMATION_FAILED",
					lookupErr.Error(), "", 0, 0, intent.FilledQuantity)
				continue
			}
			state = strings.ToUpper(getStringField(order, "status", "state"))
		}
		// The generic quantity field is requested size on some venues. Stop
		// reconciliation must rely only on explicit cumulative-fill fields.
		filled := getFloatField(order, "executedQty", "filled_quantity", "filledQty", "accFillSz")
		orderID := getStringField(order, "orderId", "ordId", "exchange_order_id")
		if isTerminalExchangeOrderState(state) && filled <= 0 && intent.FilledQuantity <= 0 {
			_ = ti.store.CopyTrade().CompleteExecutionOrderAttempt(intent.ID, actualClientID,
				store.ExecutionOrderAttemptTerminalNoFill, orderID, state, "", 0)
			_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID,
				store.ExecutionIntentFailed, "TRADER_STOPPED_TERMINAL_NO_FILL",
				"risk-increasing order canceled and confirmed without fill", orderID, 0, 0, 0)
			_ = ti.store.CopyTrade().UpdateExecutionIntentExchangeState(intent.ID, state)
			ti.acknowledgeTerminalZeroFill(intent)
			_ = ti.store.ReentryAI().ReleaseCopyGuardIntentRisk(intent.ID)
			if intent.CandidateID > 0 {
				_ = ti.store.ReentryAI().PauseReentryCandidateForTraderStop(intent.CandidateID)
			}
			continue
		}
		_ = ti.store.CopyTrade().UpdateExecutionIntent(intent.ID,
			store.ExecutionIntentReconciling, "TRADER_STOP_FILL_RECONCILE_REQUIRED",
			"submitted risk-increasing order has a fill or non-terminal state", orderID, 0, 0, filled)
	}
	// Repairing the protection bookkeeping is worth doing on every stop even
	// though those fills no longer hold up the stop itself: it is the only moment
	// an exchange client is still available to prove a live protective order, and
	// the repair is what later lets the position be archived.
	if unprotected, unprotectedErr := ti.store.Trader().GetUnprotectedFillBlockers(ti.traderID); unprotectedErr == nil {
		ti.healStoppedProtectionBookkeeping(unprotected)
	} else {
		logger.Warnf("⚠️ [%s] 读取未保护成交清单失败，跳过保护记账补写: %v", ti.traderID, unprotectedErr)
	}
	blockers, err := ti.store.Trader().GetStopBlockers(ti.traderID)
	if err != nil {
		return []store.TraderLifecycleBlocker{{
			Code: "STOP_BLOCKER_QUERY_FAILED", ResourceID: ti.traderID, Status: err.Error(),
		}}
	}
	return blockers
}

// healStoppedProtectionBookkeeping clears "filled but never recorded as protected"
// blockers by re-deriving the fact from the exchange.
//
// protected_at is written only by the FILLED->PROTECTED transition. When protection
// succeeds on a later retry the column stays NULL, and once the trader stops the
// Copy Guard monitor exits, so nothing can ever backfill it: a fully protected
// position would keep counting as naked risk and block the archive. Reconciliation
// is the one place that can repair this without restarting the engine.
//
// The bar for repair is exchange evidence, not local bookkeeping: a live protective
// order whose quantity actually covers the current follower position. Anything less
// leaves the blocker in place.
func (ti *TraderIntegration) healStoppedProtectionBookkeeping(blockers []store.TraderLifecycleBlocker) bool {
	mgr, ok := ti.executor.(ProtectiveStopManagerV4)
	if !ok {
		return false
	}
	healed := false
	for _, blocker := range blockers {
		if blocker.Code != store.TraderLifecycleBlockerUnprotectedFill ||
			blocker.Status != store.ExecutionIntentFilled {
			continue
		}
		intentID, parseErr := strconv.ParseInt(blocker.ResourceID, 10, 64)
		if parseErr != nil {
			continue
		}
		intent, intentErr := ti.store.CopyTrade().GetExecutionIntentByID(intentID)
		if intentErr != nil || intent.CycleID <= 0 || intent.ProtectedAt != nil {
			continue
		}
		cycle, cycleErr := ti.store.CopyTrade().GetCopyGuardCycle(intent.CycleID)
		if cycleErr != nil || cycle.ClosedAt != nil {
			continue
		}
		stored, storedErr := ti.store.CopyTrade().GetCopyGuardProtectiveOrder(cycle.ID)
		if storedErr != nil {
			continue
		}
		live, liveErr := ti.resolveProtectiveOrder(mgr, stored.AlgoID, stored.AlgoClientID, stored.Symbol)
		if liveErr != nil || live == nil || !strings.EqualFold(live.State, "live") {
			continue
		}
		posQty, attributed := ti.copyGuardFollowerQuantity(cycle, true)
		if !attributed || posQty <= 0 || !protectionQuantityMatches(live.Quantity, posQty, stored.QuantityStep) {
			continue
		}
		if updateErr := ti.store.CopyTrade().UpdateExecutionIntent(intent.ID, store.ExecutionIntentProtected,
			"STOP_RECONCILE_PROTECTION_VERIFIED", "", live.AlgoID, 0, 0, 0); updateErr != nil {
			logger.Warnf("⚠️ [%s] 停机对账补写保护记账失败 | intent=%d cycle=%d: %v", ti.traderID, intent.ID, cycle.ID, updateErr)
			continue
		}
		logger.Infof("🔧 [%s] 停机对账已确认交易所保护单有效并补写记账 | intent=%d cycle=%d algoId=%s qty=%.8f",
			ti.traderID, intent.ID, cycle.ID, live.AlgoID, live.Quantity)
		_ = ti.store.CopyTrade().SaveCopyGuardEvent(&store.CopyGuardEvent{
			CycleID: cycle.ID, TraderID: ti.traderID, Type: "PROTECTION_BOOKKEEPING_HEALED",
			Price: live.TriggerPrice, Quantity: live.Quantity,
			Metadata: map[string]interface{}{"intent_id": intent.ID, "algo_id": live.AlgoID, "position_quantity": posQty},
		})
		healed = true
	}
	return healed
}

func PrepareCopyTradingStop(traderID string) []store.TraderLifecycleBlocker {
	integrationsMu.RLock()
	integration := integrations[traderID]
	integrationsMu.RUnlock()
	if integration == nil {
		return nil
	}
	return integration.PrepareStop()
}

func PrepareCopyTradingStopWithExecutor(traderID string, executor DecisionExecutor, st *store.Store) []store.TraderLifecycleBlocker {
	integrationsMu.RLock()
	integration := integrations[traderID]
	integrationsMu.RUnlock()
	if integration != nil {
		return integration.PrepareStop()
	}
	if executor == nil || st == nil {
		return nil
	}
	return NewTraderIntegration(traderID, executor, st).PrepareStop()
}

// ReloadCopyTradingForTrader is the runtime configuration commit barrier.
// Persisted configuration is loaded into a fresh engine instead of mutating a
// live config pointer concurrently with source/protection/AI goroutines.
func ReloadCopyTradingForTrader(traderID string) error {
	integrationsMu.Lock()
	current, exists := integrations[traderID]
	if !exists || current == nil || !current.IsRunning() {
		integrationsMu.Unlock()
		return nil
	}
	if _, starting := integrationsStarting[traderID]; starting {
		integrationsMu.Unlock()
		return fmt.Errorf("copy trading lifecycle transition already in progress for trader %s", traderID)
	}
	integrationsStarting[traderID] = struct{}{}
	reloadEpoch := integrationsEpoch
	delete(integrations, traderID)
	integrationsMu.Unlock()

	executor, st := current.executor, current.store
	persisted, loadErr := st.CopyTrade().GetByTraderID(traderID)
	if loadErr != nil {
		// Put the still-running integration back because no safe replacement
		// policy can be constructed.
		integrationsMu.Lock()
		delete(integrationsStarting, traderID)
		restoreCurrent := integrationsEpoch == reloadEpoch
		if restoreCurrent {
			integrations[traderID] = current
		}
		integrationsMu.Unlock()
		if !restoreCurrent {
			current.Stop()
		}
		return fmt.Errorf("load persisted copy config for runtime reload: %w", loadErr)
	}
	current.Stop()
	if !persisted.Enabled {
		integrationsMu.Lock()
		delete(integrationsStarting, traderID)
		integrationsMu.Unlock()
		return nil
	}
	replacement := NewTraderIntegration(traderID, executor, st)
	if err := replacement.StartCopyTrading(); err != nil {
		integrationsMu.Lock()
		delete(integrationsStarting, traderID)
		integrationsMu.Unlock()
		return fmt.Errorf("persisted copy config saved but runtime reload failed: %w", err)
	}
	integrationsMu.Lock()
	if integrationsEpoch != reloadEpoch {
		delete(integrationsStarting, traderID)
		integrationsMu.Unlock()
		replacement.Stop()
		return fmt.Errorf("copy trading reload canceled by global stop for trader %s", traderID)
	}
	delete(integrationsStarting, traderID)
	integrations[traderID] = replacement
	integrationsMu.Unlock()
	return nil
}

// ReloadCopyTradingForExchange applies an account-level stop policy to every
// running trader attached to that exchange account.
func ReloadCopyTradingForExchange(exchangeID string) error {
	integrationsMu.RLock()
	type candidate struct {
		id string
		ti *TraderIntegration
	}
	candidates := make([]candidate, 0, len(integrations))
	for id, ti := range integrations {
		candidates = append(candidates, candidate{id: id, ti: ti})
	}
	integrationsMu.RUnlock()
	for _, item := range candidates {
		if item.ti == nil || item.ti.store == nil || item.ti.engine == nil || item.ti.engine.config == nil {
			continue
		}
		policy, err := item.ti.store.CopyTrade().EffectiveCopyGuardStopPolicy(item.id, item.ti.engine.config.RiskStopMaxAccountLossPct)
		if err != nil {
			return err
		}
		if policy.ExchangeID == exchangeID {
			if err = ReloadCopyTradingForTrader(item.id); err != nil {
				return err
			}
		}
	}
	return nil
}

// GetCopyTradingStats 获取跟单统计
func GetCopyTradingStats(traderID string) *EngineStats {
	integration, exists := runningIntegration(traderID)
	if !exists {
		return nil
	}
	return integration.GetStats()
}

// IsCopyTradingRunning 检查跟单是否运行中
func IsCopyTradingRunning(traderID string) bool {
	integration, exists := runningIntegration(traderID)
	if !exists {
		return false
	}
	return integration.IsRunning()
}

// StopAllCopyTrading 停止所有跟单
func StopAllCopyTrading() {
	integrationsMu.Lock()
	current := integrations
	integrations = make(map[string]*TraderIntegration)
	integrationsStarting = make(map[string]struct{})
	integrationsEpoch++
	integrationsMu.Unlock()
	for traderID, integration := range current {
		integration.Stop()
		logger.Infof("🛑 停止跟单: %s", traderID)
	}
}
