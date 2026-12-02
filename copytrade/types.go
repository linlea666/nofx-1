// Package copytrade 真人领航员跟单模块
// 实现监听领航员交易信号，按比例同步跟单
package copytrade

import (
	"strings"
	"time"

	"nofx/store"
)

// ProviderType 数据源类型
type ProviderType string

// BinanceSourceMode selects the Binance leader data surface without coupling
// it to the follower execution exchange.
type BinanceSourceMode string

const (
	ProviderHyperliquid ProviderType = "hyperliquid"
	ProviderOKX         ProviderType = "okx"
	ProviderBinance     ProviderType = "binance"
	ProviderFollowCoin  ProviderType = "followcoin"

	BinanceSourceCopyManagement BinanceSourceMode = "copy_management"
	BinanceSourceSmartMoney     BinanceSourceMode = "smart_money"
)

// SupportsCopyGuard reports whether a leader data source is eligible for Copy
// Guard account protection (exchange-managed stop loss + confirmed reentry).
//
// Hyperliquid is excluded: it has no stable per-position id and a different
// fill lifecycle. OKX and Binance both expose per-position lifecycles that the
// guard's cycle model (keyed by leaderPosID) relies on.
//
// This predicate gates only the *leader data source*. Copy Guard places
// protective stops on the *follower execution venue*, which must independently
// support exchange-managed protective stops; that capability is validated
// separately at engine start (validateV4ExecutorCapabilities). A supported
// data source combined with an execution venue that cannot honor protective
// stops fails loudly at start rather than running unprotected.
func SupportsCopyGuard(p ProviderType) bool {
	return p == ProviderOKX || p == ProviderBinance
}

// supportsCurrentPositionCopy reports sources the one-shot current-position
// copy can run on. Every authorization re-proves the source lifecycle before
// submission: natively (see nativeSourceLifecycle) or through a seal-time
// anchor. Keep in sync with store.CurrentPositionCopySupported.
func supportsCurrentPositionCopy(p ProviderType) bool {
	return p == ProviderOKX || p == ProviderFollowCoin || p == ProviderBinance || p == ProviderHyperliquid
}

// nativeSourceLifecycle reports sources whose positions carry the venue's own
// open time (OpenedMS). Binance and Hyperliquid positions do not; their
// current-position copies use a seal-time anchor that must never be recorded
// as a real source lifecycle. Keep in sync with store.currentCopyNativeLifecycle.
func nativeSourceLifecycle(p ProviderType) bool {
	return p == ProviderOKX || p == ProviderFollowCoin
}

// snapshotPolledProvider reports sources whose signals come solely from
// diffing an authoritative position snapshot that is re-read every poll. A
// failed read fails the whole round closed instead of diffing a stale cache.
// Binance has its own snapshot block in poll() and is deliberately excluded.
func snapshotPolledProvider(p ProviderType) bool {
	return p == ProviderOKX || p == ProviderHyperliquid || p == ProviderFollowCoin
}

// snapshotFillIDPrefix is the canonical prefix of synthesized snapshot fill
// IDs, e.g. "okx_snapshot". Persisted intents reference these IDs, so the
// format must stay stable.
func snapshotFillIDPrefix(p ProviderType) string {
	return strings.ToLower(string(p)) + "_snapshot"
}

func providerDisplayName(p ProviderType) string {
	switch p {
	case ProviderBinance:
		return "Binance"
	case ProviderHyperliquid:
		return "Hyperliquid"
	case ProviderOKX:
		return "OKX"
	case ProviderFollowCoin:
		return "FollowCoin"
	default:
		return string(p)
	}
}

// ActionType 交易动作类型
type ActionType string

const (
	ActionOpen   ActionType = "open"   // 开仓
	ActionClose  ActionType = "close"  // 平仓
	ActionAdd    ActionType = "add"    // 加仓
	ActionReduce ActionType = "reduce" // 减仓
)

// ============================================================================
// 全平判断阈值常量（统一定义，避免多处硬编码）
// ============================================================================
const (
	// FullCloseThreshold 全平阈值：减仓量 >= 仓位的 95% 视为全平
	// 用于 Provider 层判断 sz/startPosition
	FullCloseThreshold = 0.95

	// NearZeroThreshold 近零阈值：剩余仓位 < 5% 视为全平
	// 用于 Engine 层判断 currentSize/lastKnownSize
	NearZeroThreshold = 0.05

	// MinOrderValue 最小订单价值（适用于 Hyperliquid 等有此限制的交易所）
	// 减仓价值低于此值时跳过，等待后续全平
	MinOrderValue = 10.0

	// DefaultMinTradeNotional is the default operational warning threshold.
	// It never substitutes exchange minQty/minNotional/step.
	DefaultMinTradeNotional = 12.0
)

// minTradeNotionalOrDefault returns the operational warning threshold.
func minTradeNotionalOrDefault(configured float64) float64 {
	if configured > 0 {
		return configured
	}
	return DefaultMinTradeNotional
}

func usesV4CopyGuardRisk(config *CopyConfig) bool {
	return config != nil && config.RiskPolicyVersion >= 4 && (config.RiskStopLossEnabled || config.RiskLiquidationGuardEnabled)
}

// SideType 持仓方向
type SideType string

const (
	SideLong  SideType = "long"
	SideShort SideType = "short"
	SideNet   SideType = "net" // OKX 单向持仓模式的原始值，需标准化为 long/short
)

// Fill 成交记录（标准化结构）
type Fill struct {
	CurrentPositionTaskID int64
	LeaderPosID           string     // Populated by authoritative position snapshots.
	ID                    string     // 唯一标识 (HL: tid, OKX: ordId)
	Symbol                string     // 交易对 (BTCUSDT 格式)
	Side                  string     // "buy" | "sell"
	PositionSide          SideType   // "long" | "short"
	Action                ActionType // "open" | "close" | "add" | "reduce"
	Price                 float64    // 成交价格
	Size                  float64    // 成交数量
	Value                 float64    // USD 归一价值；旧数据源保持原 USDT 语义
	RawValue              float64    // 源合约报价币种名义价值
	ValueCurrency         string     // RawValue 币种（USDT/USDC/USD1）；空表示旧数据源 USDT
	ValueUSDValid         bool       // Value 是否完成显式 USD 归一；旧数据源通过 ValueCurrency=="" 兼容
	ValueError            string     // 归一失败原因（开仓/加仓必须 fail closed）
	Timestamp             time.Time  // 成交时间
	ClosedPnL             float64    // 平仓盈亏 (如有)
	// SourceFillIDs records raw fills collapsed into a snapshot transition.
	// For non-snapshot providers it is empty and ID remains the sole source id.
	SourceFillIDs []string

	// 原始数据（调试用）
	Raw interface{} `json:"-"`
}

// Position 持仓信息
type Position struct {
	Symbol           string
	Side             SideType // "long" | "short"
	Size             float64  // 持仓数量
	EntryPrice       float64  // 开仓均价
	MarkPrice        float64  // 标记价格
	Leverage         int      // 杠杆
	MarginMode       string   // "cross" | "isolated"
	UnrealizedPnL    float64
	PositionValue    float64        // USD 归一仓位价值；旧数据源保持原语义
	RawPositionValue float64        // 源报价币种仓位价值
	ValueCurrency    string         // 源报价币种
	ValueUSDValid    bool           // 是否已成功归一到 USD
	ValueError       string         // 价值归一或合约目录校验失败原因
	Instrument       *InstrumentRef // 精确的源合约身份
	PosID            string         // OKX 仓位唯一标识（用于精确匹配）
	OpenedMS         int64          // Source creation time; posId alone may be reused.
}

// InstrumentRef is the source-of-truth contract identity. Symbol formatting
// and USD value conversion are deliberately separate: converting value never
// authorizes substituting a USDC/USD1 contract with USDT.
type InstrumentRef struct {
	SourceSymbol string `json:"source_symbol"`
	BaseAsset    string `json:"base_asset"`
	QuoteAsset   string `json:"quote_asset"`
	MarginAsset  string `json:"margin_asset"`
	MarketType   string `json:"market_type"`
	ContractType string `json:"contract_type"`
	Status       string `json:"status"`
}

func (f Fill) HasNormalizedUSDValue() bool {
	return f.ValueCurrency == "" || f.ValueUSDValid
}

// AccountState 账户状态
type AccountState struct {
	TotalEquity            float64              // 总权益
	AvailableBalance       float64              // 可用余额
	Positions              map[string]*Position // 当前持仓 (symbol_side -> position)
	Timestamp              time.Time
	EmptySnapshotConfirmed bool // Provider 已完成连续空仓与最新可见性确认
}

// TradeSignal 交易信号（经过处理的成交事件）
type TradeSignal struct {
	SizingFollowerEquity float64
	SizingSourceNotional float64
	SnapshotMS           int64
	LeaderID             string       // 领航员 ID
	ProviderType         ProviderType // "hyperliquid" | "okx"
	Fill                 *Fill        // 成交记录

	// 领航员账户快照（用于比例计算）
	LeaderEquity   float64   // 领航员总权益
	LeaderPosition *Position // 该币种的持仓（如有）
	LeaderPosID    string    // 领航员仓位键（OKX 原生 posId / Binance 合成稳定生命周期键），用于精确匹配
	// AuthoritativeSnapshot means the signal was derived from the immutable
	// complete snapshot already installed by the current poll. Processing it
	// must not fetch the same multi-page source state again.
	AuthoritativeSnapshot bool
}

// CopyConfig 跟单配置
type CopyConfig struct {
	ProviderType   ProviderType `json:"provider_type"`    // "hyperliquid" | "okx" | "binance"
	LeaderID       string       `json:"leader_id"`        // 领航员地址/uniqueName，Binance 模式下复用为 portfolioId
	CopyRatio      float64      `json:"copy_ratio"`       // 跟单系数 (1.0 = 100%)
	SyncLeverage   bool         `json:"sync_leverage"`    // 同步杠杆
	SyncMarginMode bool         `json:"sync_margin_mode"` // 同步保证金模式

	// 预警阈值（不限制，只记录预警）
	MinTradeWarn             float64 `json:"min_trade_warn"` // 低于此金额记录预警
	MaxTradeWarn             float64 `json:"max_trade_warn"` // 高于此金额记录预警 (0=不预警)
	CopyCatchupWindowSeconds int     `json:"copy_catchup_window_seconds"`
	CopyCatchupMaxAdverseBPS float64 `json:"copy_catchup_max_adverse_bps"`
	// CopyFixedLeverage is the order leverage when SyncLeverage is off and the
	// fallback when the leader's leverage is unknown (see copyOrderLeverage).
	CopyFixedLeverage int `json:"copy_fixed_leverage"`

	// Leader-relative execution (copy_pricing.go / copy_reduce.go). A nil
	// tolerance uses the default (BTC/ETH 0.2%, others 0.5%); 0 accepts no
	// adverse price. TakeProfitMaxWaitSeconds 0 means the default 300 s.
	PriceToleranceMajorPct   *float64 `json:"price_tolerance_major_pct,omitempty"`
	PriceToleranceAltPct     *float64 `json:"price_tolerance_alt_pct,omitempty"`
	TakeProfitMaxWaitSeconds int      `json:"take_profit_max_wait_seconds,omitempty"`
	// DisableAutoCorrect turns off the automatic reduction of an overweight
	// follower position (on by default).
	DisableAutoCorrect bool `json:"disable_auto_correct,omitempty"`

	// Binance Web 私有接口凭证（仅 ProviderType=binance 时使用）
	// 由用户从浏览器开发者工具中抓取，会过期，过期时通过邮件告警
	BinanceP20T        string            `json:"binance_p20t,omitempty"`       // 登录 cookie p20t
	BinanceCSRFToken   string            `json:"binance_csrf_token,omitempty"` // CSRF header csrftoken
	BinanceSourceMode  BinanceSourceMode `json:"binance_source_mode,omitempty"`
	BinanceTopTraderID string            `json:"binance_top_trader_id,omitempty"`
	SourceGeneration   int               `json:"source_generation,omitempty"`

	// ============================================================
	// Copy Guard v7：波动/结构止损、完整保护状态机与 AI guarded 重入。
	// 字段含义见 store/copytrade.go CopyTradeConfig
	// v3 旧策略与噪音下限/周期熔断/反加仓铁律等参数已于 v5 下线
	// ============================================================
	RiskStopLossEnabled            bool    `json:"risk_stop_loss_enabled"`
	RiskLiquidationGuardEnabled    bool    `json:"risk_liquidation_guard_enabled"`
	FollowExitPolicyVersion        int     `json:"follow_exit_policy_version"`
	RiskProtectionMode             string  `json:"risk_protection_mode"`
	RiskPositionMarginStopPct      float64 `json:"risk_position_margin_stop_pct"`
	RiskStopMaxAccountLossPct      float64 `json:"risk_stop_max_account_loss_pct,omitempty"`
	RiskAccountPct                 float64 `json:"risk_account_pct"`    // v7：单次尝试风险预算，默认 0.02
	RiskATRMultiplier              float64 `json:"risk_atr_multiplier"` // v5.2：止损距离基线 k×ATR，默认 2.0
	RiskATRTimeframe               string  `json:"risk_atr_timeframe"`
	RiskLeverageFallback           bool    `json:"risk_leverage_fallback"`
	RiskLeverageMaxLoss            float64 `json:"risk_leverage_max_loss"`
	RiskMarginStopMigrationVersion int     `json:"risk_margin_stop_migration_version"`
	RiskReentryEnabled             bool    `json:"risk_reentry_enabled"`
	RiskReentryRatio               float64 `json:"risk_reentry_ratio"` // × 被止损仓位名义
	RiskReentryDecisionMode        string  `json:"risk_reentry_decision_mode"`
	RiskReentryMinNotional         float64 `json:"risk_reentry_min_notional"`
	RiskCycleLossBudgetPct         float64 `json:"risk_cycle_loss_budget_pct"`
	RiskPortfolioLossBudgetPct     float64 `json:"risk_portfolio_loss_budget_pct"`
	RiskRoundTripFeeBPS            float64 `json:"risk_round_trip_fee_bps"`
	RiskAIConfidenceThreshold      float64 `json:"risk_ai_confidence_threshold"`
	RiskAIMinReviewSeconds         int     `json:"risk_ai_min_review_seconds"`
	RiskAIDailyCallLimit           int     `json:"risk_ai_daily_call_limit"`
	RiskAILifecycleCallLimit       int     `json:"risk_ai_lifecycle_call_limit"`
	RiskNotificationLevel          string  `json:"risk_notification_level"`

	// 历史人工重入字段仅保留存储兼容；v7 不再执行。
	RiskManualReentryEnabled bool `json:"risk_manual_reentry_enabled"`

	RiskPolicyVersion          int     `json:"risk_policy_version"` // >=4 = Copy Guard 启用标记（v3 行为已下线）
	RiskStopMode               string  `json:"risk_stop_mode"`      // 兼容字段：不再影响计算（见 store.CopyTradeConfig.RiskStopMode）
	RiskStopPriority           string  `json:"risk_stop_priority"`
	RiskATRPeriod              int     `json:"risk_atr_period"`
	RiskATRCacheMaxAgeMinutes  int     `json:"risk_atr_cache_max_age_minutes"`
	RiskATRFallbackPct         float64 `json:"risk_atr_fallback_pct"`
	RiskTriggerPriceType       string  `json:"risk_trigger_price_type"`
	RiskSlippageBufferBPS      float64 `json:"risk_slippage_buffer_bps"`
	RiskLiquidationBufferATR   float64 `json:"risk_liquidation_buffer_atr"`
	RiskMaxReentries           int     `json:"risk_max_reentries"`
	RiskReentryBandATR         float64 `json:"risk_reentry_band_atr"`
	RiskReentryCooldownSeconds int     `json:"risk_reentry_cooldown_seconds"`
	RiskReentryMaxChaseATR     float64 `json:"risk_reentry_max_chase_atr"`
	RiskReentryMaxATRExpansion float64 `json:"risk_reentry_max_atr_expansion"`
	RiskWatchTimeoutMinutes    int     `json:"risk_watch_timeout_minutes"`
	RiskMigrationConfirmed     bool    `json:"risk_migration_confirmed"`
	// RiskAddonBudgetPct is deprecated protocol compatibility. Ordinary leader
	// adds are proportional and never read this field.
	RiskAddonBudgetPct float64 `json:"risk_addon_budget_pct"`
	// v8 结构性可保护下限（字段含义见 store.CopyTradeConfig 同名注释）
	RiskMinStopATRRatio         float64 `json:"risk_min_stop_atr_ratio"`
	RiskMinStopATRRatioExplicit bool    `json:"-"`
	// v4.1 重入加严（字段含义见 store.CopyTradeConfig 同名注释）
	RiskReentryMinRecoveryATR         float64 `json:"risk_reentry_min_recovery_atr"`
	RiskReentryMinRecoveryATRExplicit bool    `json:"-"`
	RiskReentryCooldownEscalation     float64 `json:"risk_reentry_cooldown_escalation"`
	RiskReentryRecoveryEscalation     float64 `json:"risk_reentry_recovery_escalation"`
	// RiskUnprotectableDisposition is the runtime policy for ordinary
	// leader-following positions. AI reentry keeps its independent fail-closed
	// post-fill protection barrier.
	RiskUnprotectableDisposition string `json:"risk_unprotectable_disposition,omitempty"`
	// RiskUnprotectableAction is the legacy close/follow wire field.
	RiskUnprotectableAction string `json:"risk_unprotectable_action"`
	// RiskReentryNoiseOverride: 止损距离/ATR < 0.3（极易扫损档）时默认禁用自动
	// 重入；置 true 可强制放行（按谨慎档执行）。
	RiskReentryNoiseOverride bool `json:"risk_reentry_noise_override"`
}

// FillRiskDefaults 兜底默认值（与 store.CopyTradeConfig.FillRiskDefaults 保持一致）
// 调用时机：integration 从 store.CopyTradeConfig 构造 engine.CopyConfig 时
//
// v5.2 默认值选型（与 store.CopyTradeConfig.FillRiskDefaults 保持一致）：
//   - RiskATRMultiplier 2.0：止损距离基线（k×ATR），抗噪主力线
//   - RiskAccountPct 0.02：v7 单次尝试风险预算（含费用与滑点）
//   - RiskLeverageMaxLoss 0.50：仓位初始保证金预计总损失硬上限（默认开启）
func (c *CopyConfig) FillRiskDefaults() {
	if c.CopyCatchupWindowSeconds <= 0 {
		c.CopyCatchupWindowSeconds = 60
	}
	if c.CopyFixedLeverage <= 0 {
		c.CopyFixedLeverage = store.DefaultCopyFixedLeverage
	}
	if c.CopyCatchupMaxAdverseBPS <= 0 {
		c.CopyCatchupMaxAdverseBPS = 20
	}
	if c.RiskProtectionMode == "" {
		c.RiskProtectionMode = store.RiskProtectionModeATRStructure
	}
	if c.RiskPositionMarginStopPct == 0 {
		c.RiskPositionMarginStopPct = store.DefaultRiskPositionMarginStopPct
	}
	if c.RiskAccountPct == 0 {
		c.RiskAccountPct = 0.02
	}
	if c.RiskATRMultiplier == 0 {
		// v5.2 抗噪：止损距离基线默认 2.0×ATR（原 1.5 对高波动币种 1h 噪音偏紧、易扫损）
		c.RiskATRMultiplier = 2.0
	}
	if c.RiskATRTimeframe == "" {
		c.RiskATRTimeframe = "1h"
	}
	if c.RiskLeverageMaxLoss == 0 {
		c.RiskLeverageMaxLoss = 0.5
	}
	if c.RiskReentryRatio == 0 {
		c.RiskReentryRatio = 0.5
	}
	if c.RiskReentryDecisionMode == "" {
		c.RiskReentryDecisionMode = "legacy_rule"
	}
	if c.RiskCycleLossBudgetPct == 0 {
		c.RiskCycleLossBudgetPct = 0.05
		if c.RiskAccountPct > c.RiskCycleLossBudgetPct {
			c.RiskCycleLossBudgetPct = c.RiskAccountPct
		}
	}
	if c.RiskPortfolioLossBudgetPct == 0 {
		c.RiskPortfolioLossBudgetPct = 0.08
		if c.RiskCycleLossBudgetPct > c.RiskPortfolioLossBudgetPct {
			c.RiskPortfolioLossBudgetPct = c.RiskCycleLossBudgetPct
		}
	}
	if c.RiskRoundTripFeeBPS == 0 {
		c.RiskRoundTripFeeBPS = 12
	}
	if c.RiskAIConfidenceThreshold == 0 {
		c.RiskAIConfidenceThreshold = 0.80
	}
	if c.RiskAIMinReviewSeconds == 0 {
		c.RiskAIMinReviewSeconds = 300
	}
	if c.RiskAIDailyCallLimit == 0 {
		c.RiskAIDailyCallLimit = 12
	}
	if c.RiskAILifecycleCallLimit == 0 {
		c.RiskAILifecycleCallLimit = 30
	}
	if c.RiskNotificationLevel == "" {
		c.RiskNotificationLevel = "important"
	}
	if c.RiskPolicyVersion >= 4 {
		if c.RiskStopMode == "" {
			c.RiskStopMode = "volatility_priority"
		}
		if c.RiskStopPriority == "" {
			c.RiskStopPriority = "volatility_first"
		}
		if c.RiskATRPeriod == 0 {
			c.RiskATRPeriod = 14
		}
		if c.RiskATRCacheMaxAgeMinutes == 0 {
			c.RiskATRCacheMaxAgeMinutes = 120
		}
		if c.RiskATRFallbackPct == 0 {
			c.RiskATRFallbackPct = 0.02
		}
		if c.RiskTriggerPriceType == "" {
			c.RiskTriggerPriceType = "mark"
		}
		if c.RiskReentryMaxATRExpansion == 0 {
			c.RiskReentryMaxATRExpansion = 2
		}
		if c.RiskAddonBudgetPct == 0 {
			c.RiskAddonBudgetPct = 0.15
		}
		if c.RiskMinStopATRRatio == 0 && !c.RiskMinStopATRRatioExplicit {
			c.RiskMinStopATRRatio = store.DefaultMinStopATRRatio
		}
		if c.RiskReentryMinRecoveryATR == 0 && !c.RiskReentryMinRecoveryATRExplicit {
			c.RiskReentryMinRecoveryATR = 0.5
		}
		if c.RiskReentryCooldownEscalation == 0 {
			c.RiskReentryCooldownEscalation = 3
		}
		if c.RiskReentryRecoveryEscalation == 0 {
			c.RiskReentryRecoveryEscalation = 1.5
		}
		if c.RiskUnprotectableDisposition == "" {
			c.RiskUnprotectableDisposition = "warn"
		}
		if c.RiskUnprotectableAction == "" {
			c.RiskUnprotectableAction = "follow"
		}
	}
}

// WarnLeaderEquityUnavailable 领航员权益不可用（API 失败/限频），本次跟单被拒绝。
// processSignal 检测到该预警会释放 fill 去重标记，等数据恢复后由下轮 poll 重放。
const WarnLeaderEquityUnavailable = "leader_equity_unavailable"
const WarnFollowerEquityUnavailable = "follower_equity_unavailable"

// Warning 预警记录
type Warning struct {
	Timestamp    time.Time `json:"timestamp"`
	Symbol       string    `json:"symbol"`
	Type         string    `json:"type"` // "low_value" | "high_value" | "insufficient_balance" | etc.
	Message      string    `json:"message"`
	SignalAction string    `json:"signal_action"`
	SignalValue  float64   `json:"signal_value"`
	CopyValue    float64   `json:"copy_value"`
	Executed     bool      `json:"executed"` // 预警不阻止执行，始终为 true
}

// EngineStats 引擎统计
type EngineStats struct {
	SignalsReceived    int64     `json:"signals_received"`
	SignalsFollowed    int64     `json:"signals_followed"`
	SignalsSkipped     int64     `json:"signals_skipped"`
	DecisionsGenerated int64     `json:"decisions_generated"`
	WarningsCount      int64     `json:"warnings_count"`
	LastSignalTime     time.Time `json:"last_signal_time"`
	StartTime          time.Time `json:"start_time"`
}

// ============================================================================
// 风控事件（v3 风控邮件告警机制）
//
// 设计：engine 内部检测到风控事件 → 推入 stopRiskCh channel；
// integration 层消费事件 → 发邮件告警（能拿 trader name，与现有 sendCopyActionAlert 风格一致）
//
// 解耦理由：engine 不依赖 notifier / store.Trader().GetByID，保持引擎纯洁；
// integration 是邮件告警的统一出口（已有 sendCopyActionAlert / 失败告警等路径）
// ============================================================================

// RiskEventType 风控事件类型
type RiskEventType string

const (
	// RiskEventStopLossTriggered 账户保护止损被交易所触发（OKX algo 条件单触发后由对账识别）
	RiskEventStopLossTriggered RiskEventType = "stop_loss_triggered"
	// RiskEventReentryInitiated 二次进场决策已生成（判据 E 满足后）
	// 注意：仅"决策生成"事件，不代表"执行成功"。实际执行成功的告警由 integration 在 executeFullDecision 内发
	RiskEventReentryInitiated RiskEventType = "reentry_initiated"
)

// RiskEvent 风控事件（用于 engine → integration 的告警通知）
type RiskEvent struct {
	Type        RiskEventType
	Timestamp   time.Time
	Symbol      string
	Side        string
	MarginMode  string
	LeaderPosID string

	// SL 触发快照（仅 Type=RiskEventStopLossTriggered 有效）
	LeaderPnL  float64 // SL 触发时领航员该 posId 浮亏（负值）
	LeaderSize float64 // SL 触发时领航员持仓数量
	AddCount   int     // SL 触发时跟单系统已跟随的加仓次数（审计用）

	// 重入快照（Type=RiskEventReentryInitiated 有效）
	ReentryEntryPrice float64 // 重入入场价基准
	ReentrySize       float64 // 重入金额（USDT）

	// 周期上下文（告警去重按 cycle + attempt）
	CycleID      int64 // 所属 Copy Guard 周期
	StopCount    int   // 周期累计止损次数
	ReentryCount int   // 周期已自动重入次数
}

// PositionKey 生成仓位的唯一键 (不含保证金模式，向后兼容)
func PositionKey(symbol string, side SideType) string {
	return symbol + "_" + string(side)
}

// PositionKeyWithMode 生成含保证金模式的仓位键 (OKX 全仓/逐仓区分)
// 用于 OKX 交易所，同一币种同一方向的全仓和逐仓是独立仓位
func PositionKeyWithMode(symbol string, side SideType, mgnMode string) string {
	if mgnMode == "" || mgnMode == "cross" {
		// 默认/全仓：使用基础 key (向后兼容)
		return symbol + "_" + string(side)
	}
	// 逐仓：加上模式后缀
	return symbol + "_" + string(side) + "_" + mgnMode
}

// OppositeSide 返回相反方向
func OppositeSide(side SideType) SideType {
	if side == SideLong {
		return SideShort
	}
	return SideLong
}

// GenerateHLPosID 为 Hyperliquid 生成虚拟 posId
// 因为 HL 同一币种只能有一个方向的仓位，用 leaderID+symbol+side 组合作为唯一标识
func GenerateHLPosID(leaderID, symbol string, side SideType) string {
	return "hl_" + leaderID + "_" + symbol + "_" + string(side)
}
