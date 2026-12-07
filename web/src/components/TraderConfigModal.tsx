import { CurrentPositionCopyControl } from './CurrentPositionCopyControl'
import {
  currentPositionCopySupported,
  newCurrentPositionCopyRequestId,
  pendingCurrentCopyOptions,
  DEFAULT_MANUAL_MAX_DISADVANTAGE_PCT,
  DEFAULT_PRICE_WAIT_HOURS,
  PRICE_WAIT_HOURS_MAX,
  PRICE_WAIT_HOURS_MIN,
} from '../lib/currentPositionCopy'
import { useState, useEffect } from 'react'
import type {
  AIModel,
  Exchange,
  CreateTraderRequest,
  Strategy,
  DecisionMode,
  CopyTradeProvider,
  CopyTradeConfig,
  CopyTradeConfigResponse,
  CurrentPositionCopySelection,
  CopyTradeSourceHealth,
  CopyTradeSourceHealthStatus,
  BinanceSourceMode,
  BinanceCredentialsView,
  FollowCoinCredentialsView,
  FollowCoinAccount,
} from '../types'
import { useLanguage } from '../contexts/LanguageContext'
import { t } from '../i18n/translations'
import { toast } from 'sonner'
import {
  Pencil,
  Plus,
  X as IconX,
  Sparkles,
  ExternalLink,
  UserPlus,
  Bot,
  Users,
  KeyRound,
  CheckCircle2,
  AlertCircle,
} from 'lucide-react'
import { httpClient } from '../lib/httpClient'
import { api } from '../lib/api'
import {
  atrProfileFromForm,
  fixedModeSupported,
  type CopyGuardCapabilities,
} from '../lib/copyGuardPolicy'
import { BinanceGlobalCredsModal } from './traders/BinanceGlobalCredsModal'
import { FollowCoinCredsModal } from './traders/FollowCoinCredsModal'

// 提取下划线后面的名称部分
function getShortName(fullName: string): string {
  const parts = fullName.split('_')
  return parts.length > 1 ? parts[parts.length - 1] : fullName
}

// Copy Guard 账户保护支持的领航员数据源（与后端 copytrade.SupportsCopyGuard 对齐）。
// Hyperliquid 无稳定的仓位级 posId，不进入 Copy Guard 状态机。
function copyGuardCapableProvider(provider: CopyTradeProvider): boolean {
  return provider === 'okx' || provider === 'binance'
}

function normalizeTopTraderID(value: string): string | null {
  let candidate = value.trim()
  if (!candidate) return null

  try {
    const parsed = new URL(candidate)
    const host = parsed.hostname.toLowerCase()
    if (host !== 'binance.com' && !host.endsWith('.binance.com')) return null
    const parts = parsed.pathname.split('/').filter(Boolean)
    const profileIndex = parts.findIndex(
      (part, index) => part === 'smart-money' && parts[index + 1] === 'profile'
    )
    if (profileIndex < 0 || profileIndex + 3 !== parts.length) return null
    candidate = parts[profileIndex + 2]?.trim() ?? ''
  } catch {
    // 纯 topTraderId 不是 URL，直接按字符串继续校验。
  }

  return /^\d{19}$/.test(candidate) ? candidate : null
}

const SOURCE_HEALTH_META: Record<
  CopyTradeSourceHealthStatus,
  { label: string; textClass: string; backgroundClass: string }
> = {
  HEALTHY: {
    label: '公开状态正常',
    textClass: 'text-[#0ECB81]',
    backgroundClass: 'bg-[#0ECB811A] border-[#0ECB8144]',
  },
  PRIVATE: {
    label: '仓位已设为私密',
    textClass: 'text-[#F6465D]',
    backgroundClass: 'bg-[#F6465D1A] border-[#F6465D44]',
  },
  DISABLED: {
    label: '领航员已停用',
    textClass: 'text-[#F6465D]',
    backgroundClass: 'bg-[#F6465D1A] border-[#F6465D44]',
  },
  AUTH_FAILED: {
    label: '登录凭证失效',
    textClass: 'text-[#F6465D]',
    backgroundClass: 'bg-[#F6465D1A] border-[#F6465D44]',
  },
  NOT_FOLLOWING_LEADER: {
    label: '当前未跟随该领航员',
    textClass: 'text-[#F0B90B]',
    backgroundClass: 'bg-[#F0B90B14] border-[#F0B90B44]',
  },
  DEGRADED: {
    label: '数据源连续失败',
    textClass: 'text-[#F0B90B]',
    backgroundClass: 'bg-[#F0B90B14] border-[#F0B90B44]',
  },
  STALE: {
    label: '完整快照已过期',
    textClass: 'text-[#F6465D]',
    backgroundClass: 'bg-[#F6465D1A] border-[#F6465D44]',
  },
}

function formatSourceHealthTime(value?: string): string {
  if (!value) return '尚未取得'
  const parsed = new Date(value)
  if (Number.isNaN(parsed.getTime())) return value
  return parsed.toLocaleString('zh-CN', { hour12: false })
}

function sourceHealthFrozen(status: CopyTradeSourceHealthStatus): boolean {
  return [
    'PRIVATE',
    'DISABLED',
    'AUTH_FAILED',
    'NOT_FOLLOWING_LEADER',
    'STALE',
  ].includes(status)
}

function formatDuration(milliseconds?: number): string {
  if (!milliseconds || milliseconds < 1) return '—'
  if (milliseconds < 1000) return `${milliseconds} ms`
  return `${(milliseconds / 1000).toFixed(2)} s`
}

function SmartMoneySourceHealthCard({
  health,
}: {
  health: CopyTradeSourceHealth | null
}) {
  if (!health) {
    return (
      <div className="rounded border border-[#2B3139] bg-[#0B0E11] p-3 text-xs text-[#848E9C]">
        尚无公开状态记录。交易员启动并取得首个完整仓位快照后，这里会显示同步状态。
      </div>
    )
  }

  const meta = SOURCE_HEALTH_META[health.status]
  const frozen = sourceHealthFrozen(health.status)

  return (
    <div className={`rounded border p-3 space-y-2 ${meta.backgroundClass}`}>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span className={`flex items-center gap-1.5 text-sm ${meta.textClass}`}>
          {health.status === 'HEALTHY' ? (
            <CheckCircle2 className="h-4 w-4" />
          ) : (
            <AlertCircle className="h-4 w-4" />
          )}
          {meta.label}
        </span>
        {health.trader_name && (
          <span className="text-xs text-[#EAECEF]">{health.trader_name}</span>
        )}
      </div>
      <div className="grid gap-1 text-[11px] text-[#848E9C] sm:grid-cols-2">
        <span>最后检查：{formatSourceHealthTime(health.last_checked_at)}</span>
        <span>
          最后完整快照：
          {formatSourceHealthTime(health.last_complete_snapshot_at)}
        </span>
        <span>请求耗时：{formatDuration(health.last_request_duration_ms)}</span>
        <span>
          跟单处理延迟：{formatDuration(health.last_processing_delay_ms)}
        </span>
        <span>累计 429：{health.rate_limit_429_count ?? 0}</span>
        <span>下次调度：{formatSourceHealthTime(health.next_poll_at)}</span>
        <span>退避截止：{formatSourceHealthTime(health.backoff_until)}</span>
        <span>
          邮件投递：{health.last_mail_status || '尚无'} ·{' '}
          {formatSourceHealthTime(health.last_mail_at)}
        </span>
      </div>
      {health.last_mail_error && (
        <p className="break-words text-[11px] text-[#F0B90B]">
          邮件错误：{health.last_mail_error}
        </p>
      )}
      {health.last_error && (
        <p className="break-words text-[11px] text-[#F6465D]">
          原因：{health.last_error}
        </p>
      )}
      {!!health.unsupported_contracts?.length && (
        <div className="rounded border border-[#F0B90B]/40 bg-[#F0B90B]/5 p-2 text-[11px] text-[#F0B90B]">
          <div className="mb-1 font-medium">执行交易所暂不支持的精确合约</div>
          {health.unsupported_contracts.map((item) => (
            <div key={item.leader_pos_id} className="break-words">
              {item.source_symbol}：{item.reason}
            </div>
          ))}
        </div>
      )}
      {frozen && (
        <p className="text-[11px] leading-relaxed text-[#F6465D]">
          数据源信号已冻结：不会把不可见仓位当作全平，也不会自动平掉本地已有仓位；已有
          Copy Guard 保护会继续维护。
        </p>
      )}
      {health.status === 'DEGRADED' && (
        <p className="text-[11px] leading-relaxed text-[#F0B90B]">
          当前完整快照获取失败，系统不会基于不完整数据生成新的仓位变更信号。
        </p>
      )}
    </div>
  )
}

// 交易所注册链接配置
const EXCHANGE_REGISTRATION_LINKS: Record<
  string,
  { url: string; hasReferral?: boolean }
> = {
  binance: {
    url: 'https://www.binance.com/join?ref=NOFXENG',
    hasReferral: true,
  },
  okx: { url: 'https://www.okx.com/join/1865360', hasReferral: true },
  bybit: { url: 'https://partner.bybit.com/b/83856', hasReferral: true },
  hyperliquid: {
    url: 'https://app.hyperliquid.xyz/join/AITRADING',
    hasReferral: true,
  },
  aster: {
    url: 'https://www.asterdex.com/en/referral/fdfc0e',
    hasReferral: true,
  },
  lighter: {
    url: 'https://app.lighter.xyz/?referral=68151432',
    hasReferral: true,
  },
}

import type { TraderConfigData } from '../types'

// 表单内部状态类型
interface FormState {
  trader_id?: string
  trader_name: string
  ai_model: string
  exchange_id: string
  strategy_id: string
  is_cross_margin: boolean
  show_in_competition: boolean
  scan_interval_minutes: number
  initial_balance?: number
  // 跟单相关
  decision_mode: DecisionMode
  copy_provider_type: CopyTradeProvider
  copy_leader_id: string
  copy_current_positions_once: boolean
  copy_current_positions_request_id: string
  copy_current_positions_selection?: CurrentPositionCopySelection[]
  copy_current_price_filter_enabled: boolean
  copy_current_min_advantage_pct: number
  copy_current_manual_max_disadvantage_pct: number
  copy_current_wait_for_price: boolean
  copy_current_price_wait_hours: number
  current_position_copy?: CopyTradeConfig['current_position_copy']
  copy_ratio: number
  copy_sync_leverage: boolean
  copy_sync_margin_mode: boolean // 同步保证金模式（OKX 区分全仓/逐仓）
  copy_min_trade_warn: number // 纯运营预警阈值，不参与订单最小量判断
  copy_max_trade_warn: number // 最大跟单金额预警（USDT），0=不预警
  copy_catchup_window_seconds: number
  copy_catchup_max_adverse_bps: number
  copy_fixed_leverage: number
  copy_price_tolerance_major_pct: number
  copy_price_tolerance_alt_pct: number
  copy_take_profit_max_wait_seconds: number
  copy_auto_correct_overweight: boolean
  copy_binance_source_mode: BinanceSourceMode
  copy_binance_top_trader_id: string
  // Binance Web 私有接口凭证（仅 copy_provider_type=binance 时使用）
  copy_binance_p20t: string
  copy_binance_csrf_token: string
  // ============================================================
  // 账户保护 / 止损兜底（Copy Guard v5）—— OKX / Binance 数据源生效
  // 所有字段都有合理默认值，用户可在 UI 调整。
  // v3 遗留字段（atr_enabled / reentry_tolerance / 反加仓铁律 /
  // stop_noise_floor / cycle_max_loss）已随 v5 下线。
  // ============================================================
  risk_stop_loss_enabled: boolean // 默认 true：启用账户保护硬止损
  risk_liquidation_guard_enabled: boolean // 独立强平保护
  risk_protection_mode: 'atr_structure' | 'position_margin_pct'
  risk_position_margin_stop_pct: number // 前端百分比，默认80
  risk_stop_max_account_loss_pct: number // 0=继承账户默认值；否则为交易员覆盖百分比
  risk_account_pct: number // 单次尝试风险（前端百分比）
  risk_cycle_loss_budget_pct: number
  risk_portfolio_loss_budget_pct: number
  risk_round_trip_fee_bps: number
  risk_atr_multiplier: number // 默认 2.0
  risk_atr_timeframe: string // 默认 "1h"
  risk_leverage_fallback: boolean // 默认 true：开启仓位初始保证金亏损硬上限
  risk_leverage_max_loss: number // 默认 50%（前端用百分比展示，提交时转 0.5）
  risk_reentry_enabled: boolean // 默认 true：AI guarded 持续观察重入
  risk_reentry_ratio: number // 默认 50%（前端用百分比，提交时转 0.5）
  risk_reentry_decision_mode: 'ai_guarded' | 'legacy_rule' | 'disabled'
  risk_reentry_min_notional: number // 0=使用交易所最小名义
  risk_ai_confidence_threshold: number // 前端百分比
  risk_ai_min_review_seconds: number
  risk_ai_daily_call_limit: number
  risk_ai_lifecycle_call_limit: number
  risk_notification_level: 'important' | 'critical' | 'verbose'
  risk_manual_reentry_enabled: boolean // 废弃兼容字段，始终 false
  risk_policy_version: number
  // 历史兼容字段；实际账户阈值语义由 risk_stop_priority 决定
  risk_stop_mode: 'volatility_priority' | 'account_hard_limit'
  risk_stop_priority: 'volatility_first' | 'account_cap'
  risk_atr_period: number
  risk_atr_cache_max_age_minutes: number
  risk_atr_fallback_pct: number
  risk_trigger_price_type: 'mark' | 'last' | 'index'
  risk_slippage_buffer_bps: number
  risk_liquidation_buffer_atr: number
  risk_min_stop_atr_ratio: number
  risk_max_reentries: number
  risk_reentry_band_atr: number
  risk_reentry_cooldown_seconds: number
  risk_reentry_max_chase_atr: number
  risk_reentry_max_atr_expansion: number
  risk_watch_timeout_minutes: number
  risk_addon_budget_pct: number // deprecated：仅协议兼容，普通跟单加仓不读取
  // v4.1 重入加严
  risk_reentry_min_recovery_atr: number // 默认 0.5：重入最小恢复幅度（ATR 倍数）
  risk_reentry_cooldown_escalation: number // 默认 3：第 N 次重入冷却倍率
  risk_reentry_recovery_escalation: number // 默认 1.5：第 N 次重入恢复幅度倍率
  // v5 可保护性状态机 / 噪音档重入
  risk_unprotectable_action: 'close' | 'follow' // follow=仅警告并持续重试（默认）
  risk_reentry_noise_override: boolean // 默认 false：噪音档（止损距离/ATR<0.3）仍允许重入
}

interface TraderConfigModalProps {
  isOpen: boolean
  onClose: () => void
  traderData?: TraderConfigData | null
  isEditMode?: boolean
  availableModels?: AIModel[]
  availableExchanges?: Exchange[]
  onSave?: (data: CreateTraderRequest) => Promise<void>
}

// Stable defaults keep the initialization effect from resetting the form on
// every render when an embedding page has not supplied its option lists yet.
const EMPTY_MODELS: AIModel[] = []
const EMPTY_EXCHANGES: Exchange[] = []

export function TraderConfigModal({
  isOpen,
  onClose,
  traderData,
  isEditMode = false,
  availableModels = EMPTY_MODELS,
  availableExchanges = EMPTY_EXCHANGES,
  onSave,
}: TraderConfigModalProps) {
  const { language } = useLanguage()
  const [formData, setFormData] = useState<FormState>({
    trader_name: '',
    ai_model: '',
    exchange_id: '',
    strategy_id: '',
    is_cross_margin: true,
    show_in_competition: true,
    scan_interval_minutes: 3,
    decision_mode: 'copy_trade', // 默认跟单模式
    copy_provider_type: 'hyperliquid',
    copy_leader_id: '',
    copy_ratio: 1.0,
    copy_current_positions_once: false,
    copy_current_positions_request_id: '',
    copy_current_positions_selection: undefined,
    copy_current_price_filter_enabled: true,
    copy_current_min_advantage_pct: 0,
    copy_current_manual_max_disadvantage_pct:
      DEFAULT_MANUAL_MAX_DISADVANTAGE_PCT,
    copy_current_wait_for_price: false,
    copy_current_price_wait_hours: DEFAULT_PRICE_WAIT_HOURS,
    current_position_copy: undefined,
    copy_sync_leverage: true,
    copy_sync_margin_mode: true, // 默认同步保证金模式
    copy_min_trade_warn: 12, // 纯运营预警，不参与交易所最小量判断
    copy_max_trade_warn: 0,
    copy_catchup_window_seconds: 60,
    copy_catchup_max_adverse_bps: 20,
    copy_fixed_leverage: 10,
    copy_price_tolerance_major_pct: 0.2,
    copy_price_tolerance_alt_pct: 0.5,
    copy_take_profit_max_wait_seconds: 300,
    copy_auto_correct_overweight: true,
    copy_binance_source_mode: 'copy_management',
    copy_binance_top_trader_id: '',
    copy_binance_p20t: '',
    copy_binance_csrf_token: '',
    // 账户保护 v5 风控默认值（与后端 store.FillRiskDefaults 保持一致）
    risk_stop_loss_enabled: true,
    risk_liquidation_guard_enabled: true,
    risk_protection_mode: 'atr_structure',
    risk_position_margin_stop_pct: 80,
    risk_stop_max_account_loss_pct: 0,
    risk_account_pct: 2,
    risk_cycle_loss_budget_pct: 5,
    risk_portfolio_loss_budget_pct: 8,
    risk_round_trip_fee_bps: 12,
    risk_atr_multiplier: 2.0, // v5.2 抗噪：默认 2.0×ATR
    risk_atr_timeframe: '1h',
    risk_leverage_fallback: true,
    risk_leverage_max_loss: 50, // %（提交时 /100 转 0.5）
    risk_reentry_enabled: true,
    risk_reentry_ratio: 50, // %（提交时 /100 转 0.5）
    risk_reentry_decision_mode: 'ai_guarded',
    risk_reentry_min_notional: 0,
    risk_ai_confidence_threshold: 80,
    risk_ai_min_review_seconds: 300,
    risk_ai_daily_call_limit: 12,
    risk_ai_lifecycle_call_limit: 30,
    risk_notification_level: 'important',
    risk_manual_reentry_enabled: false,
    risk_policy_version: 4,
    risk_stop_mode: 'volatility_priority',
    risk_stop_priority: 'volatility_first',
    risk_atr_period: 14,
    risk_atr_cache_max_age_minutes: 120,
    risk_atr_fallback_pct: 2,
    risk_trigger_price_type: 'mark',
    risk_slippage_buffer_bps: 10,
    risk_liquidation_buffer_atr: 0.5,
    risk_min_stop_atr_ratio: 1.0,
    risk_max_reentries: 2, // v7 AI guarded 最多 2 次
    risk_reentry_band_atr: 0.5,
    risk_reentry_cooldown_seconds: 300, // v4.1：默认冷却 300s
    risk_reentry_max_chase_atr: 0.5,
    risk_reentry_max_atr_expansion: 2,
    risk_watch_timeout_minutes: 4320,
    risk_addon_budget_pct: 15,
    // v4.1 重入加严
    risk_reentry_min_recovery_atr: 0.5,
    risk_reentry_cooldown_escalation: 3,
    risk_reentry_recovery_escalation: 1.5,
    // v5 可保护性状态机 / 噪音档重入
    risk_unprotectable_action: 'follow',
    risk_reentry_noise_override: false,
  })
  const [isSaving, setIsSaving] = useState(false)
  const [guardCapabilities, setGuardCapabilities] =
    useState<CopyGuardCapabilities>()
  useEffect(() => {
    if (!isOpen) return
    let cancelled = false
    setGuardCapabilities(undefined)
    void httpClient
      .get<{ copy_guard_capabilities?: CopyGuardCapabilities }>(
        '/api/copytrade/risk/defaults'
      )
      .then((result) => {
        if (!cancelled)
          setGuardCapabilities(result.data?.copy_guard_capabilities)
      })
      .catch(() => {
        if (!cancelled) setGuardCapabilities(undefined)
      })
    return () => {
      cancelled = true
    }
  }, [isOpen])
  const [loadedLegacyReentry, setLoadedLegacyReentry] = useState(false)
  const [dormantATRProfile, setDormantATRProfile] =
    useState<CopyTradeConfig['atr_profile']>()
  const [strategies, setStrategies] = useState<Strategy[]>([])
  const [isFetchingBalance, setIsFetchingBalance] = useState(false)
  const [balanceFetchError, setBalanceFetchError] = useState<string>('')
  const [sourceHealth, setSourceHealth] =
    useState<CopyTradeSourceHealth | null>(null)

  // Binance 全局凭证状态（仅 provider=binance 时拉取，作为状态展示）
  const [binanceGlobalCreds, setBinanceGlobalCreds] =
    useState<BinanceCredentialsView | null>(null)
  const [showBinanceCredsModal, setShowBinanceCredsModal] = useState(false)
  const [refreshGlobalCredsTick, setRefreshGlobalCredsTick] = useState(0)

  // 拉取 Binance 全局凭证状态（用于顶部状态卡展示）
  // 仅在弹窗打开 + provider=binance 时拉取，避免无谓的请求
  useEffect(() => {
    if (!isOpen || formData.copy_provider_type !== 'binance') return
    let cancelled = false
    api
      .listBinanceCredentials()
      .then((list) => {
        if (cancelled) return
        const def = list.find((c) => c.label === 'default') ?? null
        setBinanceGlobalCreds(def)
      })
      .catch(() => {
        /* 静默：状态卡仅展示用，失败时显示"未配置"即可 */
      })
    return () => {
      cancelled = true
    }
  }, [isOpen, formData.copy_provider_type, refreshGlobalCredsTick])

  // FollowCoin 全局 token 状态与实盘账户查询（仅 provider=followcoin 时使用）
  const [followCoinCreds, setFollowCoinCreds] =
    useState<FollowCoinCredentialsView | null>(null)
  const [followCoinCredsLoaded, setFollowCoinCredsLoaded] = useState(false)
  const [showFollowCoinCredsModal, setShowFollowCoinCredsModal] =
    useState(false)
  const [followCoinUserId, setFollowCoinUserId] = useState('')
  const [followCoinAccounts, setFollowCoinAccounts] = useState<
    FollowCoinAccount[]
  >([])
  const [followCoinQuerying, setFollowCoinQuerying] = useState(false)

  useEffect(() => {
    if (!isOpen || formData.copy_provider_type !== 'followcoin') return
    let cancelled = false
    api
      .getFollowCoinCredentials()
      .then((c) => {
        if (!cancelled) setFollowCoinCreds(c)
      })
      .catch(() => {
        /* 状态卡仅展示用 */
      })
      .finally(() => {
        if (!cancelled) setFollowCoinCredsLoaded(true)
      })
    return () => {
      cancelled = true
    }
  }, [isOpen, formData.copy_provider_type, refreshGlobalCredsTick])

  const queryFollowCoinAccounts = async () => {
    const uid = followCoinUserId.trim()
    if (!/^\d+$/.test(uid)) {
      toast.error('请输入交易员主页 ID（纯数字，如 31535）')
      return
    }
    setFollowCoinQuerying(true)
    try {
      const accounts = await api.listFollowCoinAccounts(uid)
      setFollowCoinAccounts(accounts)
      if (accounts.length === 0) {
        toast.warning('该交易员没有公开的实盘账户')
      } else if (accounts.length === 1) {
        handleInputChange('copy_leader_id', String(accounts[0].api_id))
      }
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '查询失败')
    } finally {
      setFollowCoinQuerying(false)
    }
  }

  // 获取用户的策略列表
  useEffect(() => {
    const fetchStrategies = async () => {
      try {
        const result = await httpClient.get<{ strategies: Strategy[] }>(
          '/api/strategies'
        )
        if (result.success && result.data?.strategies) {
          const strategyList = result.data.strategies
          setStrategies(strategyList)
          // 如果没有选择策略，默认选中激活的策略
          if (!formData.strategy_id && !isEditMode) {
            const activeStrategy = strategyList.find((s) => s.is_active)
            if (activeStrategy) {
              setFormData((prev) => ({
                ...prev,
                strategy_id: activeStrategy.id,
              }))
            } else if (strategyList.length > 0) {
              setFormData((prev) => ({
                ...prev,
                strategy_id: strategyList[0].id,
              }))
            }
          }
        }
      } catch (error) {
        console.error('Failed to fetch strategies:', error)
      }
    }
    if (isOpen) {
      fetchStrategies()
    }
  }, [isOpen])

  // 加载跟单配置（仅加载跟单参数，不覆盖 decision_mode）
  useEffect(() => {
    const fetchCopyTradeConfig = async () => {
      if (!isEditMode || !traderData?.trader_id) return
      setLoadedLegacyReentry(false)
      setDormantATRProfile(undefined)
      setSourceHealth(null)
      try {
        const result = await httpClient.get<CopyTradeConfigResponse>(
          `/api/copytrade/config/${traderData.trader_id}`
        )
        if (result.success && result.data?.config) {
          const cfg = result.data.config
          setSourceHealth(result.data.source_health ?? null)
          setDormantATRProfile(
            cfg.atr_profile ?? {
              trigger_price_type: cfg.risk_trigger_price_type ?? 'mark',
              reentry_enabled: cfg.risk_reentry_enabled ?? true,
              reentry_decision_mode:
                cfg.risk_reentry_decision_mode ?? 'ai_guarded',
              manual_reentry_enabled: false,
              max_reentries: cfg.risk_max_reentries ?? 2,
            }
          )
          setLoadedLegacyReentry(
            cfg.risk_reentry_decision_mode === 'legacy_rule' ||
              cfg.atr_profile?.reentry_decision_mode === 'legacy_rule'
          )
          // 只加载跟单参数，decision_mode 由 traderData 决定
          // 风控字段：后端用比例（如 0.02=2%）存，前端用百分比展示，× 100 转换
          setFormData((prev) => ({
            ...prev,
            copy_provider_type: cfg.provider_type as CopyTradeProvider,
            copy_leader_id:
              cfg.binance_source_mode === 'smart_money' ? '' : cfg.leader_id,
            copy_binance_source_mode:
              cfg.binance_source_mode ?? 'copy_management',
            copy_binance_top_trader_id:
              cfg.binance_top_trader_id ||
              (cfg.binance_source_mode === 'smart_money' ? cfg.leader_id : ''),
            copy_ratio: cfg.copy_ratio,
            copy_current_positions_once:
              cfg.copy_current_positions_once ?? false,
            copy_current_positions_request_id:
              cfg.copy_current_positions_request_id ?? '',
            ...pendingCurrentCopyOptions(cfg),
            current_position_copy: cfg.current_position_copy,
            copy_sync_leverage: cfg.sync_leverage,
            copy_sync_margin_mode: cfg.sync_margin_mode ?? true, // 默认 true
            copy_min_trade_warn: cfg.min_trade_warn ?? 12,
            copy_max_trade_warn: cfg.max_trade_warn ?? 0,
            copy_catchup_window_seconds: cfg.copy_catchup_window_seconds ?? 60,
            copy_catchup_max_adverse_bps:
              cfg.copy_catchup_max_adverse_bps ?? 20,
            copy_fixed_leverage: cfg.copy_fixed_leverage ?? 10,
            copy_price_tolerance_major_pct:
              cfg.copy_price_tolerance_major_pct ?? 0.2,
            copy_price_tolerance_alt_pct:
              cfg.copy_price_tolerance_alt_pct ?? 0.5,
            copy_take_profit_max_wait_seconds:
              cfg.copy_take_profit_max_wait_seconds ?? 300,
            copy_auto_correct_overweight:
              cfg.copy_auto_correct_overweight ?? true,
            copy_binance_p20t: cfg.binance_p20t ?? '',
            copy_binance_csrf_token: cfg.binance_csrf_token ?? '',
            // 风控字段回填（× 100 转百分比展示，与 store.FillRiskDefaults 保持一致）
            risk_stop_loss_enabled: cfg.risk_stop_loss_enabled ?? true,
            risk_liquidation_guard_enabled:
              cfg.risk_liquidation_guard_enabled ?? true,
            risk_protection_mode: cfg.risk_protection_mode ?? 'atr_structure',
            risk_position_margin_stop_pct:
              (cfg.risk_position_margin_stop_pct ?? 0.8) * 100,
            risk_stop_max_account_loss_pct:
              (cfg.risk_stop_max_account_loss_pct ?? 0) * 100,
            risk_account_pct:
              cfg.risk_account_pct != null ? cfg.risk_account_pct * 100 : 2,
            risk_cycle_loss_budget_pct:
              (cfg.risk_cycle_loss_budget_pct ?? 0.05) * 100,
            risk_portfolio_loss_budget_pct:
              (cfg.risk_portfolio_loss_budget_pct ?? 0.08) * 100,
            risk_round_trip_fee_bps: cfg.risk_round_trip_fee_bps ?? 12,
            risk_atr_multiplier: cfg.risk_atr_multiplier ?? 2.0,
            risk_atr_timeframe: cfg.risk_atr_timeframe ?? '1h',
            risk_leverage_fallback: cfg.risk_leverage_fallback ?? true,
            risk_leverage_max_loss:
              cfg.risk_leverage_max_loss != null
                ? cfg.risk_leverage_max_loss * 100
                : 50,
            risk_reentry_enabled: cfg.risk_reentry_enabled ?? true,
            risk_reentry_ratio:
              cfg.risk_reentry_ratio != null
                ? cfg.risk_reentry_ratio * 100
                : 50,
            risk_reentry_decision_mode:
              cfg.risk_reentry_decision_mode ?? 'ai_guarded',
            risk_reentry_min_notional: cfg.risk_reentry_min_notional ?? 0,
            risk_ai_confidence_threshold:
              (cfg.risk_ai_confidence_threshold ?? 0.8) * 100,
            risk_ai_min_review_seconds: cfg.risk_ai_min_review_seconds ?? 300,
            risk_ai_daily_call_limit: cfg.risk_ai_daily_call_limit ?? 12,
            risk_ai_lifecycle_call_limit:
              cfg.risk_ai_lifecycle_call_limit ?? 30,
            risk_notification_level: cfg.risk_notification_level ?? 'important',
            risk_manual_reentry_enabled: false,
            // `|| 4` 而非 `?? 4`：0 是旧版 API 对非 OKX 数据源剥离
            // risk_policy_version 留下的哨兵值，不是用户选择。本表单只能
            // 编辑 v4+（v5）策略，加载时把 0 归一为 4，否则存量币安配置
            // 会陷入"面板可见但参数区隐藏、保存永续 0、止损永不激活"的
            // 自锁状态（激活仍需用户显式保存，opt-in 语义不变）。
            risk_policy_version: cfg.risk_policy_version || 4,
            risk_stop_mode: cfg.risk_stop_mode ?? 'volatility_priority',
            risk_stop_priority: cfg.risk_stop_priority ?? 'volatility_first',
            risk_atr_period: cfg.risk_atr_period ?? 14,
            risk_atr_cache_max_age_minutes:
              cfg.risk_atr_cache_max_age_minutes ?? 120,
            risk_atr_fallback_pct: (cfg.risk_atr_fallback_pct ?? 0.02) * 100,
            risk_trigger_price_type: cfg.risk_trigger_price_type ?? 'mark',
            risk_slippage_buffer_bps: cfg.risk_slippage_buffer_bps ?? 10,
            risk_liquidation_buffer_atr: cfg.risk_liquidation_buffer_atr ?? 0.5,
            risk_min_stop_atr_ratio: cfg.risk_min_stop_atr_ratio ?? 1.0,
            risk_max_reentries: cfg.risk_max_reentries ?? 2,
            risk_reentry_band_atr: cfg.risk_reentry_band_atr ?? 0.5,
            risk_reentry_cooldown_seconds:
              cfg.risk_reentry_cooldown_seconds ?? 300,
            risk_reentry_max_chase_atr: cfg.risk_reentry_max_chase_atr ?? 0.5,
            risk_reentry_max_atr_expansion:
              cfg.risk_reentry_max_atr_expansion ?? 2,
            risk_watch_timeout_minutes: cfg.risk_watch_timeout_minutes ?? 4320,
            risk_addon_budget_pct:
              cfg.risk_addon_budget_pct != null && cfg.risk_addon_budget_pct > 0
                ? cfg.risk_addon_budget_pct * 100
                : 15,
            // v4.1 重入加严
            risk_reentry_min_recovery_atr:
              cfg.risk_reentry_min_recovery_atr ?? 0.5,
            risk_reentry_cooldown_escalation:
              cfg.risk_reentry_cooldown_escalation ?? 3,
            risk_reentry_recovery_escalation:
              cfg.risk_reentry_recovery_escalation ?? 1.5,
            // v5 可保护性状态机 / 噪音档重入
            risk_unprotectable_action: 'follow',
            risk_reentry_noise_override:
              cfg.risk_reentry_noise_override ?? false,
          }))
        }
      } catch (error) {
        // 没有跟单配置，保持当前状态
        setLoadedLegacyReentry(false)
        setDormantATRProfile(undefined)
        setSourceHealth(null)
        console.log('No copy trade config found')
      }
    }
    if (isOpen && isEditMode) {
      fetchCopyTradeConfig()
    }
  }, [isOpen, isEditMode, traderData?.trader_id])

  // 新建交易员始终读取后端统一默认值；前端常量只负责接口不可达时的安全占位。
  useEffect(() => {
    if (!isOpen || isEditMode) return
    let cancelled = false
    void httpClient
      .get<{
        defaults_version: number
        defaults: CopyTradeConfig
      }>('/api/copytrade/risk/defaults')
      .then((result) => {
        const cfg = result.data?.defaults
        if (!result.success || !cfg || cancelled) return
        setDormantATRProfile(
          cfg.atr_profile ?? {
            trigger_price_type: cfg.risk_trigger_price_type ?? 'mark',
            reentry_enabled: cfg.risk_reentry_enabled ?? true,
            reentry_decision_mode:
              cfg.risk_reentry_decision_mode ?? 'ai_guarded',
            manual_reentry_enabled: false,
            max_reentries: cfg.risk_max_reentries ?? 2,
          }
        )
        setFormData((prev) => ({
          ...prev,
          risk_stop_loss_enabled: cfg.risk_stop_loss_enabled ?? true,
          risk_liquidation_guard_enabled:
            cfg.risk_liquidation_guard_enabled ?? true,
          risk_protection_mode: cfg.risk_protection_mode ?? 'atr_structure',
          risk_position_margin_stop_pct:
            (cfg.risk_position_margin_stop_pct ?? 0.8) * 100,
          risk_stop_max_account_loss_pct:
            (cfg.risk_stop_max_account_loss_pct ?? 0) * 100,
          copy_catchup_window_seconds: cfg.copy_catchup_window_seconds ?? 60,
          copy_catchup_max_adverse_bps: cfg.copy_catchup_max_adverse_bps ?? 20,
          copy_fixed_leverage: cfg.copy_fixed_leverage ?? 10,
          copy_price_tolerance_major_pct:
            cfg.copy_price_tolerance_major_pct ?? 0.2,
          copy_price_tolerance_alt_pct: cfg.copy_price_tolerance_alt_pct ?? 0.5,
          copy_take_profit_max_wait_seconds:
            cfg.copy_take_profit_max_wait_seconds ?? 300,
          copy_auto_correct_overweight:
            cfg.copy_auto_correct_overweight ?? true,
          risk_stop_priority: cfg.risk_stop_priority ?? 'volatility_first',
          risk_account_pct: (cfg.risk_account_pct ?? 0.02) * 100,
          risk_cycle_loss_budget_pct:
            (cfg.risk_cycle_loss_budget_pct ?? 0.05) * 100,
          risk_portfolio_loss_budget_pct:
            (cfg.risk_portfolio_loss_budget_pct ?? 0.08) * 100,
          risk_round_trip_fee_bps: cfg.risk_round_trip_fee_bps ?? 12,
          risk_atr_multiplier: cfg.risk_atr_multiplier ?? 2,
          risk_atr_timeframe: cfg.risk_atr_timeframe ?? '1h',
          risk_reentry_enabled: cfg.risk_reentry_enabled ?? true,
          risk_reentry_ratio: (cfg.risk_reentry_ratio ?? 0.5) * 100,
          risk_reentry_decision_mode:
            cfg.risk_reentry_decision_mode ?? 'ai_guarded',
          risk_reentry_min_notional: cfg.risk_reentry_min_notional ?? 0,
          risk_ai_confidence_threshold:
            (cfg.risk_ai_confidence_threshold ?? 0.8) * 100,
          risk_ai_min_review_seconds: cfg.risk_ai_min_review_seconds ?? 300,
          risk_ai_daily_call_limit: cfg.risk_ai_daily_call_limit ?? 12,
          risk_ai_lifecycle_call_limit: cfg.risk_ai_lifecycle_call_limit ?? 30,
          risk_notification_level: cfg.risk_notification_level ?? 'important',
          risk_manual_reentry_enabled: false,
          risk_policy_version: cfg.risk_policy_version ?? 4,
          risk_atr_period: cfg.risk_atr_period ?? 14,
          risk_trigger_price_type: cfg.risk_trigger_price_type ?? 'mark',
          risk_slippage_buffer_bps: cfg.risk_slippage_buffer_bps ?? 10,
          risk_max_reentries: cfg.risk_max_reentries ?? 2,
          risk_reentry_cooldown_seconds:
            cfg.risk_reentry_cooldown_seconds ?? 300,
          risk_watch_timeout_minutes: cfg.risk_watch_timeout_minutes ?? 4320,
          risk_addon_budget_pct: (cfg.risk_addon_budget_pct ?? 0.15) * 100,
          risk_unprotectable_action: 'follow',
        }))
      })
    return () => {
      cancelled = true
    }
  }, [isOpen, isEditMode])

  useEffect(() => {
    if (traderData) {
      setFormData((prev) => ({
        ...prev,
        ...traderData,
        strategy_id: traderData.strategy_id || '',
        // Keep decision_mode from traderData if exists, otherwise keep prev value
        decision_mode:
          traderData.decision_mode || prev.decision_mode || 'copy_trade',
      }))
    } else if (!isEditMode) {
      setLoadedLegacyReentry(false)
      setDormantATRProfile({
        trigger_price_type: 'mark',
        reentry_enabled: true,
        reentry_decision_mode: 'ai_guarded',
        manual_reentry_enabled: false,
        max_reentries: 2,
      })
      setSourceHealth(null)
      setFormData({
        trader_name: '',
        ai_model: availableModels[0]?.id || '',
        exchange_id: availableExchanges[0]?.id || '',
        strategy_id: '',
        is_cross_margin: true,
        show_in_competition: true,
        scan_interval_minutes: 3,
        decision_mode: 'copy_trade', // 默认跟单模式
        copy_provider_type: 'hyperliquid',
        copy_leader_id: '',
        copy_ratio: 1.0,
        copy_current_positions_once: false,
        copy_current_positions_request_id: '',
        copy_current_positions_selection: undefined,
        copy_current_price_filter_enabled: true,
        copy_current_min_advantage_pct: 0,
        copy_current_manual_max_disadvantage_pct:
          DEFAULT_MANUAL_MAX_DISADVANTAGE_PCT,
        copy_current_wait_for_price: false,
        copy_current_price_wait_hours: DEFAULT_PRICE_WAIT_HOURS,
        current_position_copy: undefined,
        copy_sync_leverage: true,
        copy_sync_margin_mode: true, // 默认同步保证金模式
        copy_min_trade_warn: 12,
        copy_max_trade_warn: 0,
        copy_catchup_window_seconds: 60,
        copy_catchup_max_adverse_bps: 20,
        copy_fixed_leverage: 10,
        copy_price_tolerance_major_pct: 0.2,
        copy_price_tolerance_alt_pct: 0.5,
        copy_take_profit_max_wait_seconds: 300,
        copy_auto_correct_overweight: true,
        copy_binance_source_mode: 'copy_management',
        copy_binance_top_trader_id: '',
        copy_binance_p20t: '',
        copy_binance_csrf_token: '',
        // 风控默认值（与 useState 初始值保持一致）
        risk_stop_loss_enabled: true,
        risk_liquidation_guard_enabled: true,
        risk_protection_mode: 'atr_structure',
        risk_position_margin_stop_pct: 80,
        risk_stop_max_account_loss_pct: 0,
        risk_account_pct: 2,
        risk_cycle_loss_budget_pct: 5,
        risk_portfolio_loss_budget_pct: 8,
        risk_round_trip_fee_bps: 12,
        risk_atr_multiplier: 2.0,
        risk_atr_timeframe: '1h',
        risk_leverage_fallback: true,
        risk_leverage_max_loss: 50,
        risk_reentry_enabled: true,
        risk_reentry_ratio: 50,
        risk_reentry_decision_mode: 'ai_guarded',
        risk_reentry_min_notional: 0,
        risk_ai_confidence_threshold: 80,
        risk_ai_min_review_seconds: 300,
        risk_ai_daily_call_limit: 12,
        risk_ai_lifecycle_call_limit: 30,
        risk_notification_level: 'important',
        risk_manual_reentry_enabled: false,
        risk_policy_version: 4,
        risk_stop_mode: 'volatility_priority',
        risk_stop_priority: 'volatility_first',
        risk_atr_period: 14,
        risk_atr_cache_max_age_minutes: 120,
        risk_atr_fallback_pct: 2,
        risk_trigger_price_type: 'mark',
        risk_slippage_buffer_bps: 10,
        risk_liquidation_buffer_atr: 0.5,
        risk_min_stop_atr_ratio: 1.0,
        risk_max_reentries: 2,
        risk_reentry_band_atr: 0.5,
        risk_reentry_cooldown_seconds: 300,
        risk_reentry_max_chase_atr: 0.5,
        risk_reentry_max_atr_expansion: 2,
        risk_watch_timeout_minutes: 4320,
        risk_addon_budget_pct: 15,
        risk_reentry_min_recovery_atr: 0.5,
        risk_reentry_cooldown_escalation: 3,
        risk_reentry_recovery_escalation: 1.5,
        risk_unprotectable_action: 'follow',
        risk_reentry_noise_override: false,
      })
    }
  }, [traderData, isEditMode, availableModels, availableExchanges])

  if (!isOpen) return null

  const handleInputChange = (field: keyof FormState, value: any) => {
    if (
      field === 'copy_provider_type' ||
      field === 'copy_binance_source_mode' ||
      field === 'copy_binance_top_trader_id'
    ) {
      // 表单中的来源身份已偏离已加载配置，避免继续展示旧来源的健康状态。
      setSourceHealth(null)
    }
    setFormData((prev) => ({
      ...prev,
      [field]: value,
      ...([
        'copy_provider_type',
        'copy_leader_id',
        'exchange_id',
        'decision_mode',
      ].includes(field) && prev[field] !== value
        ? {
            copy_current_positions_once: false,
            copy_current_positions_request_id: '',
            copy_current_positions_selection: undefined,
          }
        : {}),
    }))
  }

  const handleFetchCurrentBalance = async () => {
    if (!isEditMode || !traderData?.trader_id) {
      setBalanceFetchError('只有在编辑模式下才能获取当前余额')
      return
    }

    setIsFetchingBalance(true)
    setBalanceFetchError('')

    try {
      const result = await httpClient.get<{
        total_equity?: number
        balance?: number
      }>(`/api/account?trader_id=${traderData.trader_id}`)

      if (result.success && result.data) {
        const currentBalance =
          result.data.total_equity || result.data.balance || 0
        setFormData((prev) => ({ ...prev, initial_balance: currentBalance }))
        toast.success('已获取当前余额')
      } else {
        throw new Error(result.message || '获取余额失败')
      }
    } catch (error) {
      console.error('获取余额失败:', error)
      setBalanceFetchError('获取余额失败，请检查网络连接')
    } finally {
      setIsFetchingBalance(false)
    }
  }

  const handleSave = async () => {
    if (!onSave) return

    // v7：单次/周期/组合预算逐级放宽；高风险值必须显式确认。
    // Copy Guard 风控对 OKX 与 Binance 领航员数据源生效
    const isCopyGuardEnabled =
      formData.decision_mode === 'copy_trade' &&
      copyGuardCapableProvider(formData.copy_provider_type) &&
      formData.risk_policy_version >= 4
    const isFixedPositionMargin =
      isCopyGuardEnabled &&
      formData.risk_protection_mode === 'position_margin_pct'
    if (
      formData.risk_protection_mode === 'position_margin_pct' &&
      !fixedModeSupported(guardCapabilities)
    ) {
      window.alert(
        '后端尚未确认支持修订版固定止损，请先核对运行程序版本。现有跟单不受影响。'
      )
      return
    }
    let highRiskConfirmed = false
    let extremeRiskConfirmValue: number | undefined
    let stopExtremeRiskConfirmValue: number | undefined
    if (
      isCopyGuardEnabled &&
      !isFixedPositionMargin &&
      !(
        formData.risk_account_pct >= 0.1 &&
        formData.risk_account_pct <= formData.risk_cycle_loss_budget_pct &&
        formData.risk_cycle_loss_budget_pct <=
          formData.risk_portfolio_loss_budget_pct &&
        formData.risk_portfolio_loss_budget_pct <= 20
      )
    ) {
      window.alert(
        '风险预算必须满足：0.1% ≤ 单次风险 ≤ 周期风险 ≤ 组合风险 ≤ 20%'
      )
      return
    }
    if (
      isCopyGuardEnabled &&
      !isFixedPositionMargin &&
      formData.risk_account_pct > 8
    ) {
      const typed = window.prompt(
        `单次风险 ${formData.risk_account_pct.toFixed(2)}% 属于极高风险。请输入该百分比数值确认：`
      )
      if (typed === null || Number(typed) !== formData.risk_account_pct) {
        return
      }
      extremeRiskConfirmValue = Number(typed)
    }
    if (
      isCopyGuardEnabled &&
      !isFixedPositionMargin &&
      formData.risk_account_pct > 4 &&
      formData.risk_account_pct <= 8 &&
      !window.confirm(
        `单次尝试风险为 ${formData.risk_account_pct.toFixed(2)}%，高于推荐上限。确认仍要保存吗？`
      )
    ) {
      return
    }
    if (
      isCopyGuardEnabled &&
      !isFixedPositionMargin &&
      formData.risk_account_pct > 4
    ) {
      highRiskConfirmed = true
    }
    if (
      isCopyGuardEnabled &&
      !isFixedPositionMargin &&
      (formData.risk_stop_max_account_loss_pct < 0 ||
        (formData.risk_stop_max_account_loss_pct > 0 &&
          formData.risk_stop_max_account_loss_pct < 0.1) ||
        formData.risk_stop_max_account_loss_pct > 30)
    ) {
      window.alert('单仓最大账户亏损必须为 0（继承）或 0.1%～30%')
      return
    }
    if (
      isCopyGuardEnabled &&
      !isFixedPositionMargin &&
      formData.risk_stop_priority === 'account_cap' &&
      formData.risk_stop_max_account_loss_pct > 10
    ) {
      const typed = window.prompt(
        `单仓最大账户亏损 ${formData.risk_stop_max_account_loss_pct.toFixed(2)}% 超过默认 10%。请输入该百分比数值确认：`
      )
      if (
        typed === null ||
        Number(typed) !== formData.risk_stop_max_account_loss_pct
      ) {
        return
      }
      highRiskConfirmed = true
      stopExtremeRiskConfirmValue = Number(typed)
    }
    if (
      isFixedPositionMargin &&
      (!Number.isFinite(formData.risk_position_margin_stop_pct) ||
        formData.risk_position_margin_stop_pct < 1 ||
        formData.risk_position_margin_stop_pct > 99)
    ) {
      window.alert('首仓保证金止损比例必须为 1%～99%')
      return
    }

    let normalizedTopTraderID: string | null = null
    if (formData.decision_mode === 'copy_trade') {
      const isSmartMoney =
        formData.copy_provider_type === 'binance' &&
        formData.copy_binance_source_mode === 'smart_money'
      if (isSmartMoney) {
        normalizedTopTraderID = normalizeTopTraderID(
          formData.copy_binance_top_trader_id
        )
        if (!normalizedTopTraderID) {
          window.alert(
            '公开领航员模式必须填写有效的 Smart Money 主页 URL 或 19 位纯数字 topTraderId'
          )
          return
        }
      } else if (!formData.copy_leader_id.trim()) {
        // 旧逻辑在 leader_id 为空时静默不带 copy_config，会保存出半成品配置。
        window.alert(
          formData.copy_provider_type === 'followcoin'
            ? '请先输入交易员主页 ID 并查询，然后选择要跟的实盘账户'
            : '跟单模式必须填写领航员 ID / 地址'
        )
        return
      }
      // M19：Binance 数据源必须至少有一份可用凭证（全局共享凭证，或本交易员
      // 的降级凭证 p20t+csrftoken 齐全），否则保存出的配置启动后必然认证失败。
      if (
        formData.copy_provider_type === 'binance' &&
        !binanceGlobalCreds &&
        !(
          formData.copy_binance_p20t.trim() &&
          formData.copy_binance_csrf_token.trim()
        )
      ) {
        window.alert(
          'Binance 数据源缺少登录凭证：请先在「Binance 共享凭证」中配置全局凭证后再保存'
        )
        return
      }
      // FollowCoin 必须先配置全局 token，否则后端无法校验所选实盘账户。
      if (formData.copy_provider_type === 'followcoin' && !followCoinCreds) {
        window.alert(
          'FollowCoin 数据源缺少 token：请先点击「管理凭证」配置 FollowCoin token 后再保存'
        )
        return
      }
      if (
        currentPositionCopySupported(formData.copy_provider_type) &&
        formData.copy_current_positions_once
      ) {
        if (!formData.copy_current_positions_selection?.length) {
          window.alert(
            '已开启「复制领航员当前仓位」：请等待仓位预览加载，并至少勾选一个要复制的仓位（或关闭该选项）'
          )
          return
        }
        const pct = formData.copy_current_min_advantage_pct
        if (!Number.isFinite(pct) || pct < -20 || pct > 50) {
          window.alert('最低价格优势须在 -20% 到 50% 之间')
          return
        }
        const manualPct = formData.copy_current_manual_max_disadvantage_pct
        if (!Number.isFinite(manualPct) || manualPct < 0 || manualPct > 20) {
          window.alert('手选最大劣势须在 0% 到 20% 之间')
          return
        }
        const waitHours = formData.copy_current_price_wait_hours
        if (
          formData.copy_current_wait_for_price &&
          (!Number.isFinite(waitHours) ||
            waitHours < PRICE_WAIT_HOURS_MIN ||
            waitHours > PRICE_WAIT_HOURS_MAX)
        ) {
          window.alert(
            `等待价格达标的最长时间须在 ${PRICE_WAIT_HOURS_MIN} 到 ${PRICE_WAIT_HOURS_MAX} 小时之间`
          )
          return
        }
      }
      // M18：跟单金额阈值合法性（max=0 表示不预警，允许）
      if (
        formData.copy_min_trade_warn < 0 ||
        formData.copy_max_trade_warn < 0 ||
        (formData.copy_max_trade_warn > 0 &&
          formData.copy_max_trade_warn < formData.copy_min_trade_warn)
      ) {
        window.alert(
          '跟单金额阈值无效：最小金额不能为负，最大金额须为 0（不预警）或不小于最小金额'
        )
        return
      }
      if (
        !Number.isInteger(formData.copy_fixed_leverage) ||
        formData.copy_fixed_leverage < 1 ||
        formData.copy_fixed_leverage > 50
      ) {
        window.alert('固定跟单杠杆须为 1 到 50 之间的整数')
        return
      }
    }

    setIsSaving(true)
    try {
      // Debug: log decision_mode before save
      console.log(
        '🔧 [DEBUG] Saving trader with decision_mode:',
        formData.decision_mode
      )

      const saveData: CreateTraderRequest = {
        name: formData.trader_name,
        ai_model_id: formData.ai_model,
        exchange_id: formData.exchange_id,
        strategy_id: formData.strategy_id,
        is_cross_margin: formData.is_cross_margin,
        show_in_competition: formData.show_in_competition,
        scan_interval_minutes: formData.scan_interval_minutes,
        decision_mode: formData.decision_mode || 'copy_trade', // 默认跟单模式
      }

      // 只在编辑模式时包含initial_balance
      if (isEditMode && formData.initial_balance !== undefined) {
        saveData.initial_balance = formData.initial_balance
      }

      // 如果是跟单模式，包含跟单配置。Smart Money 使用独立 topTraderId，
      // 绝不与已跟单模式的 portfolioId 混用。
      if (formData.decision_mode === 'copy_trade') {
        const isSmartMoney =
          formData.copy_provider_type === 'binance' &&
          formData.copy_binance_source_mode === 'smart_money'
        const leaderID = isSmartMoney
          ? normalizedTopTraderID!
          : formData.copy_leader_id.trim()
        const currentCopyOnce =
          currentPositionCopySupported(formData.copy_provider_type) &&
          formData.copy_current_positions_once
        saveData.copy_config = {
          provider_type: formData.copy_provider_type,
          leader_id: leaderID,
          copy_ratio: formData.copy_ratio,
          copy_current_positions_once: currentCopyOnce,
          copy_current_positions_request_id:
            formData.copy_current_positions_request_id,
          ...(currentCopyOnce
            ? {
                copy_current_positions_selection:
                  formData.copy_current_positions_selection,
                copy_current_price_filter_enabled:
                  formData.copy_current_price_filter_enabled,
                copy_current_min_advantage_pct:
                  formData.copy_current_min_advantage_pct,
                copy_current_manual_max_disadvantage_pct:
                  formData.copy_current_manual_max_disadvantage_pct,
                copy_current_wait_for_price:
                  formData.copy_current_wait_for_price,
                copy_current_price_wait_hours:
                  formData.copy_current_price_wait_hours,
              }
            : {}),
          sync_leverage: formData.copy_sync_leverage,
          sync_margin_mode: formData.copy_sync_margin_mode, // 同步保证金模式（仅 OKX 生效）
          min_trade_warn: formData.copy_min_trade_warn,
          max_trade_warn: formData.copy_max_trade_warn,
          copy_catchup_window_seconds: formData.copy_catchup_window_seconds,
          copy_catchup_max_adverse_bps: formData.copy_catchup_max_adverse_bps,
          copy_fixed_leverage: formData.copy_fixed_leverage,
          copy_price_tolerance_major_pct:
            formData.copy_price_tolerance_major_pct,
          copy_price_tolerance_alt_pct: formData.copy_price_tolerance_alt_pct,
          copy_take_profit_max_wait_seconds:
            formData.copy_take_profit_max_wait_seconds,
          copy_auto_correct_overweight: formData.copy_auto_correct_overweight,
        }
        // 账户保护 v5 风控（Copy Guard）支持 OKX 与 Binance 领航员数据源：
        // 不支持的数据源（Hyperliquid）不携带任何 risk_* 字段（含
        // risk_policy_version），否则后端 "v4 only for OKX/Binance" 校验会拒绝保存。
        if (copyGuardCapableProvider(formData.copy_provider_type)) {
          Object.assign(saveData.copy_config, {
            atr_profile_patch:
              formData.risk_protection_mode === 'atr_structure'
                ? atrProfileFromForm(formData)
                : undefined,
            // 前端展示百分比 → 后端存比例，× 0.01 转换
            risk_stop_loss_enabled: formData.risk_stop_loss_enabled,
            risk_liquidation_guard_enabled:
              formData.risk_liquidation_guard_enabled,
            risk_protection_mode: formData.risk_protection_mode,
            risk_position_margin_stop_pct:
              formData.risk_position_margin_stop_pct / 100,
            risk_stop_max_account_loss_pct:
              formData.risk_stop_max_account_loss_pct / 100,
            risk_account_pct: formData.risk_account_pct / 100,
            risk_cycle_loss_budget_pct:
              formData.risk_cycle_loss_budget_pct / 100,
            risk_portfolio_loss_budget_pct:
              formData.risk_portfolio_loss_budget_pct / 100,
            risk_round_trip_fee_bps: formData.risk_round_trip_fee_bps,
            risk_atr_multiplier: formData.risk_atr_multiplier,
            risk_atr_timeframe: formData.risk_atr_timeframe,
            risk_leverage_fallback: formData.risk_leverage_fallback,
            risk_leverage_max_loss: formData.risk_leverage_max_loss / 100,
            risk_reentry_enabled: isFixedPositionMargin
              ? false
              : formData.risk_reentry_enabled,
            risk_reentry_ratio: formData.risk_reentry_ratio / 100,
            risk_reentry_decision_mode: isFixedPositionMargin
              ? 'disabled'
              : formData.risk_reentry_decision_mode,
            risk_reentry_min_notional: formData.risk_reentry_min_notional,
            risk_ai_confidence_threshold:
              formData.risk_ai_confidence_threshold / 100,
            risk_ai_min_review_seconds: formData.risk_ai_min_review_seconds,
            risk_ai_daily_call_limit: formData.risk_ai_daily_call_limit,
            risk_ai_lifecycle_call_limit: formData.risk_ai_lifecycle_call_limit,
            risk_notification_level: formData.risk_notification_level,
            risk_manual_reentry_enabled: false,
            risk_policy_version: formData.risk_policy_version,
            risk_stop_mode: formData.risk_stop_mode,
            risk_stop_priority: formData.risk_stop_priority,
            risk_atr_period: formData.risk_atr_period,
            risk_atr_cache_max_age_minutes:
              formData.risk_atr_cache_max_age_minutes,
            risk_atr_fallback_pct: formData.risk_atr_fallback_pct / 100,
            risk_trigger_price_type: isFixedPositionMargin
              ? 'mark'
              : formData.risk_trigger_price_type,
            risk_slippage_buffer_bps: formData.risk_slippage_buffer_bps,
            risk_liquidation_buffer_atr: formData.risk_liquidation_buffer_atr,
            risk_min_stop_atr_ratio: formData.risk_min_stop_atr_ratio,
            risk_max_reentries: isFixedPositionMargin
              ? 0
              : formData.risk_max_reentries,
            risk_reentry_band_atr: formData.risk_reentry_band_atr,
            risk_reentry_cooldown_seconds:
              formData.risk_reentry_cooldown_seconds,
            risk_reentry_max_chase_atr: formData.risk_reentry_max_chase_atr,
            risk_reentry_max_atr_expansion:
              formData.risk_reentry_max_atr_expansion,
            risk_watch_timeout_minutes: formData.risk_watch_timeout_minutes,
            // risk_migration_confirmed 是后端的 v3→v4 升级书签，不是用户设置。
            // 表单里没有对应控件，之前却把 `cfg.risk_migration_confirmed ?? false`
            // 原样回传：GET 未返回该字段时会把书签改写成 false。省略字段后后端
            // 沿用已存值。
            risk_high_risk_confirmed: highRiskConfirmed,
            risk_extreme_risk_confirm_value: extremeRiskConfirmValue,
            risk_stop_extreme_confirm_value: stopExtremeRiskConfirmValue,
            // v4.1 重入加严
            risk_reentry_min_recovery_atr:
              formData.risk_reentry_min_recovery_atr,
            risk_reentry_cooldown_escalation:
              formData.risk_reentry_cooldown_escalation,
            risk_reentry_recovery_escalation:
              formData.risk_reentry_recovery_escalation,
            // v5 可保护性状态机 / 噪音档重入
            risk_unprotectable_disposition: 'warn',
            risk_unprotectable_action: 'follow',
            risk_reentry_noise_override: formData.risk_reentry_noise_override,
          })
        }
        // Binance 数据源额外携带 Web 私有接口凭证
        if (formData.copy_provider_type === 'binance') {
          saveData.copy_config.binance_source_mode =
            formData.copy_binance_source_mode
          saveData.copy_config.binance_top_trader_id = isSmartMoney
            ? normalizedTopTraderID!
            : undefined
          saveData.copy_config.binance_p20t = formData.copy_binance_p20t.trim()
          saveData.copy_config.binance_csrf_token =
            formData.copy_binance_csrf_token.trim()
        }
      }

      if (
        saveData.copy_config?.risk_protection_mode === 'position_margin_pct'
      ) {
        const response = await httpClient.get<{
          copy_guard_capabilities?: CopyGuardCapabilities
        }>('/api/copytrade/risk/defaults')
        if (!fixedModeSupported(response.data?.copy_guard_capabilities)) {
          toast.error('后端当前不支持实盘固定止损，请核验运行版本后再保存。')
          throw new Error(
            '后端当前不支持实盘固定止损，请核验运行版本后再保存。'
          )
        }
      }
      await toast.promise(onSave(saveData), {
        loading: '正在保存…',
        success: '保存成功',
        error: '保存失败',
      })

      onClose()
    } catch (error) {
      console.error('保存失败:', error)
    } finally {
      setIsSaving(false)
    }
  }

  const selectedStrategy = strategies.find((s) => s.id === formData.strategy_id)

  // M17：跟单运行中禁止切换数据源 / Binance 领航员模式。运行中的引擎按旧来源
  // 持有 seenFills、仓位映射与 Copy Guard 周期，热切换来源身份会产生孤儿映射
  // 与误信号；必须先停止跟单再改。
  const sourceSwitchLocked = isEditMode && !!traderData?.is_running
  // Backend proportionalGuardsApply excludes Binance: these settings are no-ops there.
  const binanceGuardsNotApplicable = formData.copy_provider_type === 'binance'
  const showAtrStructureRiskControls =
    formData.risk_policy_version >= 4 &&
    formData.risk_protection_mode === 'atr_structure'
  const reentryControlsEnabled = false
  const atrStructureVisibilityClass =
    formData.risk_protection_mode === 'position_margin_pct' ? 'hidden' : ''

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black bg-opacity-50 backdrop-blur-sm p-4 overflow-y-auto">
      <div
        className="bg-[#1E2329] border border-[#2B3139] rounded-xl shadow-2xl max-w-2xl w-full my-8"
        style={{ maxHeight: 'calc(100vh - 4rem)' }}
        onClick={(e) => e.stopPropagation()}
      >
        {/* Header */}
        <div className="flex items-center justify-between p-6 border-b border-[#2B3139] bg-gradient-to-r from-[#1E2329] to-[#252B35] sticky top-0 z-10 rounded-t-xl">
          <div className="flex items-center gap-3">
            <div className="w-10 h-10 rounded-lg bg-gradient-to-br from-[#F0B90B] to-[#E1A706] flex items-center justify-center text-black">
              {isEditMode ? (
                <Pencil className="w-5 h-5" />
              ) : (
                <Plus className="w-5 h-5" />
              )}
            </div>
            <div>
              <h2 className="text-xl font-bold text-[#EAECEF]">
                {isEditMode ? '修改交易员' : '创建交易员'}
              </h2>
              <p className="text-sm text-[#848E9C] mt-1">
                {isEditMode ? '修改交易员配置' : '选择策略并配置基础参数'}
              </p>
            </div>
          </div>
          <button
            onClick={onClose}
            className="w-8 h-8 rounded-lg text-[#848E9C] hover:text-[#EAECEF] hover:bg-[#2B3139] transition-colors flex items-center justify-center"
          >
            <IconX className="w-4 h-4" />
          </button>
        </div>

        {/* Content */}
        <div
          className="p-6 space-y-6 overflow-y-auto"
          style={{ maxHeight: 'calc(100vh - 16rem)' }}
        >
          {/* Basic Info */}
          <div className="bg-[#0B0E11] border border-[#2B3139] rounded-lg p-5">
            <h3 className="text-lg font-semibold text-[#EAECEF] mb-5 flex items-center gap-2">
              <span className="text-[#F0B90B]">1</span> 基础配置
            </h3>
            <div className="space-y-4">
              <div>
                <label className="text-sm text-[#EAECEF] block mb-2">
                  交易员名称 <span className="text-red-500">*</span>
                </label>
                <input
                  type="text"
                  value={formData.trader_name}
                  onChange={(e) =>
                    handleInputChange('trader_name', e.target.value)
                  }
                  className="w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] focus:border-[#F0B90B] focus:outline-none"
                  placeholder="请输入交易员名称"
                />
              </div>
              <div className="grid grid-cols-2 gap-4">
                <div>
                  <label className="text-sm text-[#EAECEF] block mb-2">
                    AI模型 <span className="text-red-500">*</span>
                  </label>
                  <select
                    value={formData.ai_model}
                    onChange={(e) =>
                      handleInputChange('ai_model', e.target.value)
                    }
                    className="w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] focus:border-[#F0B90B] focus:outline-none"
                  >
                    {availableModels.map((model) => (
                      <option key={model.id} value={model.id}>
                        {getShortName(model.name || model.id).toUpperCase()}
                      </option>
                    ))}
                  </select>
                </div>
                <div>
                  <label className="text-sm text-[#EAECEF] block mb-2">
                    交易所 <span className="text-red-500">*</span>
                  </label>
                  <select
                    value={formData.exchange_id}
                    onChange={(e) =>
                      handleInputChange('exchange_id', e.target.value)
                    }
                    className="w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] focus:border-[#F0B90B] focus:outline-none"
                  >
                    {availableExchanges.map((exchange) => (
                      <option key={exchange.id} value={exchange.id}>
                        {getShortName(
                          exchange.name || exchange.exchange_type || exchange.id
                        ).toUpperCase()}
                        {exchange.account_name
                          ? ` - ${exchange.account_name}`
                          : ''}
                      </option>
                    ))}
                  </select>
                  {/* Exchange Registration Link */}
                  {formData.exchange_id &&
                    (() => {
                      // Find the selected exchange to get its type
                      const selectedExchange = availableExchanges.find(
                        (e) => e.id === formData.exchange_id
                      )
                      const exchangeType =
                        selectedExchange?.exchange_type?.toLowerCase() || ''
                      const regLink = EXCHANGE_REGISTRATION_LINKS[exchangeType]
                      if (!regLink) return null
                      return (
                        <a
                          href={regLink.url}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="mt-2 inline-flex items-center gap-1.5 text-xs text-[#848E9C] hover:text-[#F0B90B] transition-colors"
                        >
                          <UserPlus className="w-3.5 h-3.5" />
                          <span>还没有交易所账号？点击注册</span>
                          {regLink.hasReferral && (
                            <span className="px-1.5 py-0.5 bg-[#F0B90B]/10 text-[#F0B90B] rounded text-[10px]">
                              折扣优惠
                            </span>
                          )}
                          <ExternalLink className="w-3 h-3" />
                        </a>
                      )
                    })()}
                </div>
              </div>
            </div>
          </div>

          {/* Strategy Selection (required for both AI and copy_trade mode) */}
          <div className="bg-[#0B0E11] border border-[#2B3139] rounded-lg p-5">
            <h3 className="text-lg font-semibold text-[#EAECEF] mb-5 flex items-center gap-2">
              <span className="text-[#F0B90B]">2</span> 选择交易策略
              <Sparkles className="w-4 h-4 text-[#F0B90B]" />
            </h3>
            <div className="space-y-4">
              <div>
                <label className="text-sm text-[#EAECEF] block mb-2">
                  使用策略 <span className="text-red-500">*</span>
                </label>
                <select
                  value={formData.strategy_id}
                  onChange={(e) =>
                    handleInputChange('strategy_id', e.target.value)
                  }
                  className="w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] focus:border-[#F0B90B] focus:outline-none"
                >
                  <option value="">-- 请选择策略 --</option>
                  {strategies.map((strategy) => (
                    <option key={strategy.id} value={strategy.id}>
                      {strategy.name}
                      {strategy.is_active ? ' (当前激活)' : ''}
                      {strategy.is_default ? ' [默认]' : ''}
                    </option>
                  ))}
                </select>
                {strategies.length === 0 && (
                  <p className="text-xs text-[#848E9C] mt-2">
                    暂无策略，请先在策略工作室创建策略
                  </p>
                )}
                {formData.decision_mode === 'copy_trade' && (
                  <p className="text-xs text-[#848E9C] mt-2">
                    💡 跟单模式下策略不会执行，但需要配置以便随时切换回 AI 模式
                  </p>
                )}
              </div>

              {/* Strategy Preview */}
              {selectedStrategy && (
                <div className="mt-3 p-4 bg-[#1E2329] border border-[#2B3139] rounded-lg">
                  <div className="flex items-center gap-2 mb-2">
                    <span className="text-[#F0B90B] text-sm font-medium">
                      策略详情
                    </span>
                    {selectedStrategy.is_active && (
                      <span className="px-2 py-0.5 bg-green-500/20 text-green-400 text-xs rounded">
                        激活中
                      </span>
                    )}
                  </div>
                  <p className="text-sm text-[#848E9C] mb-2">
                    {selectedStrategy.description || '无描述'}
                  </p>
                  <div className="grid grid-cols-2 gap-2 text-xs text-[#848E9C]">
                    <div>
                      币种来源:{' '}
                      {selectedStrategy.config.coin_source.source_type ===
                      'static'
                        ? '固定币种'
                        : selectedStrategy.config.coin_source.source_type ===
                            'coinpool'
                          ? 'Coin Pool'
                          : selectedStrategy.config.coin_source.source_type ===
                              'oi_top'
                            ? 'OI Top'
                            : '混合'}
                    </div>
                    <div>
                      保证金上限:{' '}
                      {(
                        (selectedStrategy.config.risk_control
                          ?.max_margin_usage || 0.9) * 100
                      ).toFixed(0)}
                      %
                    </div>
                  </div>
                </div>
              )}
            </div>
          </div>

          {/* Decision Mode Selection */}
          <div className="bg-[#0B0E11] border border-[#2B3139] rounded-lg p-5">
            <h3 className="text-lg font-semibold text-[#EAECEF] mb-5 flex items-center gap-2">
              <span className="text-[#F0B90B]">3</span> 决策模式
            </h3>
            <div className="space-y-4">
              <div className="grid grid-cols-2 gap-4">
                {/* 跟单交易 - 默认选项，放在前面 */}
                <button
                  type="button"
                  onClick={() =>
                    handleInputChange('decision_mode', 'copy_trade')
                  }
                  className={`p-4 rounded-lg border-2 transition-all ${
                    formData.decision_mode === 'copy_trade'
                      ? 'border-[#F0B90B] bg-[#F0B90B]/10'
                      : 'border-[#2B3139] hover:border-[#404750]'
                  }`}
                >
                  <div className="flex items-center gap-3 mb-2">
                    <Users
                      className={`w-6 h-6 ${formData.decision_mode === 'copy_trade' ? 'text-[#F0B90B]' : 'text-[#848E9C]'}`}
                    />
                    <span
                      className={`font-medium ${formData.decision_mode === 'copy_trade' ? 'text-[#EAECEF]' : 'text-[#848E9C]'}`}
                    >
                      跟单交易
                    </span>
                  </div>
                  <p className="text-xs text-[#848E9C] text-left">
                    跟随真人领航员的交易操作，按比例同步开仓/平仓
                  </p>
                </button>
                {/* AI 决策 - 可选 */}
                <button
                  type="button"
                  onClick={() => handleInputChange('decision_mode', 'ai')}
                  className={`p-4 rounded-lg border-2 transition-all ${
                    formData.decision_mode === 'ai'
                      ? 'border-[#F0B90B] bg-[#F0B90B]/10'
                      : 'border-[#2B3139] hover:border-[#404750]'
                  }`}
                >
                  <div className="flex items-center gap-3 mb-2">
                    <Bot
                      className={`w-6 h-6 ${formData.decision_mode === 'ai' ? 'text-[#F0B90B]' : 'text-[#848E9C]'}`}
                    />
                    <span
                      className={`font-medium ${formData.decision_mode === 'ai' ? 'text-[#EAECEF]' : 'text-[#848E9C]'}`}
                    >
                      AI 决策
                    </span>
                  </div>
                  <p className="text-xs text-[#848E9C] text-left">
                    由 AI 模型根据策略自主分析市场并做出交易决策
                  </p>
                </button>
              </div>

              {/* Copy Trade Configuration */}
              {formData.decision_mode === 'copy_trade' && (
                <div className="mt-4 p-4 bg-[#1E2329] border border-[#2B3139] rounded-lg space-y-4">
                  <div className="flex items-center gap-2 mb-2">
                    <Users className="w-4 h-4 text-[#F0B90B]" />
                    <span className="text-[#F0B90B] text-sm font-medium">
                      跟单配置
                    </span>
                  </div>

                  {/* Provider Type */}
                  <div>
                    <label className="text-sm text-[#EAECEF] block mb-2">
                      数据源 <span className="text-red-500">*</span>
                    </label>
                    <div className="flex gap-2">
                      <button
                        type="button"
                        disabled={sourceSwitchLocked}
                        onClick={() =>
                          handleInputChange('copy_provider_type', 'hyperliquid')
                        }
                        className={`flex-1 px-3 py-2 rounded text-sm disabled:cursor-not-allowed disabled:opacity-50 ${
                          formData.copy_provider_type === 'hyperliquid'
                            ? 'bg-[#F0B90B] text-black'
                            : 'bg-[#0B0E11] text-[#848E9C] border border-[#2B3139]'
                        }`}
                      >
                        Hyperliquid
                      </button>
                      <button
                        type="button"
                        disabled={sourceSwitchLocked}
                        onClick={() =>
                          handleInputChange('copy_provider_type', 'okx')
                        }
                        className={`flex-1 px-3 py-2 rounded text-sm disabled:cursor-not-allowed disabled:opacity-50 ${
                          formData.copy_provider_type === 'okx'
                            ? 'bg-[#F0B90B] text-black'
                            : 'bg-[#0B0E11] text-[#848E9C] border border-[#2B3139]'
                        }`}
                      >
                        OKX
                      </button>
                      <button
                        type="button"
                        disabled={sourceSwitchLocked}
                        onClick={() =>
                          handleInputChange('copy_provider_type', 'binance')
                        }
                        className={`flex-1 px-3 py-2 rounded text-sm disabled:cursor-not-allowed disabled:opacity-50 ${
                          formData.copy_provider_type === 'binance'
                            ? 'bg-[#F0B90B] text-black'
                            : 'bg-[#0B0E11] text-[#848E9C] border border-[#2B3139]'
                        }`}
                      >
                        Binance
                      </button>
                      <button
                        type="button"
                        disabled={sourceSwitchLocked}
                        onClick={() =>
                          handleInputChange('copy_provider_type', 'followcoin')
                        }
                        className={`flex-1 px-3 py-2 rounded text-sm disabled:cursor-not-allowed disabled:opacity-50 ${
                          formData.copy_provider_type === 'followcoin'
                            ? 'bg-[#F0B90B] text-black'
                            : 'bg-[#0B0E11] text-[#848E9C] border border-[#2B3139]'
                        }`}
                      >
                        FollowCoin
                      </button>
                    </div>
                    {sourceSwitchLocked && (
                      <p className="mt-1 text-xs text-[#F0B90B]">
                        交易员正在运行，切换数据源前请先停止跟单（运行中热切换会产生孤儿仓位映射与误信号）
                      </p>
                    )}
                  </div>

                  {formData.copy_provider_type === 'binance' && (
                    <div>
                      <label className="text-sm text-[#EAECEF] block mb-2">
                        Binance 领航员模式
                      </label>
                      <div className="grid grid-cols-2 gap-2">
                        <button
                          type="button"
                          disabled={sourceSwitchLocked}
                          onClick={() =>
                            handleInputChange(
                              'copy_binance_source_mode',
                              'copy_management'
                            )
                          }
                          className={`rounded border p-3 text-left transition-colors disabled:cursor-not-allowed disabled:opacity-50 ${
                            formData.copy_binance_source_mode ===
                            'copy_management'
                              ? 'border-[#F0B90B] bg-[#F0B90B14]'
                              : 'border-[#2B3139] bg-[#0B0E11]'
                          }`}
                        >
                          <span
                            className={`block text-sm font-medium ${
                              formData.copy_binance_source_mode ===
                              'copy_management'
                                ? 'text-[#F0B90B]'
                                : 'text-[#EAECEF]'
                            }`}
                          >
                            已跟单领航员
                          </span>
                          <span className="mt-1 block text-[11px] leading-relaxed text-[#848E9C]">
                            从 Binance 跟单管理读取，需要当前账号已跟单该领航员
                          </span>
                        </button>
                        <button
                          type="button"
                          disabled={sourceSwitchLocked}
                          onClick={() =>
                            handleInputChange(
                              'copy_binance_source_mode',
                              'smart_money'
                            )
                          }
                          className={`rounded border p-3 text-left transition-colors disabled:cursor-not-allowed disabled:opacity-50 ${
                            formData.copy_binance_source_mode === 'smart_money'
                              ? 'border-[#F0B90B] bg-[#F0B90B14]'
                              : 'border-[#2B3139] bg-[#0B0E11]'
                          }`}
                        >
                          <span
                            className={`block text-sm font-medium ${
                              formData.copy_binance_source_mode ===
                              'smart_money'
                                ? 'text-[#F0B90B]'
                                : 'text-[#EAECEF]'
                            }`}
                          >
                            公开领航员
                          </span>
                          <span className="mt-1 block text-[11px] leading-relaxed text-[#848E9C]">
                            无需先实际跟单，仍使用 Binance 共享登录凭证
                          </span>
                        </button>
                      </div>
                    </div>
                  )}

                  {formData.copy_provider_type === 'followcoin' && (
                    <div className="space-y-3">
                      <div
                        className={`flex items-start gap-2 rounded border p-3 ${
                          followCoinCreds?.last_status === 'valid'
                            ? 'border-[#0ECB8144] bg-[#0ECB810D]'
                            : 'border-[#F0B90B44] bg-[#F0B90B0D]'
                        }`}
                      >
                        {followCoinCreds?.last_status === 'valid' ? (
                          <CheckCircle2 className="mt-0.5 h-4 w-4 flex-shrink-0 text-[#0ECB81]" />
                        ) : (
                          <AlertCircle className="mt-0.5 h-4 w-4 flex-shrink-0 text-[#F0B90B]" />
                        )}
                        <div className="flex-1 text-[11px] leading-relaxed text-[#B7BDC6]">
                          {!followCoinCredsLoaded
                            ? '正在读取 FollowCoin 凭证状态…'
                            : !followCoinCreds
                              ? '尚未配置 FollowCoin token，无法查询实盘和跟单。'
                              : followCoinCreds.last_status === 'valid'
                                ? 'FollowCoin token 有效。'
                                : followCoinCreds.last_status === 'expired'
                                  ? 'FollowCoin token 已失效，跟单已暂停，请更新。'
                                  : 'FollowCoin token 尚未校验成功。'}{' '}
                          平台约 5～10
                          分钟刷新一次实盘持仓，跟单会比领航员实际操作晚几分钟。
                          <button
                            type="button"
                            onClick={() => setShowFollowCoinCredsModal(true)}
                            className="ml-1 text-[#F0B90B] underline"
                          >
                            管理凭证 →
                          </button>
                        </div>
                      </div>

                      <div>
                        <label className="text-sm text-[#EAECEF] block mb-2">
                          交易员主页 ID
                        </label>
                        <div className="flex gap-2">
                          <input
                            type="text"
                            inputMode="numeric"
                            value={followCoinUserId}
                            onChange={(e) =>
                              setFollowCoinUserId(e.target.value)
                            }
                            disabled={sourceSwitchLocked}
                            placeholder="主页链接末尾的数字，如 31535"
                            className="flex-1 px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] focus:border-[#F0B90B] focus:outline-none font-mono text-sm disabled:opacity-50"
                          />
                          <button
                            type="button"
                            onClick={queryFollowCoinAccounts}
                            disabled={followCoinQuerying || sourceSwitchLocked}
                            className="px-3 py-2 rounded text-sm bg-[#F0B90B22] text-[#F0B90B] hover:bg-[#F0B90B44] disabled:opacity-50"
                          >
                            {followCoinQuerying ? '查询中…' : '查询实盘'}
                          </button>
                        </div>
                        <p className="text-xs text-[#848E9C] mt-1">
                          主页链接形如 h5.followcoin.ai/h5/u?i=31535，取 i=
                          后面的数字
                        </p>
                      </div>

                      {followCoinAccounts.length > 0 && (
                        <div className="space-y-2">
                          <label className="text-sm text-[#EAECEF] block">
                            选择要跟的实盘账户
                          </label>
                          {followCoinAccounts.map((a) => {
                            const selected =
                              formData.copy_leader_id === String(a.api_id)
                            return (
                              <button
                                type="button"
                                key={a.api_id}
                                disabled={sourceSwitchLocked}
                                onClick={() =>
                                  handleInputChange(
                                    'copy_leader_id',
                                    String(a.api_id)
                                  )
                                }
                                className={`w-full text-left px-3 py-2 rounded border text-sm disabled:opacity-50 ${
                                  selected
                                    ? 'border-[#F0B90B] bg-[#F0B90B1A] text-[#EAECEF]'
                                    : 'border-[#2B3139] bg-[#0B0E11] text-[#B7BDC6]'
                                }`}
                              >
                                <span className="font-medium">
                                  {a.alias || '实盘'}
                                </span>
                                <span className="ml-2 text-xs text-[#848E9C]">
                                  {a.exchange_name} · apiId {a.api_id}
                                </span>
                              </button>
                            )
                          })}
                        </div>
                      )}

                      <p className="text-xs text-[#848E9C]">
                        当前跟随的实盘账户 apiId：
                        <span className="font-mono text-[#EAECEF]">
                          {formData.copy_leader_id || '未选择'}
                        </span>
                      </p>
                    </div>
                  )}

                  {/* Leader source identity */}
                  {formData.copy_provider_type !== 'followcoin' && (
                    <div>
                      <label className="text-sm text-[#EAECEF] block mb-2">
                        {formData.copy_provider_type === 'binance' &&
                        formData.copy_binance_source_mode === 'smart_money'
                          ? 'Smart Money 主页 / TopTraderId'
                          : formData.copy_provider_type === 'binance'
                            ? '领航员 PortfolioId'
                            : '领航员地址'}
                        <span className="text-red-500"> *</span>
                      </label>
                      <input
                        type="text"
                        value={
                          formData.copy_provider_type === 'binance' &&
                          formData.copy_binance_source_mode === 'smart_money'
                            ? formData.copy_binance_top_trader_id
                            : formData.copy_leader_id
                        }
                        onChange={(e) =>
                          handleInputChange(
                            formData.copy_provider_type === 'binance' &&
                              formData.copy_binance_source_mode ===
                                'smart_money'
                              ? 'copy_binance_top_trader_id'
                              : 'copy_leader_id',
                            e.target.value
                          )
                        }
                        className="w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] focus:border-[#F0B90B] focus:outline-none font-mono text-sm"
                        placeholder={
                          formData.copy_provider_type === 'hyperliquid'
                            ? '0x...'
                            : formData.copy_provider_type === 'binance' &&
                                formData.copy_binance_source_mode ===
                                  'smart_money'
                              ? 'https://www.binance.com/zh-CN/smart-money/profile/5082050984257986817'
                              : formData.copy_provider_type === 'binance'
                                ? '领航员主页 portfolioId (如 5008318166959365632)'
                                : 'UniqueName (如 F2BCA22ABBB69F57)'
                        }
                      />
                      <p className="text-xs text-[#848E9C] mt-1">
                        {formData.copy_provider_type === 'hyperliquid'
                          ? 'Hyperliquid 钱包地址 (0x开头)'
                          : formData.copy_provider_type === 'binance' &&
                              formData.copy_binance_source_mode ===
                                'smart_money'
                            ? '可粘贴 Smart Money 主页完整 URL 或纯数字 topTraderId。系统以公开的当前仓位完整快照为实时权威数据。'
                            : formData.copy_provider_type === 'binance'
                              ? '填领航员主页 URL 末尾的 portfolioId（不是跟单订单里的关系 ID）。前提：你的账户已经在 Binance 上跟单了该领航员'
                              : 'OKX 交易员 uniqueName (交易员页面 URL 中的参数)'}
                      </p>
                    </div>
                  )}

                  {formData.copy_provider_type === 'binance' &&
                    formData.copy_binance_source_mode === 'smart_money' && (
                      <div className="space-y-2">
                        <div className="flex items-start gap-2 rounded border border-[#F0B90B44] bg-[#F0B90B0D] p-3">
                          <AlertCircle className="mt-0.5 h-4 w-4 flex-shrink-0 text-[#F0B90B]" />
                          <p className="text-[11px] leading-relaxed text-[#B7BDC6]">
                            公开领航员可随时关闭仓位分享。检测到私密、停用、凭证失效或完整快照过期时，系统会冻结该来源并发送邮件；
                            <span className="text-[#F0B90B]">
                              不会自动平掉本地已有仓位
                            </span>
                            ，已有 Copy Guard 保护仍会继续维护。
                          </p>
                        </div>
                        <SmartMoneySourceHealthCard health={sourceHealth} />
                      </div>
                    )}

                  {/* Binance 全局共享凭证状态卡（v2 凭证全局化） */}
                  {/* 旧字段 copy_binance_p20t/copy_binance_csrf_token 仍保留在 formData 中
                      作为向后兼容的降级凭证；新用户使用全局凭证即可，无需在交易员级别配置 */}
                  {formData.copy_provider_type === 'binance' && (
                    <div className="mt-4 p-4 bg-[#0B0E11] border border-[#F0B90B33] rounded-lg space-y-3">
                      <div className="flex items-center justify-between">
                        <div className="flex items-center gap-2">
                          <KeyRound className="w-4 h-4 text-[#F0B90B]" />
                          <span className="text-[#F0B90B] text-sm font-medium">
                            Binance 共享凭证
                          </span>
                          <span className="px-2 py-0.5 text-[10px] bg-[#F0B90B22] text-[#F0B90B] rounded">
                            全局共享
                          </span>
                        </div>
                        <button
                          type="button"
                          onClick={() => setShowBinanceCredsModal(true)}
                          className="text-xs text-[#F0B90B] hover:underline"
                        >
                          {binanceGlobalCreds ? '管理凭证 →' : '立即配置 →'}
                        </button>
                      </div>

                      {binanceGlobalCreds ? (
                        <div className="flex items-center gap-3 text-xs">
                          {binanceGlobalCreds.last_status === 'valid' ? (
                            <span className="flex items-center gap-1.5 text-[#0ECB81]">
                              <CheckCircle2 className="w-3.5 h-3.5" />
                              凭证有效
                            </span>
                          ) : binanceGlobalCreds.last_status === 'expired' ? (
                            <span className="flex items-center gap-1.5 text-[#F6465D]">
                              <AlertCircle className="w-3.5 h-3.5" />
                              凭证已过期
                            </span>
                          ) : (
                            <span className="flex items-center gap-1.5 text-[#848E9C]">
                              <AlertCircle className="w-3.5 h-3.5" />
                              未校验
                            </span>
                          )}
                          {binanceGlobalCreds.binance_user_id && (
                            <span className="text-[#848E9C]">
                              账号 ID:{' '}
                              <span className="font-mono text-[#EAECEF]">
                                {binanceGlobalCreds.binance_user_id}
                              </span>
                            </span>
                          )}
                        </div>
                      ) : formData.copy_binance_p20t.trim() &&
                        formData.copy_binance_csrf_token.trim() ? (
                        /* S11：全局凭证缺失但存在交易员级降级凭证时，
                           不能用"无法读取领航员数据"否定降级路径 */
                        <div className="text-xs text-[#F0B90B] flex items-center gap-1.5">
                          <AlertCircle className="w-3.5 h-3.5" />
                          全局凭证未配置，当前使用本交易员保存的降级凭证（建议迁移到全局共享凭证统一管理）
                        </div>
                      ) : (
                        <div className="text-xs text-[#F6465D] flex items-center gap-1.5">
                          <AlertCircle className="w-3.5 h-3.5" />
                          全局凭证与本交易员降级凭证均未配置，本交易员无法读取领航员数据
                        </div>
                      )}

                      <p className="text-[11px] text-[#848E9C] leading-relaxed">
                        所有 Binance 跟单交易员共用同一份凭证（p20t /
                        csrftoken）。 在此处或顶部"Binance
                        凭证"按钮配置一次后，所有 Binance
                        交易员立即生效，无需重启。
                      </p>
                    </div>
                  )}

                  {/* Copy Ratio */}
                  <div>
                    <label className="text-sm text-[#EAECEF] block mb-2">
                      跟单系数
                    </label>
                    <div className="flex items-center gap-3">
                      <input
                        type="range"
                        min="0.1"
                        max="3"
                        step="0.1"
                        value={formData.copy_ratio}
                        onChange={(e) =>
                          handleInputChange(
                            'copy_ratio',
                            parseFloat(e.target.value)
                          )
                        }
                        className="flex-1 accent-[#F0B90B]"
                      />
                      <div className="w-20 text-center">
                        <span className="text-[#F0B90B] font-bold text-lg">
                          {(formData.copy_ratio * 100).toFixed(0)}%
                        </span>
                      </div>
                    </div>
                    <p className="text-xs text-[#848E9C] mt-1">
                      100% = 等比例跟单 | 200% = 双倍仓位 | 50% = 半仓跟单
                    </p>
                  </div>

                  <div className="grid grid-cols-2 gap-4">
                    <label className="text-sm text-[#EAECEF]">
                      补齐窗口（秒）
                      <input
                        type="number"
                        min="1"
                        max="600"
                        value={formData.copy_catchup_window_seconds}
                        onChange={(e) =>
                          handleInputChange(
                            'copy_catchup_window_seconds',
                            Number(e.target.value)
                          )
                        }
                        className="mt-2 w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                      />
                    </label>
                    <label className="text-sm text-[#EAECEF]">
                      最大不利偏差（bps）
                      <input
                        type="number"
                        min="0.1"
                        max="500"
                        step="0.1"
                        value={formData.copy_catchup_max_adverse_bps}
                        onChange={(e) =>
                          handleInputChange(
                            'copy_catchup_max_adverse_bps',
                            Number(e.target.value)
                          )
                        }
                        className="mt-2 w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                      />
                    </label>
                    <p className="col-span-2 text-xs text-[#848E9C]">
                      仅用于保证金暂时不足后的普通比例补齐；不会改变止损或 AI
                      二次入场预算。
                    </p>
                  </div>

                  {/* 按领航员价格择价执行与超额纠偏（Hyperliquid / OKX / FollowCoin） */}
                  <div className="grid grid-cols-2 gap-4">
                    <label className="text-sm text-[#EAECEF]">
                      BTC/ETH 价格偏移阈值（%）
                      <input
                        type="number"
                        min="0"
                        max="5"
                        step="0.05"
                        value={formData.copy_price_tolerance_major_pct}
                        onChange={(e) =>
                          handleInputChange(
                            'copy_price_tolerance_major_pct',
                            Number(e.target.value)
                          )
                        }
                        disabled={binanceGuardsNotApplicable}
                        className="mt-2 w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] disabled:opacity-50"
                      />
                    </label>
                    <label className="text-sm text-[#EAECEF]">
                      山寨币价格偏移阈值（%）
                      <input
                        type="number"
                        min="0"
                        max="5"
                        step="0.05"
                        value={formData.copy_price_tolerance_alt_pct}
                        onChange={(e) =>
                          handleInputChange(
                            'copy_price_tolerance_alt_pct',
                            Number(e.target.value)
                          )
                        }
                        disabled={binanceGuardsNotApplicable}
                        className="mt-2 w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] disabled:opacity-50"
                      />
                    </label>
                    <label className="text-sm text-[#EAECEF]">
                      止盈减仓最长等待（秒）
                      <input
                        type="number"
                        min="0"
                        max="3600"
                        step="30"
                        value={formData.copy_take_profit_max_wait_seconds}
                        onChange={(e) =>
                          handleInputChange(
                            'copy_take_profit_max_wait_seconds',
                            Number(e.target.value)
                          )
                        }
                        disabled={binanceGuardsNotApplicable}
                        className="mt-2 w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] disabled:opacity-50"
                      />
                    </label>
                    <label className="text-sm text-[#EAECEF] flex items-center gap-2 mt-7 cursor-pointer">
                      <input
                        type="checkbox"
                        className="accent-[#F0B90B]"
                        checked={formData.copy_auto_correct_overweight}
                        disabled={binanceGuardsNotApplicable}
                        onChange={(e) =>
                          handleInputChange(
                            'copy_auto_correct_overweight',
                            e.target.checked
                          )
                        }
                      />
                      超额自动减仓到比例目标
                    </label>
                    <p className="col-span-2 text-xs text-[#848E9C]">
                      开仓、加仓、止盈减仓的价格优于领航员时直接市价成交；比领航员差但在阈值内也直接市价成交；超出阈值时按领航员价等待（首仓最多
                      2
                      分钟，止盈减仓最多按上面的等待时长，加仓不追价）。止损减仓和平仓总是立即执行。填
                      0 表示不接受任何不利价差。仓位持续超过比例目标 1.5
                      倍时自动减回目标（Hyperliquid / FollowCoin 来源）。
                    </p>
                    {binanceGuardsNotApplicable && (
                      <p className="col-span-2 text-xs text-[#F0B90B]">
                        Binance
                        数据源不适用：以上价格偏移阈值、止盈减仓等待与超额自动减仓仅对
                        Hyperliquid / OKX / FollowCoin 生效，Binance
                        跟单按领航员动作直接执行。
                      </p>
                    )}
                  </div>

                  {/* 跟单运营预警阈值（不参与交易所可执行性判断） */}
                  <div className="grid grid-cols-2 gap-4">
                    <div>
                      <label className="text-sm text-[#EAECEF] block mb-2">
                        小额跟单预警 (USDT)
                      </label>
                      <input
                        type="number"
                        min="0"
                        step="1"
                        value={formData.copy_min_trade_warn}
                        onChange={(e) =>
                          handleInputChange(
                            'copy_min_trade_warn',
                            e.target.value === ''
                              ? 0
                              : parseFloat(e.target.value)
                          )
                        }
                        className="w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] focus:border-[#F0B90B] focus:outline-none"
                      />
                      <p className="text-xs text-[#848E9C] mt-1">
                        仅记录运营预警。开仓、加仓是否可执行严格使用交易所实时
                        minQty / minNotional / step
                      </p>
                    </div>
                    <div>
                      <label className="text-sm text-[#EAECEF] block mb-2">
                        大额预警阈值 (USDT)
                      </label>
                      <input
                        type="number"
                        min="0"
                        step="1"
                        value={formData.copy_max_trade_warn}
                        onChange={(e) =>
                          handleInputChange(
                            'copy_max_trade_warn',
                            e.target.value === ''
                              ? 0
                              : parseFloat(e.target.value)
                          )
                        }
                        className="w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] focus:border-[#F0B90B] focus:outline-none"
                      />
                      <p className="text-xs text-[#848E9C] mt-1">
                        单笔跟单金额高于此值时记录预警（仍执行）；0 = 不预警
                      </p>
                    </div>
                  </div>

                  {/* Sync Leverage */}
                  <div className="flex items-center justify-between">
                    <div>
                      <label className="text-sm text-[#EAECEF]">同步杠杆</label>
                      <p className="text-xs text-[#848E9C]">
                        使用与领航员相同的杠杆倍数；关闭后使用下方的固定跟单杠杆
                      </p>
                    </div>
                    <button
                      type="button"
                      onClick={() =>
                        handleInputChange(
                          'copy_sync_leverage',
                          !formData.copy_sync_leverage
                        )
                      }
                      className={`w-12 h-6 rounded-full transition-colors ${
                        formData.copy_sync_leverage
                          ? 'bg-[#F0B90B]'
                          : 'bg-[#2B3139]'
                      }`}
                    >
                      <div
                        className={`w-5 h-5 rounded-full bg-white shadow transition-transform ${
                          formData.copy_sync_leverage
                            ? 'translate-x-6'
                            : 'translate-x-0.5'
                        }`}
                      />
                    </button>
                  </div>

                  {/* Fixed copy leverage：不同步时的下单杠杆，同步但读不到领航员杠杆时兜底 */}
                  <div>
                    <label className="text-sm text-[#EAECEF] block mb-2">
                      固定跟单杠杆（倍）
                    </label>
                    <input
                      type="number"
                      min="1"
                      max="50"
                      step="1"
                      aria-label="固定跟单杠杆（倍）"
                      value={formData.copy_fixed_leverage}
                      onChange={(e) =>
                        handleInputChange(
                          'copy_fixed_leverage',
                          Math.round(Number(e.target.value))
                        )
                      }
                      className="w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] focus:border-[#F0B90B] focus:outline-none"
                    />
                    <p className="text-xs text-[#848E9C] mt-1">
                      {formData.copy_sync_leverage
                        ? '已开启同步杠杆：仅在读不到领航员杠杆时使用。'
                        : '关闭同步杠杆时，开仓、加仓、补齐都用这个杠杆。'}
                      仓位大小按领航员资金比例计算，杠杆只影响占用保证金：领航员总仓位较重时请调高，否则保证金不足会跟不满；超过交易所该币种上限时自动降到上限（OKX）。范围
                      1–50。
                    </p>
                  </div>

                  {/* Sync Margin Mode（仅 OKX：HL/Binance 数据源无仓位级全仓/逐仓语义） */}
                  {formData.copy_provider_type === 'okx' && (
                    <div className="flex items-center justify-between">
                      <div>
                        <label className="text-sm text-[#EAECEF]">
                          同步保证金模式
                        </label>
                        <p className="text-xs text-[#848E9C]">
                          跟随领航员的全仓/逐仓模式；关闭后新开仓使用交易员自身的保证金模式配置
                        </p>
                      </div>
                      <button
                        type="button"
                        onClick={() =>
                          handleInputChange(
                            'copy_sync_margin_mode',
                            !formData.copy_sync_margin_mode
                          )
                        }
                        className={`w-12 h-6 rounded-full transition-colors ${
                          formData.copy_sync_margin_mode
                            ? 'bg-[#F0B90B]'
                            : 'bg-[#2B3139]'
                        }`}
                      >
                        <div
                          className={`w-5 h-5 rounded-full bg-white shadow transition-transform ${
                            formData.copy_sync_margin_mode
                              ? 'translate-x-6'
                              : 'translate-x-0.5'
                          }`}
                        />
                      </button>
                    </div>
                  )}

                  {currentPositionCopySupported(
                    formData.copy_provider_type
                  ) && (
                    <CurrentPositionCopyControl
                      providerType={formData.copy_provider_type}
                      selection={formData.copy_current_positions_selection}
                      priceFilterEnabled={
                        formData.copy_current_price_filter_enabled
                      }
                      minAdvantagePct={formData.copy_current_min_advantage_pct}
                      manualMaxDisadvantagePct={
                        formData.copy_current_manual_max_disadvantage_pct
                      }
                      waitForPrice={formData.copy_current_wait_for_price}
                      priceWaitHours={formData.copy_current_price_wait_hours}
                      onOptionsChange={(options) =>
                        setFormData((prev) => {
                          const priceChanged =
                            options.priceFilterEnabled !== undefined ||
                            options.minAdvantagePct !== undefined ||
                            options.manualMaxDisadvantagePct !== undefined
                          return {
                            ...prev,
                            copy_current_price_filter_enabled:
                              options.priceFilterEnabled ??
                              prev.copy_current_price_filter_enabled,
                            copy_current_min_advantage_pct:
                              options.minAdvantagePct ??
                              prev.copy_current_min_advantage_pct,
                            copy_current_manual_max_disadvantage_pct:
                              options.manualMaxDisadvantagePct ??
                              prev.copy_current_manual_max_disadvantage_pct,
                            copy_current_wait_for_price:
                              options.waitForPrice ??
                              prev.copy_current_wait_for_price,
                            copy_current_price_wait_hours:
                              options.priceWaitHours ??
                              prev.copy_current_price_wait_hours,
                            // A price-rule change re-defaults the ticks to the
                            // positions that qualify under the new rule.
                            copy_current_positions_selection: priceChanged
                              ? undefined
                              : (options.selection ??
                                prev.copy_current_positions_selection),
                          }
                        })
                      }
                      enabled={formData.copy_current_positions_once}
                      disabled={sourceSwitchLocked}
                      traderId={isEditMode ? traderData?.trader_id : undefined}
                      exchangeId={formData.exchange_id}
                      leaderId={
                        formData.copy_provider_type === 'binance' &&
                        formData.copy_binance_source_mode === 'smart_money'
                          ? (normalizeTopTraderID(
                              formData.copy_binance_top_trader_id
                            ) ?? '')
                          : formData.copy_leader_id
                      }
                      binanceSourceMode={formData.copy_binance_source_mode}
                      ratio={formData.copy_ratio}
                      result={formData.current_position_copy}
                      onChange={(enabled) =>
                        setFormData((prev) => ({
                          ...prev,
                          copy_current_positions_once: enabled,
                          copy_current_positions_request_id: enabled
                            ? newCurrentPositionCopyRequestId()
                            : prev.copy_current_positions_request_id,
                          copy_current_positions_selection: undefined,
                        }))
                      }
                    />
                  )}

                  {/* Info Box */}
                  <div className="p-3 bg-[#0B0E11] border border-[#2B3139] rounded flex items-start gap-2">
                    <svg
                      xmlns="http://www.w3.org/2000/svg"
                      className="w-4 h-4 text-[#F0B90B] mt-0.5 flex-shrink-0"
                      viewBox="0 0 24 24"
                      fill="none"
                      stroke="currentColor"
                      strokeWidth="2"
                    >
                      <circle cx="12" cy="12" r="10" />
                      <line x1="12" x2="12" y1="8" y2="12" />
                      <line x1="12" x2="12.01" y1="16" y2="16" />
                    </svg>
                    <span className="text-xs text-[#848E9C]">
                      {formData.copy_current_positions_once
                        ? '下次手动启动将复制已勾选且符合条件的当前仓位，未勾选的仓位不跟随，之后监听领航员操作。'
                        : '跟单模式只跟随新开仓；未开启一次性复制时不追历史仓位。'}
                      跟单金额 = 跟单系数 × (领航员交易名义金额÷领航员总权益) ×
                      你的账户总权益
                    </span>
                  </div>

                  {/* ============================================================
                      账户保护 / 止损兜底（Copy Guard v5）—— OKX / Binance 数据源生效
                      显示规则：copy_provider_type ∈ {okx, binance} 时显示
                      所有数值用百分比展示，提交时由 handleSave 转为比例
                      保护单挂在跟随者执行交易所（须支持交易所托管条件单）
                      ============================================================ */}
                  {copyGuardCapableProvider(formData.copy_provider_type) && (
                    <div className="mt-4 p-4 bg-[#0B0E11] border border-[#F0B90B33] rounded-lg space-y-4">
                      <div className="flex items-center gap-2">
                        <svg
                          xmlns="http://www.w3.org/2000/svg"
                          className="w-4 h-4 text-[#F0B90B]"
                          viewBox="0 0 24 24"
                          fill="none"
                          stroke="currentColor"
                          strokeWidth="2"
                        >
                          <path d="M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z" />
                        </svg>
                        <span className="text-[#F0B90B] text-sm font-medium">
                          账户保护（止损兜底）
                        </span>
                        <span className="px-2 py-0.5 text-[10px] bg-[#F0B90B22] text-[#F0B90B] rounded">
                          OKX / 币安
                        </span>
                      </div>

                      {/* 主开关：账户保护止损 */}
                      <div className="flex items-center justify-between">
                        <div>
                          <label className="text-sm text-[#EAECEF]">
                            启用账户保护止损
                          </label>
                          <p className="text-xs text-[#848E9C]">
                            只影响下一次全新开仓；已有周期继续沿用其固化策略、保护单和退出合同
                          </p>
                        </div>
                        <button
                          type="button"
                          aria-label="启用账户保护止损"
                          aria-pressed={formData.risk_stop_loss_enabled}
                          onClick={() =>
                            handleInputChange(
                              'risk_stop_loss_enabled',
                              !formData.risk_stop_loss_enabled
                            )
                          }
                          className={`w-12 h-6 rounded-full transition-colors ${formData.risk_stop_loss_enabled ? 'bg-[#F0B90B]' : 'bg-[#2B3139]'}`}
                        >
                          <div
                            className={`w-5 h-5 rounded-full bg-white shadow transition-transform ${formData.risk_stop_loss_enabled ? 'translate-x-6' : 'translate-x-0.5'}`}
                          />
                        </button>
                      </div>

                      <div className="flex items-center justify-between mt-3">
                        <div>
                          <label className="text-sm text-[#EAECEF]">
                            独立强平保护
                          </label>
                          <p className="text-xs text-[#848E9C]">
                            默认开启；关闭策略止损后仍可兜底。使用标记价，不改变跟单比例或杠杆。
                          </p>
                        </div>
                        <button
                          type="button"
                          aria-label="独立强平保护"
                          aria-pressed={formData.risk_liquidation_guard_enabled}
                          onClick={() =>
                            handleInputChange(
                              'risk_liquidation_guard_enabled',
                              !formData.risk_liquidation_guard_enabled
                            )
                          }
                          className={`w-12 h-6 shrink-0 rounded-full transition-colors ${formData.risk_liquidation_guard_enabled ? 'bg-[#F0B90B]' : 'bg-[#2B3139]'}`}
                        >
                          <div
                            className={`w-5 h-5 rounded-full bg-white shadow transition-transform ${formData.risk_liquidation_guard_enabled ? 'translate-x-6' : 'translate-x-0.5'}`}
                          />
                        </button>
                      </div>
                      <p className="mt-3 text-xs text-[#848E9C]">
                        已跟随的周期：减仓和平仓覆盖同币种同方向总仓（包含手动加仓）。新周期前已有独立手动仓则整轮跳过。
                        主动停跟后不跟随领航员任何动作，已有保护继续生效；恢复只跟随后续动作。
                        风险退出后本轮不自动再入场，等待领航员下一轮开仓。
                      </p>

                      {/* 风控参数（开关打开时显示） */}
                      {formData.risk_stop_loss_enabled && (
                        <>
                          <label className="block text-xs text-[#848E9C]">
                            止损模式
                            <select
                              aria-label="止损模式"
                              value={formData.risk_protection_mode}
                              onChange={(e) => {
                                const mode = e.target.value as
                                  | 'atr_structure'
                                  | 'position_margin_pct'
                                if (
                                  mode === 'position_margin_pct' &&
                                  formData.risk_protection_mode ===
                                    'atr_structure'
                                ) {
                                  setDormantATRProfile(
                                    atrProfileFromForm(formData)
                                  )
                                }
                                setFormData((value) => ({
                                  ...value,
                                  risk_protection_mode: mode,
                                  ...(mode === 'position_margin_pct'
                                    ? {
                                        risk_trigger_price_type:
                                          'mark' as const,
                                        risk_reentry_enabled: false,
                                        risk_reentry_decision_mode:
                                          'disabled' as const,
                                        risk_manual_reentry_enabled: false,
                                        risk_max_reentries: 0,
                                      }
                                    : dormantATRProfile
                                      ? {
                                          risk_trigger_price_type:
                                            dormantATRProfile.trigger_price_type,
                                          risk_reentry_enabled:
                                            dormantATRProfile.reentry_enabled,
                                          risk_reentry_decision_mode:
                                            dormantATRProfile.reentry_decision_mode,
                                          risk_manual_reentry_enabled: false,
                                          risk_max_reentries:
                                            dormantATRProfile.max_reentries,
                                        }
                                      : {}),
                                }))
                              }}
                              className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                            >
                              <option value="atr_structure">
                                ATR / 结构止损（现有模式）
                              </option>
                              <option
                                value="position_margin_pct"
                                disabled={
                                  !fixedModeSupported(guardCapabilities)
                                }
                              >
                                首仓固化保证金比例止损
                              </option>
                            </select>
                            {!fixedModeSupported(guardCapabilities) && (
                              <span className="block mt-1 text-[#F0B90B]">
                                固定止损不可提交：后端能力未确认，请核对运行版本。
                              </span>
                            )}
                          </label>

                          {formData.risk_protection_mode ===
                            'position_margin_pct' && (
                            <div className="rounded border border-[#F0B90B55] bg-[#F0B90B0D] p-3 space-y-3">
                              <label className="block text-xs text-[#848E9C]">
                                首仓保证金止损比例（1%～99%）
                                <div className="relative mt-1">
                                  <input
                                    type="number"
                                    min="1"
                                    max="99"
                                    step="1"
                                    value={
                                      formData.risk_position_margin_stop_pct
                                    }
                                    onChange={(e) =>
                                      handleInputChange(
                                        'risk_position_margin_stop_pct',
                                        Number(e.target.value)
                                      )
                                    }
                                    className="w-full px-2 py-2 pr-8 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                  />
                                  <span className="absolute right-3 top-2 text-[#848E9C]">
                                    %
                                  </span>
                                </div>
                              </label>
                              <div className="text-xs leading-5 text-[#848E9C]">
                                <p className="text-[#EAECEF]">
                                  首次真实成交后固化绝对止损价；多单 = 首仓价 ×
                                  (1 − 比例 ÷ 杠杆)，空单 = 首仓价 × (1 + 比例 ÷
                                  杠杆)。
                                </p>
                                <p>
                                  当前 {formData.risk_position_margin_stop_pct}%
                                  对应价格距离：10x 约
                                  {(
                                    formData.risk_position_margin_stop_pct / 10
                                  ).toFixed(2)}
                                  %，20x 约
                                  {(
                                    formData.risk_position_margin_stop_pct / 20
                                  ).toFixed(2)}
                                  %，30x 约
                                  {(
                                    formData.risk_position_margin_stop_pct / 30
                                  ).toFixed(2)}
                                  %。
                                </p>
                                <p>
                                  加仓、减仓、均价和普通杠杆变化只同步保护数量，不重算价格。在交易所手动收紧或放宽止损后，沿用手动价；强平安全线仍可进一步收紧，同一次手动设置下不会自动放宽。
                                </p>
                                <p className="text-[#F0B90B]">
                                  此模式固定使用标记价格触发，并关闭
                                  AI、自动和人工二次进场。费用、资金费、滑点与跳空不进入
                                  配置比例公式，实际成交损失可能更高。
                                </p>
                                {dormantATRProfile && (
                                  <p className="text-[#EAECEF]">
                                    休眠 ATR 配置已由后端保存：触发价{' '}
                                    {dormantATRProfile.trigger_price_type}，重入{' '}
                                    {dormantATRProfile.reentry_enabled
                                      ? `${dormantATRProfile.reentry_decision_mode} / 最多 ${dormantATRProfile.max_reentries} 次`
                                      : '关闭'}
                                    ；切回 ATR
                                    时将从该配置恢复，不依赖本页面缓存。
                                  </p>
                                )}
                              </div>
                            </div>
                          )}

                          {showAtrStructureRiskControls && (
                            <div className="grid grid-cols-2 gap-3">
                              <label className="col-span-2 text-xs text-[#848E9C]">
                                止损优先级
                                <select
                                  value={formData.risk_stop_priority}
                                  onChange={(e) =>
                                    handleInputChange(
                                      'risk_stop_priority',
                                      e.target.value as
                                        | 'volatility_first'
                                        | 'account_cap'
                                    )
                                  }
                                  className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                >
                                  <option value="volatility_first">
                                    ATR / 结构优先（账户比例仅预警）
                                  </option>
                                  <option value="account_cap">
                                    账户比例硬上限（可能压缩止损）
                                  </option>
                                </select>
                              </label>
                              <label className="col-span-2 text-xs text-[#848E9C]">
                                {formData.risk_stop_priority === 'account_cap'
                                  ? '单仓最大账户亏损硬上限 %'
                                  : '预计损失预警线 %'}
                                （0 = 继承执行账户默认 10%）
                                <input
                                  type="number"
                                  min="0"
                                  max="30"
                                  step="0.1"
                                  value={
                                    formData.risk_stop_max_account_loss_pct
                                  }
                                  onChange={(e) =>
                                    handleInputChange(
                                      'risk_stop_max_account_loss_pct',
                                      Number(e.target.value)
                                    )
                                  }
                                  className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                />
                                <span className="mt-1 block">
                                  {formData.risk_stop_priority === 'account_cap'
                                    ? '超过该账户损失上限时会收紧止损；可能进入 ATR 噪声区，请明确评估。'
                                    : '技术关键位 / ATR 优先；超过该比例只告警，不改变普通仓位或止损距离。'}
                                </span>
                              </label>
                              <div className="col-span-2 flex items-center justify-between rounded border border-[#F0B90B44] bg-[#F0B90B0D] p-3 text-xs">
                                <span className="text-[#848E9C]">
                                  推荐：普通跟单不缩量；AI
                                  重入单次/周期/组合风险 2% / 5% / 8%，ATR14 /
                                  1小时 / 2.0倍，AI 持续观察，最多重入 2
                                  次；普通仓位无法保护时告警并继续跟随，AI
                                  重入无法保护始终立即离场
                                </span>
                                <button
                                  type="button"
                                  className="text-[#F0B90B] underline"
                                  onClick={() =>
                                    setFormData((v) => ({
                                      ...v,
                                      risk_stop_mode: 'volatility_priority',
                                      risk_stop_priority: 'volatility_first',
                                      risk_trigger_price_type: 'mark',
                                      risk_atr_period: 14,
                                      risk_atr_cache_max_age_minutes: 120,
                                      risk_atr_multiplier: 2.0,
                                      risk_atr_timeframe: '1h',
                                      risk_atr_fallback_pct: 2,
                                      risk_stop_max_account_loss_pct: 0,
                                      risk_account_pct: 2,
                                      risk_cycle_loss_budget_pct: 5,
                                      risk_portfolio_loss_budget_pct: 8,
                                      risk_round_trip_fee_bps: 12,
                                      risk_leverage_fallback: true,
                                      risk_leverage_max_loss: 50,
                                      risk_slippage_buffer_bps: 10,
                                      risk_liquidation_buffer_atr: 0.5,
                                      risk_min_stop_atr_ratio: 1.0,
                                      risk_reentry_enabled: true,
                                      risk_reentry_ratio: 50,
                                      risk_reentry_decision_mode: 'ai_guarded',
                                      risk_reentry_min_notional: 0,
                                      risk_ai_confidence_threshold: 80,
                                      risk_ai_min_review_seconds: 300,
                                      risk_ai_daily_call_limit: 12,
                                      risk_ai_lifecycle_call_limit: 30,
                                      risk_notification_level: 'important',
                                      risk_manual_reentry_enabled: false,
                                      risk_max_reentries: 2,
                                      risk_reentry_band_atr: 0.5,
                                      risk_reentry_cooldown_seconds: 300,
                                      risk_reentry_max_chase_atr: 0.5,
                                      risk_reentry_max_atr_expansion: 2,
                                      risk_watch_timeout_minutes: 4320,
                                      risk_reentry_min_recovery_atr: 0.5,
                                      risk_reentry_cooldown_escalation: 3,
                                      risk_reentry_recovery_escalation: 1.5,
                                      risk_unprotectable_action: 'follow',
                                      risk_reentry_noise_override: false,
                                    }))
                                  }
                                >
                                  应用推荐值
                                </button>
                              </div>
                              <label className="text-xs text-[#848E9C]">
                                触发价格
                                <select
                                  value={formData.risk_trigger_price_type}
                                  onChange={(e) =>
                                    handleInputChange(
                                      'risk_trigger_price_type',
                                      e.target.value
                                    )
                                  }
                                  className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                >
                                  <option value="mark">标记价格</option>
                                  <option value="last">最新价格</option>
                                  <option value="index">指数价格</option>
                                </select>
                              </label>
                              <label className="text-xs text-[#848E9C]">
                                ATR 周期
                                <input
                                  type="number"
                                  min="5"
                                  max="100"
                                  value={formData.risk_atr_period}
                                  onChange={(e) =>
                                    handleInputChange(
                                      'risk_atr_period',
                                      Number(e.target.value)
                                    )
                                  }
                                  className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                />
                              </label>
                              <label className="text-xs text-[#848E9C]">
                                ATR旧快照有效期（分钟）
                                <input
                                  type="number"
                                  min="1"
                                  max="1440"
                                  value={
                                    formData.risk_atr_cache_max_age_minutes
                                  }
                                  onChange={(e) =>
                                    handleInputChange(
                                      'risk_atr_cache_max_age_minutes',
                                      Number(e.target.value)
                                    )
                                  }
                                  className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                />
                              </label>
                              <label className="text-xs text-[#848E9C]">
                                ATR失败降级（%）
                                <input
                                  type="number"
                                  min="0.1"
                                  max="20"
                                  step="0.1"
                                  value={formData.risk_atr_fallback_pct}
                                  onChange={(e) =>
                                    handleInputChange(
                                      'risk_atr_fallback_pct',
                                      Number(e.target.value)
                                    )
                                  }
                                  className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                />
                              </label>
                              <label className="text-xs text-[#848E9C]">
                                滑点缓冲（bps）
                                <input
                                  type="number"
                                  min="0"
                                  max="1000"
                                  value={formData.risk_slippage_buffer_bps}
                                  onChange={(e) =>
                                    handleInputChange(
                                      'risk_slippage_buffer_bps',
                                      Number(e.target.value)
                                    )
                                  }
                                  className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                />
                              </label>
                              <label className="text-xs text-[#848E9C]">
                                强平缓冲（ATR）
                                <input
                                  type="number"
                                  min="0"
                                  max="5"
                                  step="0.1"
                                  value={formData.risk_liquidation_buffer_atr}
                                  onChange={(e) =>
                                    handleInputChange(
                                      'risk_liquidation_buffer_atr',
                                      Number(e.target.value)
                                    )
                                  }
                                  className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                />
                              </label>
                              <label className="col-span-2 text-xs text-[#848E9C]">
                                结构性可保护下限（ATR 倍数）
                                <input
                                  type="number"
                                  min="0"
                                  max="3"
                                  step="0.1"
                                  value={formData.risk_min_stop_atr_ratio}
                                  onChange={(e) =>
                                    handleInputChange(
                                      'risk_min_stop_atr_ratio',
                                      Number(e.target.value)
                                    )
                                  }
                                  className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                />
                                <span className="mt-1 block leading-relaxed">
                                  止损距离被强平缓冲压到不足该 ATR
                                  倍数时，说明这个仓位没有既躲得开正常波动、
                                  又落在强平之内的策略止损价。独立强平保护开启时仍保留强平安全线；策略保护异常会告警并重试。填
                                  0
                                  关闭该判定（恢复旧行为：仍会挂出噪音区内的极紧止损）。
                                </span>
                              </label>
                              <div className="col-span-2 rounded border border-[#2B3139] bg-[#0B0E11] p-3 text-xs text-[#848E9C]">
                                旧“加仓风险预算”字段已停用，仅为旧客户端和回滚保留。
                                普通跟单加仓按领航员比例执行；不足交易所真实最小量时直接忽略，
                                不会向上提升或被该字段缩量。
                              </div>
                            </div>
                          )}
                          <div
                            className={`grid grid-cols-2 gap-3 border-t border-[#2B3139] pt-3 ${atrStructureVisibilityClass}`}
                          >
                            <label
                              hidden
                              className="text-xs text-[#848E9C] col-span-2"
                            >
                              重入决策模式
                              <select
                                value={formData.risk_reentry_decision_mode}
                                onChange={(e) => {
                                  const mode = e.target
                                    .value as FormState['risk_reentry_decision_mode']
                                  setFormData((prev) => ({
                                    ...prev,
                                    risk_reentry_decision_mode: mode,
                                    ...(mode === 'ai_guarded'
                                      ? {
                                          risk_unprotectable_action:
                                            prev.risk_unprotectable_action,
                                          risk_reentry_ratio: Math.min(
                                            prev.risk_reentry_ratio,
                                            50
                                          ),
                                          risk_max_reentries: Math.min(
                                            prev.risk_max_reentries,
                                            2
                                          ),
                                        }
                                      : {}),
                                  }))
                                }}
                                className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                              >
                                <option value="ai_guarded">
                                  AI 判断 + 代码风控（推荐）
                                </option>
                                {loadedLegacyReentry && (
                                  <option value="legacy_rule">
                                    旧规则（已废弃，仅本存量配置可保留）
                                  </option>
                                )}
                                <option value="disabled">不重入</option>
                              </select>
                              {loadedLegacyReentry &&
                                formData.risk_reentry_decision_mode ===
                                  'legacy_rule' && (
                                  <div className="mt-2 rounded border border-[#F0B90B] bg-[#F0B90B]/10 p-2 text-xs text-[#F0B90B]">
                                    此交易员仍在使用已废弃旧规则。AI
                                    不会失败回退旧规则；建议迁移到
                                    ai_guarded，或选择“不重入”。
                                    <button
                                      type="button"
                                      onClick={() =>
                                        setFormData((prev) => ({
                                          ...prev,
                                          risk_reentry_decision_mode:
                                            'ai_guarded',
                                          risk_reentry_ratio: Math.min(
                                            prev.risk_reentry_ratio,
                                            50
                                          ),
                                          risk_max_reentries: Math.min(
                                            prev.risk_max_reentries,
                                            2
                                          ),
                                          risk_unprotectable_action:
                                            prev.risk_unprotectable_action,
                                        }))
                                      }
                                      className="ml-2 underline"
                                    >
                                      迁移到 AI 模式
                                    </button>
                                  </div>
                                )}
                            </label>
                            {[
                              ['risk_account_pct', '单次尝试风险 %'],
                              [
                                'risk_cycle_loss_budget_pct',
                                '单周期累计风险 %',
                              ],
                              [
                                'risk_portfolio_loss_budget_pct',
                                '全账户组合风险 %',
                              ],
                              ['risk_round_trip_fee_bps', '往返手续费预算 bps'],
                            ].map(([field, label]) => (
                              <label
                                key={field}
                                className="text-xs text-[#848E9C]"
                              >
                                {label}
                                <input
                                  type="number"
                                  min={
                                    field === 'risk_round_trip_fee_bps'
                                      ? 0
                                      : 0.1
                                  }
                                  max={
                                    field === 'risk_round_trip_fee_bps'
                                      ? 100
                                      : 20
                                  }
                                  step="0.1"
                                  value={
                                    formData[field as keyof FormState] as number
                                  }
                                  onChange={(e) =>
                                    handleInputChange(
                                      field as keyof FormState,
                                      Number(e.target.value)
                                    )
                                  }
                                  className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                />
                              </label>
                            ))}
                          </div>
                          {formData.risk_account_pct > 4 && (
                            <div
                              className={`p-2 bg-[#F6465D11] border border-[#F6465D44] rounded text-xs text-[#F6465D] ${atrStructureVisibilityClass}`}
                            >
                              高风险：单次尝试风险超过 4%；超过 8%
                              保存时必须输入数值二次确认。
                            </div>
                          )}

                          {reentryControlsEnabled &&
                            formData.risk_reentry_decision_mode ===
                              'ai_guarded' && (
                              <div
                                className={`grid grid-cols-2 gap-3 border border-[#2B3139] rounded p-3 ${atrStructureVisibilityClass}`}
                              >
                                {[
                                  [
                                    'risk_ai_confidence_threshold',
                                    'AI 入场置信度 %',
                                    70,
                                    95,
                                  ],
                                  [
                                    'risk_ai_min_review_seconds',
                                    '最短复查间隔（秒）',
                                    300,
                                    7200,
                                  ],
                                  [
                                    'risk_ai_daily_call_limit',
                                    '24 小时 AI 调用上限',
                                    1,
                                    null,
                                  ],
                                  [
                                    'risk_ai_lifecycle_call_limit',
                                    '单候选 AI 调用上限',
                                    1,
                                    null,
                                  ],
                                ].map(([field, label, min, max]) => (
                                  <label
                                    key={String(field)}
                                    className="text-xs text-[#848E9C]"
                                  >
                                    {label}
                                    <input
                                      type="number"
                                      min={Number(min)}
                                      max={
                                        max == null ? undefined : Number(max)
                                      }
                                      value={
                                        formData[
                                          field as keyof FormState
                                        ] as number
                                      }
                                      onChange={(e) =>
                                        handleInputChange(
                                          field as keyof FormState,
                                          Number(e.target.value)
                                        )
                                      }
                                      className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                    />
                                  </label>
                                ))}
                                <div className="col-span-2 text-[11px] text-[#F0B90B]">
                                  两个上限按「单个候选」统计并真实生效：达到上限后不再发起付费模型调用，并记录
                                  AI_BUDGET_SUSPENDED
                                  事件。24小时上限为滚动窗口，会自动恢复；单候选上限达到后该候选不再复查。已建立的止损保护与领航员平仓跟随不受影响。
                                </div>
                                <p className="col-span-2 text-xs text-[#848E9C]">
                                  WAIT
                                  不发邮件；事件、心跳退避和关注区间会持续触发复查，AI
                                  不可绕过仓位、预算和保护预检。
                                </p>
                              </div>
                            )}

                          {/* ATR 波动参数 */}
                          <div
                            className={`border-t border-[#2B3139] pt-3 ${atrStructureVisibilityClass}`}
                          >
                            <div className="flex items-center justify-between mb-2">
                              <div>
                                <label className="text-sm text-[#EAECEF]">
                                  ATR 波动参数
                                </label>
                                <p className="text-xs text-[#848E9C]">
                                  止损距离基线 =
                                  倍数×ATR，自动适应不同币种波动率（默认
                                  2.0，抗噪主力线）
                                </p>
                              </div>
                            </div>
                            {formData.risk_policy_version >= 4 && (
                              <div className="grid grid-cols-2 gap-3">
                                <div>
                                  <label className="text-xs text-[#848E9C] block mb-1">
                                    ATR 倍数
                                  </label>
                                  <input
                                    type="number"
                                    min="1.0"
                                    max="3.0"
                                    step="0.1"
                                    value={formData.risk_atr_multiplier}
                                    onChange={(e) =>
                                      handleInputChange(
                                        'risk_atr_multiplier',
                                        parseFloat(e.target.value) || 2.0
                                      )
                                    }
                                    className="w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] focus:border-[#F0B90B] focus:outline-none text-sm"
                                  />
                                </div>
                                <div>
                                  <label className="text-xs text-[#848E9C] block mb-1">
                                    时间周期
                                  </label>
                                  <select
                                    value={formData.risk_atr_timeframe}
                                    onChange={(e) =>
                                      handleInputChange(
                                        'risk_atr_timeframe',
                                        e.target.value
                                      )
                                    }
                                    className="w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] focus:border-[#F0B90B] focus:outline-none text-sm"
                                  >
                                    <option value="15m">15 分钟</option>
                                    <option value="1h">1 小时</option>
                                    <option value="4h">4 小时</option>
                                  </select>
                                </div>
                              </div>
                            )}
                          </div>

                          {/* 杠杆兜底 / 保证金止损上限（v3 与 v4 共用 risk_leverage_max_loss） */}
                          {
                            <div
                              className={`border-t border-[#2B3139] pt-3 ${atrStructureVisibilityClass}`}
                            >
                              <div className="flex items-center justify-between mb-2">
                                <div>
                                  <label className="text-sm text-[#EAECEF]">
                                    仓位保证金亏损预警线
                                  </label>
                                  <p className="text-xs text-[#848E9C]">
                                    预计总损失（含手续费和滑点）占初始保证金的比例超过该值时记录并告警。默认开启
                                    50%
                                  </p>
                                </div>
                                <button
                                  type="button"
                                  onClick={() =>
                                    handleInputChange(
                                      'risk_leverage_fallback',
                                      !formData.risk_leverage_fallback
                                    )
                                  }
                                  className={`w-12 h-6 rounded-full transition-colors ${formData.risk_leverage_fallback ? 'bg-[#F0B90B]' : 'bg-[#2B3139]'}`}
                                >
                                  <div
                                    className={`w-5 h-5 rounded-full bg-white shadow transition-transform ${formData.risk_leverage_fallback ? 'translate-x-6' : 'translate-x-0.5'}`}
                                  />
                                </button>
                              </div>
                              {formData.risk_leverage_fallback && (
                                <div>
                                  <label className="text-xs text-[#848E9C] block mb-1">
                                    保证金亏损预警线{' '}
                                    <span className="text-[#F0B90B]">
                                      {formData.risk_leverage_max_loss.toFixed(
                                        0
                                      )}
                                      %
                                    </span>
                                  </label>
                                  <input
                                    type="range"
                                    min="10"
                                    max="100"
                                    step="5"
                                    value={formData.risk_leverage_max_loss}
                                    onChange={(e) =>
                                      handleInputChange(
                                        'risk_leverage_max_loss',
                                        parseFloat(e.target.value)
                                      )
                                    }
                                    className="w-full accent-[#F0B90B]"
                                  />
                                  {formData.risk_policy_version >= 4 &&
                                    (formData.risk_stop_priority ===
                                    'account_cap' ? (
                                      <p className="text-xs text-[#F0B90B] mt-1">
                                        当前止损优先级为「账户上限优先」：该比例是硬上限，会收紧止损距离。示例：20x
                                        杠杆、上限 50% →
                                        含费用后的允许反向波动约 2.5%
                                      </p>
                                    ) : (
                                      <p className="text-xs text-[#848E9C] mt-1">
                                        当前止损优先级为「波动率优先」：该比例只用于预警，不再收紧止损距离。它换算出的距离与杠杆成反比（50x
                                        约 1.3×ATR、100x 约
                                        0.7×ATR），用它取严会把高杠杆止损压进噪音区，因此止损距离改由
                                        ATR/结构决定，真正的硬约束是清算安全线与账户风险预算。高杠杆仓位超出本预警线属预期
                                      </p>
                                    ))}
                                </div>
                              )}
                            </div>
                          }

                          {/* v5 不可保护处置 */}
                          {formData.risk_policy_version >= 4 && (
                            <div
                              className={`border-t border-[#2B3139] pt-3 ${atrStructureVisibilityClass}`}
                            >
                              <label className="text-sm text-[#EAECEF] block mb-1">
                                无法建立保护单时的处置
                              </label>
                              <p className="text-xs text-[#848E9C] mt-1">
                                普通跟单继续开仓、加仓、减仓和平仓；保护失败会告警并持续重试，不会因此主动平仓。
                                真实止损触发后停止本轮开仓和加仓，等待领航员下一轮；本轮不自动买回。
                              </p>
                            </div>
                          )}

                          {/* Dormant legacy reentry values remain saved for compatibility. */}
                          <div
                            hidden
                            style={{ display: 'none' }}
                            className={`border-t border-[#2B3139] pt-3 ${atrStructureVisibilityClass}`}
                          >
                            <div className="flex items-center justify-between mb-2">
                              <div>
                                <label className="text-sm text-[#EAECEF]">
                                  二次进场（高级）
                                </label>
                                <p className="text-xs text-[#848E9C]">
                                  {formData.risk_reentry_decision_mode ===
                                  'ai_guarded'
                                    ? '完全平仓后持续观察，AI 判断反转，代码负责预算、幂等与保护'
                                    : '存量硬规则恢复带（仅兼容旧配置）'}
                                </p>
                              </div>
                              <button
                                type="button"
                                onClick={() =>
                                  handleInputChange(
                                    'risk_reentry_enabled',
                                    !formData.risk_reentry_enabled
                                  )
                                }
                                className={`w-12 h-6 rounded-full transition-colors ${formData.risk_reentry_enabled ? 'bg-[#F0B90B]' : 'bg-[#2B3139]'}`}
                              >
                                <div
                                  className={`w-5 h-5 rounded-full bg-white shadow transition-transform ${formData.risk_reentry_enabled ? 'translate-x-6' : 'translate-x-0.5'}`}
                                />
                              </button>
                            </div>
                            {formData.risk_reentry_enabled && (
                              <>
                                <div className="grid grid-cols-2 gap-3">
                                  <div>
                                    <label className="text-xs text-[#848E9C] block mb-1">
                                      重入最大名义上限（× 上次止损尝试）{' '}
                                      <span className="text-[#F0B90B]">
                                        {formData.risk_reentry_ratio.toFixed(0)}
                                        %
                                      </span>
                                    </label>
                                    <input
                                      type="range"
                                      min="10"
                                      max={
                                        formData.risk_reentry_decision_mode ===
                                        'ai_guarded'
                                          ? 50
                                          : 100
                                      }
                                      step="10"
                                      value={formData.risk_reentry_ratio}
                                      onChange={(e) =>
                                        handleInputChange(
                                          'risk_reentry_ratio',
                                          parseFloat(e.target.value)
                                        )
                                      }
                                      className="w-full accent-[#F0B90B]"
                                    />
                                  </div>
                                  <label className="text-xs text-[#848E9C]">
                                    AI 重入固定最低金额（USDT）
                                    <input
                                      type="number"
                                      min="0"
                                      step="1"
                                      value={formData.risk_reentry_min_notional}
                                      onChange={(e) =>
                                        handleInputChange(
                                          'risk_reentry_min_notional',
                                          Math.max(0, Number(e.target.value))
                                        )
                                      }
                                      className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                    />
                                    <span className="mt-1 block text-[10px] text-[#5E6673]">
                                      0=仅交易所实时最低额；大于 0
                                      时取本值与交易所最低额的较大者，且永不超过原止损仓位
                                    </span>
                                  </label>
                                </div>
                                {formData.risk_reentry_decision_mode ===
                                  'ai_guarded' && (
                                  <div className="mt-3 grid grid-cols-2 gap-3">
                                    <label className="text-xs text-[#848E9C]">
                                      最大重入次数
                                      <input
                                        type="number"
                                        min="0"
                                        max="2"
                                        value={formData.risk_max_reentries}
                                        onChange={(e) =>
                                          handleInputChange(
                                            'risk_max_reentries',
                                            Number(e.target.value)
                                          )
                                        }
                                        className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                      />
                                    </label>
                                    <label className="text-xs text-[#848E9C]">
                                      AI 观察期（分钟）
                                      <input
                                        type="number"
                                        min="5"
                                        max="10080"
                                        value={
                                          formData.risk_watch_timeout_minutes
                                        }
                                        onChange={(e) =>
                                          handleInputChange(
                                            'risk_watch_timeout_minutes',
                                            Number(e.target.value)
                                          )
                                        }
                                        className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                      />
                                    </label>
                                    <label className="col-span-2 text-xs text-[#848E9C]">
                                      邮件级别
                                      <select
                                        value={formData.risk_notification_level}
                                        onChange={(e) =>
                                          handleInputChange(
                                            'risk_notification_level',
                                            e.target.value
                                          )
                                        }
                                        className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                      >
                                        <option value="important">
                                          重要（推荐，WAIT 不发送）
                                        </option>
                                        <option value="critical">
                                          仅安全故障
                                        </option>
                                        <option value="verbose">
                                          详细（包含决策变化）
                                        </option>
                                      </select>
                                    </label>
                                  </div>
                                )}
                                {formData.risk_policy_version >= 4 &&
                                  formData.risk_reentry_decision_mode ===
                                    'legacy_rule' && (
                                    <div className="grid grid-cols-2 gap-3 mt-3">
                                      <label className="text-xs text-[#848E9C]">
                                        最大重入次数
                                        <input
                                          type="number"
                                          min="0"
                                          max="10"
                                          value={formData.risk_max_reentries}
                                          onChange={(e) =>
                                            handleInputChange(
                                              'risk_max_reentries',
                                              Number(e.target.value)
                                            )
                                          }
                                          className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                        />
                                      </label>
                                      <label className="text-xs text-[#848E9C]">
                                        恢复带（ATR）
                                        <input
                                          type="number"
                                          min="0"
                                          max="3"
                                          step="0.1"
                                          value={formData.risk_reentry_band_atr}
                                          onChange={(e) =>
                                            handleInputChange(
                                              'risk_reentry_band_atr',
                                              Number(e.target.value)
                                            )
                                          }
                                          className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                        />
                                      </label>
                                      <label className="text-xs text-[#848E9C]">
                                        冷却时间（秒）
                                        <input
                                          type="number"
                                          min="0"
                                          max="86400"
                                          value={
                                            formData.risk_reentry_cooldown_seconds
                                          }
                                          onChange={(e) =>
                                            handleInputChange(
                                              'risk_reentry_cooldown_seconds',
                                              Number(e.target.value)
                                            )
                                          }
                                          className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                        />
                                      </label>
                                      <label className="text-xs text-[#848E9C]">
                                        最大追价（ATR）
                                        <input
                                          type="number"
                                          min="0"
                                          max="2"
                                          step="0.1"
                                          value={
                                            formData.risk_reentry_max_chase_atr
                                          }
                                          onChange={(e) =>
                                            handleInputChange(
                                              'risk_reentry_max_chase_atr',
                                              Number(e.target.value)
                                            )
                                          }
                                          className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                        />
                                      </label>
                                      <label className="text-xs text-[#848E9C]">
                                        最大波动扩张倍数
                                        <input
                                          type="number"
                                          min="1"
                                          max="10"
                                          step="0.1"
                                          value={
                                            formData.risk_reentry_max_atr_expansion
                                          }
                                          onChange={(e) =>
                                            handleInputChange(
                                              'risk_reentry_max_atr_expansion',
                                              Number(e.target.value)
                                            )
                                          }
                                          className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                        />
                                      </label>
                                      <label className="text-xs text-[#848E9C]">
                                        观察超时（分钟，0=直到平仓）
                                        <input
                                          type="number"
                                          min="0"
                                          value={
                                            formData.risk_watch_timeout_minutes
                                          }
                                          onChange={(e) =>
                                            handleInputChange(
                                              'risk_watch_timeout_minutes',
                                              Number(e.target.value)
                                            )
                                          }
                                          className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                        />
                                      </label>
                                      <label className="text-xs text-[#848E9C]">
                                        最小恢复幅度（ATR，0=关闭）
                                        <input
                                          type="number"
                                          min="0"
                                          max="3"
                                          step="0.1"
                                          value={
                                            formData.risk_reentry_min_recovery_atr
                                          }
                                          onChange={(e) =>
                                            handleInputChange(
                                              'risk_reentry_min_recovery_atr',
                                              Number(e.target.value)
                                            )
                                          }
                                          className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                        />
                                      </label>
                                      <label className="text-xs text-[#848E9C]">
                                        冷却递增倍率（第N次×倍率^N）
                                        <input
                                          type="number"
                                          min="1"
                                          max="10"
                                          step="0.5"
                                          value={
                                            formData.risk_reentry_cooldown_escalation
                                          }
                                          onChange={(e) =>
                                            handleInputChange(
                                              'risk_reentry_cooldown_escalation',
                                              Number(e.target.value)
                                            )
                                          }
                                          className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                        />
                                      </label>
                                      <label className="text-xs text-[#848E9C]">
                                        恢复幅度递增倍率
                                        <input
                                          type="number"
                                          min="1"
                                          max="10"
                                          step="0.1"
                                          value={
                                            formData.risk_reentry_recovery_escalation
                                          }
                                          onChange={(e) =>
                                            handleInputChange(
                                              'risk_reentry_recovery_escalation',
                                              Number(e.target.value)
                                            )
                                          }
                                          className="mt-1 w-full px-2 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF]"
                                        />
                                      </label>
                                      <label className="text-xs text-[#848E9C] flex items-center justify-between col-span-2 pt-1">
                                        <span>
                                          噪音档仍允许重入
                                          <span className="block text-[#5E6673]">
                                            止损距离/ATR &lt; 0.3
                                            的高杠杆窄止损档默认禁止重入（易被噪音反复扫损，0.3~0.5
                                            为谨慎档自动加严确认）；打开表示接受该风险、按谨慎档放行
                                          </span>
                                        </span>
                                        <button
                                          type="button"
                                          onClick={() =>
                                            handleInputChange(
                                              'risk_reentry_noise_override',
                                              !formData.risk_reentry_noise_override
                                            )
                                          }
                                          className={`w-12 h-6 rounded-full transition-colors flex-shrink-0 ml-3 ${formData.risk_reentry_noise_override ? 'bg-[#F0B90B]' : 'bg-[#2B3139]'}`}
                                        >
                                          <div
                                            className={`w-5 h-5 rounded-full bg-white shadow transition-transform ${formData.risk_reentry_noise_override ? 'translate-x-6' : 'translate-x-0.5'}`}
                                          />
                                        </button>
                                      </label>
                                    </div>
                                  )}
                                {formData.risk_policy_version >= 4 &&
                                  formData.risk_reentry_decision_mode ===
                                    'legacy_rule' && (
                                    <p className="text-xs text-[#848E9C] mt-2 leading-relaxed">
                                      <span className="text-[#F0B90B]">
                                        ⚙ v5 确认式重入：
                                      </span>
                                      价格须从止损价恢复至少 N×ATR
                                      并越过保守锚点（止损时刻与当前领航员均价的较优者），且连续多次采样均满足条件才重入（防单
                                      tick 假突破）；
                                      第二次及之后的重入冷却时间与恢复幅度按倍率递增；
                                      重入前会预检新仓位可保护性，无法建立有效止损时放弃重入。
                                    </p>
                                  )}
                              </>
                            )}
                          </div>

                          {/* 风控说明 */}
                          <div
                            className={`p-3 bg-[#1E2329] border border-[#F0B90B33] rounded flex items-start gap-2 ${atrStructureVisibilityClass}`}
                          >
                            <svg
                              xmlns="http://www.w3.org/2000/svg"
                              className="w-4 h-4 text-[#F0B90B] mt-0.5 flex-shrink-0"
                              viewBox="0 0 24 24"
                              fill="none"
                              stroke="currentColor"
                              strokeWidth="2"
                            >
                              <circle cx="12" cy="12" r="10" />
                              <line x1="12" x2="12" y1="8" y2="12" />
                              <line x1="12" x2="12.01" y1="16" y2="16" />
                            </svg>
                            <span className="text-xs text-[#848E9C]">
                              普通跟单按领航员开仓、加仓、减仓和平仓变化执行，不受
                              AI
                              风险预算缩量。首次开仓不足交易所真实最低量时只提升到最低有效量；
                              微量加仓、部分减仓不足门槛时直接记录跳过。保护单按关键位、
                              ATR
                              与账户/交易员单仓亏损上限计算并由执行交易所托管，
                              普通保护失败只告警重试；真实止损或强平安全线触发才退出，本轮不再入场。
                            </span>
                          </div>
                        </>
                      )}
                    </div>
                  )}
                </div>
              )}
            </div>
          </div>

          {/* Trading Parameters */}
          <div className="bg-[#0B0E11] border border-[#2B3139] rounded-lg p-5">
            <h3 className="text-lg font-semibold text-[#EAECEF] mb-5 flex items-center gap-2">
              <span className="text-[#F0B90B]">4</span> 交易参数
            </h3>
            <div className="space-y-4">
              <div className="grid grid-cols-2 gap-4">
                <div>
                  <label className="text-sm text-[#EAECEF] block mb-2">
                    保证金模式
                  </label>
                  <div className="flex gap-2">
                    <button
                      type="button"
                      onClick={() => handleInputChange('is_cross_margin', true)}
                      className={`flex-1 px-3 py-2 rounded text-sm ${
                        formData.is_cross_margin
                          ? 'bg-[#F0B90B] text-black'
                          : 'bg-[#0B0E11] text-[#848E9C] border border-[#2B3139]'
                      }`}
                    >
                      全仓
                    </button>
                    <button
                      type="button"
                      onClick={() =>
                        handleInputChange('is_cross_margin', false)
                      }
                      className={`flex-1 px-3 py-2 rounded text-sm ${
                        !formData.is_cross_margin
                          ? 'bg-[#F0B90B] text-black'
                          : 'bg-[#0B0E11] text-[#848E9C] border border-[#2B3139]'
                      }`}
                    >
                      逐仓
                    </button>
                  </div>
                </div>
                <div>
                  <label className="text-sm text-[#EAECEF] block mb-2">
                    {t('aiScanInterval', language)}
                  </label>
                  <input
                    type="number"
                    value={formData.scan_interval_minutes}
                    onChange={(e) => {
                      const parsedValue = Number(e.target.value)
                      const safeValue = Number.isFinite(parsedValue)
                        ? Math.max(3, parsedValue)
                        : 3
                      handleInputChange('scan_interval_minutes', safeValue)
                    }}
                    className="w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] focus:border-[#F0B90B] focus:outline-none"
                    min="3"
                    max="60"
                    step="1"
                  />
                  <p className="text-xs text-gray-500 mt-1">
                    {t('scanIntervalRecommend', language)}
                  </p>
                </div>
              </div>

              {/* Competition visibility */}
              <div>
                <label className="text-sm text-[#EAECEF] block mb-2">
                  竞技场显示
                </label>
                <div className="flex gap-2">
                  <button
                    type="button"
                    onClick={() =>
                      handleInputChange('show_in_competition', true)
                    }
                    className={`flex-1 px-3 py-2 rounded text-sm ${
                      formData.show_in_competition
                        ? 'bg-[#F0B90B] text-black'
                        : 'bg-[#0B0E11] text-[#848E9C] border border-[#2B3139]'
                    }`}
                  >
                    显示
                  </button>
                  <button
                    type="button"
                    onClick={() =>
                      handleInputChange('show_in_competition', false)
                    }
                    className={`flex-1 px-3 py-2 rounded text-sm ${
                      !formData.show_in_competition
                        ? 'bg-[#F0B90B] text-black'
                        : 'bg-[#0B0E11] text-[#848E9C] border border-[#2B3139]'
                    }`}
                  >
                    隐藏
                  </button>
                </div>
                <p className="text-xs text-[#848E9C] mt-1">
                  隐藏后将不在竞技场页面显示此交易员
                </p>
              </div>

              {/* Initial Balance (Edit mode only) */}
              {isEditMode && (
                <div>
                  <div className="flex items-center justify-between mb-2">
                    <label className="text-sm text-[#EAECEF]">
                      初始余额 ($)
                    </label>
                    <button
                      type="button"
                      onClick={handleFetchCurrentBalance}
                      disabled={isFetchingBalance}
                      className="px-3 py-1 text-xs bg-[#F0B90B] text-black rounded hover:bg-[#E1A706] transition-colors disabled:bg-[#848E9C] disabled:cursor-not-allowed"
                    >
                      {isFetchingBalance ? '获取中...' : '获取当前余额'}
                    </button>
                  </div>
                  <input
                    type="number"
                    value={formData.initial_balance || 0}
                    onChange={(e) =>
                      handleInputChange(
                        'initial_balance',
                        Number(e.target.value)
                      )
                    }
                    className="w-full px-3 py-2 bg-[#0B0E11] border border-[#2B3139] rounded text-[#EAECEF] focus:border-[#F0B90B] focus:outline-none"
                    min="100"
                    step="0.01"
                  />
                  <p className="text-xs text-[#848E9C] mt-1">
                    用于手动更新初始余额基准（例如充值/提现后）
                  </p>
                  {balanceFetchError && (
                    <p className="text-xs text-red-500 mt-1">
                      {balanceFetchError}
                    </p>
                  )}
                </div>
              )}

              {/* Create mode info */}
              {!isEditMode && (
                <div className="p-3 bg-[#1E2329] border border-[#2B3139] rounded flex items-center gap-2">
                  <svg
                    xmlns="http://www.w3.org/2000/svg"
                    className="w-4 h-4 text-[#F0B90B]"
                    viewBox="0 0 24 24"
                    fill="none"
                    stroke="currentColor"
                    strokeWidth="2"
                    strokeLinecap="round"
                    strokeLinejoin="round"
                  >
                    <circle cx="12" cy="12" r="10" />
                    <line x1="12" x2="12" y1="8" y2="12" />
                    <line x1="12" x2="12.01" y1="16" y2="16" />
                  </svg>
                  <span className="text-sm text-[#848E9C]">
                    系统将自动获取您的账户净值作为初始余额
                  </span>
                </div>
              )}
            </div>
          </div>
        </div>

        {/* Footer */}
        <div className="flex justify-end gap-3 p-6 border-t border-[#2B3139] bg-gradient-to-r from-[#1E2329] to-[#252B35] sticky bottom-0 z-10 rounded-b-xl">
          <button
            onClick={onClose}
            className="px-6 py-3 bg-[#2B3139] text-[#EAECEF] rounded-lg hover:bg-[#404750] transition-all duration-200 border border-[#404750]"
          >
            取消
          </button>
          {onSave && (
            <button
              onClick={handleSave}
              disabled={
                isSaving ||
                !formData.trader_name ||
                !formData.ai_model ||
                !formData.exchange_id ||
                !formData.strategy_id
              }
              className="px-8 py-3 bg-gradient-to-r from-[#F0B90B] to-[#E1A706] text-black rounded-lg hover:from-[#E1A706] hover:to-[#D4951E] transition-all duration-200 disabled:bg-[#848E9C] disabled:cursor-not-allowed font-medium shadow-lg"
            >
              {isSaving ? '保存中...' : isEditMode ? '保存修改' : '创建交易员'}
            </button>
          )}
        </div>
      </div>

      {/* Binance 全局共享凭证 Modal（嵌套在 TraderConfigModal 内，方便用户在配置 Binance 跟单时直接配置凭证） */}
      <BinanceGlobalCredsModal
        isOpen={showBinanceCredsModal}
        onClose={() => {
          setShowBinanceCredsModal(false)
          // 关闭后刷新一次凭证状态，立即反映新值
          setRefreshGlobalCredsTick((n) => n + 1)
        }}
      />
      <FollowCoinCredsModal
        isOpen={showFollowCoinCredsModal}
        onClose={() => {
          setShowFollowCoinCredsModal(false)
          setRefreshGlobalCredsTick((n) => n + 1)
        }}
      />
    </div>
  )
}
