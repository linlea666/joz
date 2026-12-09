import { EntryPolicyThresholds } from './EntryPolicyThresholds'
import { useState, useEffect, type ChangeEvent } from 'react'
import type {
  AIModel,
  Exchange,
  CreateTraderRequest,
  Strategy,
  TraderConfigData,
  CopyTradingConfig,
} from '../../types'
import { DEFAULT_COPY_TRADING_CONFIG } from '../../types'
import { useLanguage } from '../../contexts/LanguageContext'
import { t } from '../../i18n/translations'
import {
  Pencil,
  Plus,
  X as IconX,
  Sparkles,
  ExternalLink,
  UserPlus,
} from 'lucide-react'
import { httpClient } from '../../lib/httpClient'
import { api } from '../../lib/api'
import { toast } from 'sonner'
import { useCopyTradeProfiles } from '../../hooks/useCopyTradeProfiles'
import { NofxSelect } from '../ui/select'
import { getShortName } from './utils'
import { confirmToast } from '../../lib/notify'
import {
  applyNumericInputs,
  numericInputsFromConfig,
  parseDecimal,
  presetOverwritesNotes,
  validateCopyTradeForm,
  type CopyNumericField,
  type CopyNumericInputs,
  type CopyValidationIssue,
} from './copyTradeForm'

const CHANNEL_PROFILE_TEMPLATE_ZH = `发单格式：
- 常见噪音（忽略）：
- 黑话对照：
- 图片/卡片约定：`

const CHANNEL_PROFILE_TEMPLATE_EN = `How they post entries:
- Noise to ignore:
- Slang:
- Images / cards:`

function getStrategyAIConfig(strategy: Strategy) {
  return (
    strategy.config.ai_config ||
    (strategy.config.coin_source && strategy.config.risk_control
      ? {
          coin_source: strategy.config.coin_source,
          risk_control: strategy.config.risk_control,
        }
      : null)
  )
}

// Exchange registration link configuration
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
// Internal form state type
interface FormState {
  trader_id?: string
  trader_name: string
  ai_model: string
  exchange_id: string
  strategy_id: string
  is_cross_margin: boolean
  show_in_competition: boolean
  scan_interval_minutes: number
  trader_type: string // 'ai_scan' | 'copy_trading'
}

function parseCopyConfig(raw?: string): CopyTradingConfig {
  if (!raw) return { ...DEFAULT_COPY_TRADING_CONFIG }
  try {
    const cfg: CopyTradingConfig = {
      ...DEFAULT_COPY_TRADING_CONFIG,
      ...JSON.parse(raw),
    }
    // Legacy configs stored 0 for "default cap"; the backend now applies the
    // default 30000 to them, so show the value that is actually in effect.
    if (!(cfg.max_position_notional_usd > 0)) {
      cfg.max_position_notional_usd =
        DEFAULT_COPY_TRADING_CONFIG.max_position_notional_usd
    }
    return cfg
  } catch {
    return { ...DEFAULT_COPY_TRADING_CONFIG }
  }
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

export function TraderConfigModal({
  isOpen,
  onClose,
  traderData,
  isEditMode = false,
  availableModels = [],
  availableExchanges = [],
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
    scan_interval_minutes: 15,
    trader_type: 'ai_scan',
  })
  const [copyConfig, setCopyConfig] = useState<CopyTradingConfig>({
    ...DEFAULT_COPY_TRADING_CONFIG,
  })
  const [entryTimeoutInput, setEntryTimeoutInput] = useState(
    String(DEFAULT_COPY_TRADING_CONFIG.entry_timeout_minutes)
  )
  // Alwayswin AI provisional stop settings, edited as text (blank means 0).
  const [provisionalPctInput, setProvisionalPctInput] = useState('0')
  const [provisionalAlertInput, setProvisionalAlertInput] = useState('0')
  // Numeric copy settings are edited as text: a cleared input stays blank
  // (and blocks saving) instead of silently becoming 0.
  const [numericInputs, setNumericInputs] = useState<CopyNumericInputs>(() =>
    numericInputsFromConfig(DEFAULT_COPY_TRADING_CONFIG)
  )
  const [isSaving, setIsSaving] = useState(false)
  const [isGeneratingProfile, setIsGeneratingProfile] = useState(false)
  const [strategies, setStrategies] = useState<Strategy[]>([])

  const isCopyTrading = formData.trader_type === 'copy_trading'

  const { profiles, error: profilesError } = useCopyTradeProfiles(
    isOpen && isCopyTrading
  )
  const selectedPreset = profiles.find(
    (p) => p.id === (copyConfig.interpretation_profile || 'default')
  )

  // Fetch the user's strategy list
  useEffect(() => {
    const fetchStrategies = async () => {
      try {
        const result = await httpClient.get<{ strategies: Strategy[] }>(
          '/api/strategies'
        )
        if (result.success && result.data?.strategies) {
          const strategyList = result.data.strategies
          setStrategies(strategyList)
          // If no strategy is selected, default to the active strategy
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

  useEffect(() => {
    if (traderData) {
      setFormData({
        ...traderData,
        strategy_id: traderData.strategy_id || '',
        trader_type: traderData.trader_type || 'ai_scan',
      })
      const parsedCopyConfig = parseCopyConfig(traderData.copy_trading_config)
      setCopyConfig(parsedCopyConfig)
      setNumericInputs(numericInputsFromConfig(parsedCopyConfig))
      setEntryTimeoutInput(String(parsedCopyConfig.entry_timeout_minutes))
      setProvisionalPctInput(
        String(parsedCopyConfig.alwayswin_provisional_sl_pct ?? 0)
      )
      setProvisionalAlertInput(
        String(parsedCopyConfig.alwayswin_provisional_sl_alert_minutes ?? 0)
      )
    } else if (!isEditMode) {
      setFormData({
        trader_name: '',
        ai_model: availableModels[0]?.id || '',
        exchange_id: availableExchanges[0]?.id || '',
        strategy_id: '',
        is_cross_margin: true,
        show_in_competition: true,
        scan_interval_minutes: 15,
        trader_type: 'ai_scan',
      })
      setCopyConfig({ ...DEFAULT_COPY_TRADING_CONFIG })
      setNumericInputs(numericInputsFromConfig(DEFAULT_COPY_TRADING_CONFIG))
      setEntryTimeoutInput(
        String(DEFAULT_COPY_TRADING_CONFIG.entry_timeout_minutes)
      )
      setProvisionalPctInput('0')
      setProvisionalAlertInput('0')
    }
  }, [isOpen, traderData, isEditMode, availableModels, availableExchanges])

  if (!isOpen) return null
  const goldAvailable =
    copyConfig.interpretation_profile === 'alwayswin_v1' &&
    copyConfig.parse_images &&
    copyConfig.source_mode !== 'chroma' &&
    availableExchanges
      .find((ex) => ex.id === formData.exchange_id)
      ?.exchange_type?.toLowerCase() === 'okx'
  const alwayswinAIAvailable =
    copyConfig.interpretation_profile === 'alwayswin_v1' &&
    copyConfig.source_mode !== 'chroma'
  const splitAvailable =
    copyConfig.risk_mode === 'by_loss' &&
    availableExchanges
      .find((ex) => ex.id === formData.exchange_id)
      ?.exchange_type?.toLowerCase() === 'binance'
  const invalidEntryPolicy =
    (copyConfig.entry_policy === 'market_reference_split' ||
      copyConfig.entry_policy === 'market_reference_participate' ||
      copyConfig.market_dual_price_mode === 'market_then_limit') &&
    !splitAvailable
  const entryTimeoutMinutes = Number(entryTimeoutInput)
  // Go converts minutes to int64 nanoseconds; reject values that overflow it.
  const invalidEntryTimeout =
    entryTimeoutInput.trim() === '' ||
    !Number.isSafeInteger(entryTimeoutMinutes) ||
    entryTimeoutMinutes < 0 ||
    entryTimeoutMinutes > 153722867

  // Mirrors Go Validate: pct in [0,10], minutes an integer in [0,240].
  const provisionalOn = alwayswinAIAvailable && !!copyConfig.alwayswin_ai
  const provisionalPct =
    provisionalPctInput.trim() === '' ? 0 : Number(provisionalPctInput)
  const provisionalAlertMinutes =
    provisionalAlertInput.trim() === '' ? 0 : Number(provisionalAlertInput)
  const invalidProvisional =
    provisionalOn &&
    (!Number.isFinite(provisionalPct) ||
      provisionalPct < 0 ||
      provisionalPct > 10 ||
      !Number.isSafeInteger(provisionalAlertMinutes) ||
      provisionalAlertMinutes < 0 ||
      provisionalAlertMinutes > 240)

  const invalidMessageRules =
    !Number.isFinite(copyConfig.default_reduce_ratio ?? 50) ||
    (copyConfig.default_reduce_ratio ?? 50) <= 0 ||
    (copyConfig.default_reduce_ratio ?? 50) > 100 ||
    [
      copyConfig.open_signal_ttl_seconds,
      copyConfig.management_signal_ttl_seconds,
    ].some(
      (value) => !Number.isSafeInteger(value) || value < 0 || value > 9223372036
    )
  const unsupportedFields = !!copyConfig.reasoning_effort
  const copyErrors = validateCopyTradeForm(copyConfig, numericInputs)
  const hasCopyErrors = Object.keys(copyErrors).length > 0
  const fieldError = (issue?: CopyValidationIssue) =>
    issue ? (
      <p role="alert" className="text-xs text-nofx-danger mt-1">
        {t(`copytrade.validation.${issue}`, language)}
      </p>
    ) : null
  const numericInputProps = (field: CopyNumericField) => ({
    value: numericInputs[field],
    onChange: (e: ChangeEvent<HTMLInputElement>) => {
      const value = e.target.value
      setNumericInputs((prev) => ({ ...prev, [field]: value }))
      // Keep dependent displays (thresholds, hints) live; blank or malformed
      // text is held only in the input and blocks saving.
      const parsed = parseDecimal(value)
      if (parsed !== null) handleCopyConfigChange(field, parsed)
    },
    'aria-invalid': !!copyErrors[field],
  })

  const handleInputChange = (field: keyof FormState, value: any) => {
    setFormData((prev) => ({ ...prev, [field]: value }))
  }

  const handleExchangeChange = (exchangeId: string) => {
    setFormData((prev) => ({ ...prev, exchange_id: exchangeId }))
  }

  const handleCopyConfigChange = (
    field: keyof CopyTradingConfig,
    value: any
  ) => {
    setCopyConfig((prev) => ({ ...prev, [field]: value }))
  }

  const handlePresetChange = async (presetId: string) => {
    const preset = profiles.find((p) => p.id === presetId)
    if (!preset) return
    const recommended = preset.id === 'default' ? {} : preset.recommended_config
    if (
      presetOverwritesNotes(
        copyConfig.channel_notes,
        recommended.channel_notes,
        profiles.map((p) => p.recommended_config?.channel_notes)
      )
    ) {
      const ok = await confirmToast(
        t('copytrade.presetOverwriteMessage', language),
        {
          title: t('copytrade.presetOverwriteTitle', language),
          okText: t('copytrade.presetOverwriteConfirm', language),
          cancelText: t('cancel', language),
        }
      )
      if (!ok) return
    }
    setCopyConfig((prev) => ({
      ...prev,
      ...recommended,
      interpretation_profile: preset.id,
    }))
  }

  const handleSave = async () => {
    if (
      !onSave ||
      (isCopyTrading &&
        (invalidEntryTimeout ||
          invalidProvisional ||
          invalidEntryPolicy ||
          invalidMessageRules ||
          unsupportedFields ||
          hasCopyErrors))
    )
      return

    // Saving a running copy trader replaces its engine; spell out what that
    // does to in-flight messages before doing it.
    if (isEditMode && isCopyTrading && traderData?.is_running) {
      const ok = await confirmToast(
        t('copytrade.saveRunningMessage', language),
        {
          title: t('copytrade.saveRunningTitle', language),
          okText: t('copytrade.saveRunningConfirm', language),
          cancelText: t('cancel', language),
        }
      )
      if (!ok) return
    }

    setIsSaving(true)
    try {
      const saveData: CreateTraderRequest = {
        name: formData.trader_name,
        ai_model_id: formData.ai_model,
        exchange_id: formData.exchange_id,
        strategy_id: isCopyTrading ? '' : formData.strategy_id,
        is_cross_margin: formData.is_cross_margin,
        show_in_competition: formData.show_in_competition,
        scan_interval_minutes: formData.scan_interval_minutes,
        trader_type: formData.trader_type,
      }
      if (isCopyTrading) {
        saveData.copy_trading_config = JSON.stringify({
          ...applyNumericInputs(copyConfig, numericInputs),
          // The executor always rejects duplicate opens; the flag is not a
          // real switch, so never submit it as off.
          alwayswin_okx_gold: goldAvailable && !!copyConfig.alwayswin_okx_gold,
          alwayswin_ai: alwayswinAIAvailable && !!copyConfig.alwayswin_ai,
          // Only meaningful with the AI reading; otherwise always off.
          alwayswin_provisional_sl_pct: provisionalOn ? provisionalPct : 0,
          alwayswin_provisional_sl_alert_minutes: provisionalOn
            ? provisionalAlertMinutes
            : 0,
          duplicate_open_protection: true,
          entry_timeout_minutes: entryTimeoutMinutes,
          primary_channel_id: copyConfig.primary_channel_id.trim(),
          source_channel_ids: copyConfig.source_channel_ids?.filter(Boolean),
          source_author_ids: copyConfig.source_author_ids?.filter(Boolean),
          source_author_names: copyConfig.source_author_names?.filter(Boolean),
        })
      }

      await onSave(saveData)
    } catch (error) {
      console.error(t('saveFailed', language) + ':', error)
    } finally {
      setIsSaving(false)
    }
  }

  const selectedStrategy = strategies.find((s) => s.id === formData.strategy_id)

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black bg-opacity-50 backdrop-blur-sm p-4 overflow-y-auto">
      <div
        className="bg-nofx-bg-lighter border border-nofx-gold/20 rounded-xl shadow-2xl max-w-2xl w-full my-8"
        style={{ maxHeight: 'calc(100vh - 4rem)' }}
        onClick={(e) => e.stopPropagation()}
      >
        {/* Header */}
        <div className="flex items-center justify-between p-6 border-b border-nofx-gold/20 bg-nofx-bg-lighter sticky top-0 z-10 rounded-t-xl">
          <div className="flex items-center gap-3">
            <div className="w-10 h-10 rounded-lg bg-nofx-gold flex items-center justify-center text-white">
              {isEditMode ? (
                <Pencil className="w-5 h-5" />
              ) : (
                <Plus className="w-5 h-5" />
              )}
            </div>
            <div>
              <h2 className="text-xl font-bold text-nofx-text">
                {isEditMode
                  ? t('editTrader', language)
                  : t('createTrader', language)}
              </h2>
              <p className="text-sm text-nofx-text-muted mt-1">
                {isEditMode
                  ? t('editTraderConfig', language)
                  : t('selectStrategyAndConfigParams', language)}
              </p>
            </div>
          </div>
          <button
            onClick={onClose}
            className="w-8 h-8 rounded-lg text-nofx-text-muted hover:text-nofx-text hover:bg-nofx-bg-deeper transition-colors flex items-center justify-center"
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
          <div className="bg-nofx-bg border border-nofx-gold/20 rounded-lg p-5">
            <h3 className="text-lg font-semibold text-nofx-text mb-5 flex items-center gap-2">
              <span className="text-nofx-gold">1</span>{' '}
              {t('basicConfig', language)}
            </h3>
            <div className="space-y-4">
              {/* Trader type (fixed after creation) */}
              <div>
                <label className="text-sm text-nofx-text block mb-2">
                  {t('copytrade.traderType', language)}
                </label>
                <div className="flex gap-2">
                  <button
                    type="button"
                    disabled={isEditMode}
                    onClick={() => handleInputChange('trader_type', 'ai_scan')}
                    className={`flex-1 px-3 py-2 rounded text-sm ${
                      !isCopyTrading
                        ? 'bg-nofx-gold text-white'
                        : 'bg-nofx-bg-lighter text-nofx-text-muted border border-nofx-gold/20'
                    } ${isEditMode ? 'opacity-60 cursor-not-allowed' : ''}`}
                  >
                    {t('copytrade.typeAIScan', language)}
                  </button>
                  <button
                    type="button"
                    disabled={isEditMode}
                    onClick={() =>
                      handleInputChange('trader_type', 'copy_trading')
                    }
                    className={`flex-1 px-3 py-2 rounded text-sm ${
                      isCopyTrading
                        ? 'bg-nofx-gold text-white'
                        : 'bg-nofx-bg-lighter text-nofx-text-muted border border-nofx-gold/20'
                    } ${isEditMode ? 'opacity-60 cursor-not-allowed' : ''}`}
                  >
                    {t('copytrade.typeCopyTrading', language)}
                  </button>
                </div>
                {isCopyTrading && (
                  <p className="text-xs text-nofx-text-muted mt-1">
                    {t('copytrade.typeHint', language)}
                  </p>
                )}
              </div>
              <div>
                <label className="text-sm text-nofx-text block mb-2">
                  {t('traderNameRequired', language)}
                </label>
                <input
                  type="text"
                  value={formData.trader_name}
                  onChange={(e) =>
                    handleInputChange('trader_name', e.target.value)
                  }
                  className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text focus:border-nofx-gold focus:outline-none"
                  placeholder={t('enterTraderNamePlaceholder', language)}
                />
              </div>
              <div className="grid grid-cols-2 gap-4">
                <div>
                  <label className="text-sm text-nofx-text block mb-2">
                    {isCopyTrading
                      ? t('copytrade.parseModelLabel', language)
                      : t('aiModelRequired', language)}
                  </label>
                  <NofxSelect
                    value={formData.ai_model}
                    onChange={(val) => handleInputChange('ai_model', val)}
                    className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text"
                    options={availableModels.map((model) => ({
                      value: model.id,
                      label: getShortName(model.name || model.id).toUpperCase(),
                    }))}
                  />
                </div>
                <div>
                  <label className="text-sm text-nofx-text block mb-2">
                    {t('exchangeRequired', language)}
                  </label>
                  <NofxSelect
                    value={formData.exchange_id}
                    onChange={handleExchangeChange}
                    className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text"
                    options={availableExchanges.map((exchange) => ({
                      value: exchange.id,
                      label:
                        getShortName(
                          exchange.name || exchange.exchange_type || exchange.id
                        ).toUpperCase() +
                        (exchange.account_name
                          ? ` - ${exchange.account_name}`
                          : ''),
                    }))}
                  />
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
                          className="mt-2 inline-flex items-center gap-1.5 text-xs text-nofx-text-muted hover:text-nofx-gold transition-colors"
                        >
                          <UserPlus className="w-3.5 h-3.5" />
                          <span>{t('noExchangeAccount', language)}</span>
                          {regLink.hasReferral && (
                            <span className="px-1.5 py-0.5 bg-nofx-gold/10 text-nofx-gold rounded text-[10px]">
                              {t('discount', language)}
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

          {/* Copy Trading Config (replaces strategy for copy-trading traders) */}
          {isCopyTrading && (
            <div className="bg-nofx-bg border border-nofx-gold/20 rounded-lg p-5">
              <h3 className="text-lg font-semibold text-nofx-text mb-5 flex items-center gap-2">
                <span className="text-nofx-gold">2</span>{' '}
                {t('copytrade.configTitle', language)}
              </h3>
              <div className="space-y-4">
                {/* Channel */}
                <div>
                  <label className="text-sm text-nofx-text block mb-2">
                    {t('copytrade.channelId', language)}
                  </label>
                  <input
                    type="text"
                    value={copyConfig.primary_channel_id}
                    onChange={(e) =>
                      handleCopyConfigChange(
                        'primary_channel_id',
                        e.target.value
                      )
                    }
                    className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text font-mono focus:border-nofx-gold focus:outline-none"
                    placeholder="1385639865194315949"
                  />
                  <p className="text-xs text-nofx-text-muted mt-1">
                    {t('copytrade.channelIdHint', language)}
                  </p>
                  {copyErrors.primary_channel_id === 'channelNumeric' &&
                    fieldError(copyErrors.primary_channel_id)}
                </div>

                <div className="space-y-3">
                  <label className="block text-sm">
                    {language === 'zh' ? '来源模式' : 'Source mode'}
                    <select
                      aria-label={
                        language === 'zh' ? '来源模式' : 'Source mode'
                      }
                      value={copyConfig.source_mode || 'channel'}
                      onChange={(e) =>
                        handleCopyConfigChange(
                          'source_mode',
                          e.target.value as 'channel' | 'chroma'
                        )
                      }
                      className="block w-full p-2 bg-nofx-bg-lighter border rounded"
                    >
                      <option value="channel">
                        {language === 'zh'
                          ? '普通频道（新消息与有效编辑）'
                          : 'Channel messages and edits'}
                      </option>
                      <option value="chroma">
                        Chroma{' '}
                        {language === 'zh'
                          ? '通知（通知动作＋卡片参数）'
                          : 'notifications'}
                      </option>
                    </select>
                  </label>
                  {(
                    [
                      'source_channel_ids',
                      'source_author_ids',
                      'source_author_names',
                    ] as const
                  ).map((field, i) => (
                    <label key={field} className="block text-sm">
                      {language === 'zh'
                        ? [
                            '实际监听频道 ID（逗号分隔）',
                            '当前消息作者 ID（逗号分隔）',
                            '当前消息作者名称（精确匹配，逗号分隔）',
                          ][i]
                        : [
                            'Actual source channel IDs (comma-separated)',
                            'Message author IDs (comma-separated)',
                            'Exact message author names (comma-separated)',
                          ][i]}
                      <input
                        value={(copyConfig[field] || []).join(', ')}
                        onChange={(e) =>
                          handleCopyConfigChange(
                            field,
                            e.target.value.split(/[,，]/).map((v) => v.trim())
                          )
                        }
                        onBlur={() =>
                          handleCopyConfigChange(
                            field,
                            (copyConfig[field] || []).filter(Boolean)
                          )
                        }
                        className="block w-full p-2 bg-nofx-bg-lighter border rounded"
                      />
                    </label>
                  ))}
                  {fieldError(copyErrors.source_channel_ids)}
                  {fieldError(copyErrors.source_author_ids)}
                  <p className="text-xs text-nofx-text-muted">
                    {language === 'zh'
                      ? '实际来源留空时监听逻辑频道；Chroma 必须配置实际来源和至少一种作者过滤。两种作者过滤同时填写时须同时满足，引用卡片作者不能替代当前作者。'
                      : 'Empty sources use the logical channel. Chroma requires actual sources and an author filter. Both filters apply when supplied; quoted authors never bypass them.'}
                  </p>
                </div>
                <div>
                  <label
                    htmlFor="copy-interpretation-profile"
                    className="text-sm text-nofx-text block mb-2"
                  >
                    {t('copytrade.interpretationProfile', language)}
                  </label>
                  <select
                    id="copy-interpretation-profile"
                    disabled={!profiles.length}
                    value={copyConfig.interpretation_profile || 'default'}
                    onChange={(e) => void handlePresetChange(e.target.value)}
                    className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text"
                  >
                    {!profiles.length && (
                      <option
                        value={copyConfig.interpretation_profile || 'default'}
                      >
                        {copyConfig.interpretation_profile ||
                          t('copytrade.profileDefault', language)}
                      </option>
                    )}
                    {profiles.map((p) => (
                      <option key={p.id} value={p.id}>
                        {p.name}
                      </option>
                    ))}
                  </select>
                  <p className="text-xs text-nofx-text-muted mt-1">
                    {selectedPreset?.description}{' '}
                    {t('copytrade.profileHint', language, {
                      ratio: copyConfig.default_reduce_ratio ?? 50,
                    })}
                  </p>
                  {profilesError && (
                    <p role="alert" className="text-xs text-nofx-danger">
                      {t('copytrade.profileLoadFailed', language)}
                    </p>
                  )}
                </div>
                <fieldset className="border border-nofx-gold/20 rounded p-3 space-y-3">
                  <legend className="px-1 text-sm">
                    {t('copytrade.entryRules', language)}
                  </legend>
                  <p className="text-xs text-nofx-text-muted">
                    {t('copytrade.entryRulesHint', language)}
                  </p>
                  <label
                    htmlFor="copy-dual-price"
                    className="text-sm text-nofx-text block mb-2"
                  >
                    {t('copytrade.dualPriceLabel', language)}
                  </label>
                  <select
                    id="copy-dual-price"
                    value={copyConfig.market_dual_price_mode || 'legacy'}
                    onChange={(e) =>
                      handleCopyConfigChange(
                        'market_dual_price_mode',
                        e.target.value
                      )
                    }
                    className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text"
                  >
                    <option value="legacy">
                      {t('copytrade.dualPriceLegacy', language)}
                    </option>
                    <option value="range">
                      {t('copytrade.dualPriceRange', language)}
                    </option>
                    <option
                      value="market_then_limit"
                      disabled={!splitAvailable}
                    >
                      {t('copytrade.dualPriceSplit', language)}
                    </option>
                    <option value="reject">
                      {t('copytrade.dualPriceReject', language)}
                    </option>
                  </select>
                  <div>
                    <label
                      htmlFor="copy-entry-policy"
                      className="text-sm text-nofx-text block mb-2"
                    >
                      {t('copytrade.entryPolicy', language)}
                    </label>
                    <select
                      id="copy-entry-policy"
                      value={copyConfig.entry_policy || 'legacy'}
                      onChange={(e) =>
                        handleCopyConfigChange('entry_policy', e.target.value)
                      }
                      className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text"
                    >
                      <option value="legacy">
                        {t('copytrade.entryLegacy', language)}
                      </option>
                      <option
                        value="market_reference_split"
                        disabled={!splitAvailable}
                      >
                        {t('copytrade.entrySplit', language)}
                      </option>
                      <option
                        value="market_reference_participate"
                        disabled={!splitAvailable}
                      >
                        {t('copytrade.entryParticipate', language)}
                      </option>
                    </select>
                    <p className="text-xs text-nofx-text-muted mt-1">
                      {t('copytrade.splitHint', language)}
                      <EntryPolicyThresholds
                        config={copyConfig}
                        language={language}
                      />
                    </p>
                    {invalidEntryPolicy && (
                      <p role="alert" className="text-xs text-nofx-danger mt-1">
                        {t('copytrade.splitUnsupported', language)}
                      </p>
                    )}
                  </div>
                </fieldset>
                <div>
                  <label
                    htmlFor="copy-default-reduce"
                    className="text-sm text-nofx-text block mt-3 mb-2"
                  >
                    {t('copytrade.reduceDefault', language)}
                  </label>
                  <input
                    id="copy-default-reduce"
                    type="number"
                    min="0.01"
                    max="100"
                    step="any"
                    value={copyConfig.default_reduce_ratio ?? 50}
                    onChange={(e) =>
                      handleCopyConfigChange(
                        'default_reduce_ratio',
                        Number(e.target.value)
                      )
                    }
                    className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text"
                  />
                  <p className="text-xs text-nofx-text-muted mt-2">
                    {t('copytrade.rulesHint', language)}
                  </p>
                  <p className="text-xs text-nofx-text-muted mt-2">
                    {t('copytrade.tpCapHint', language)}
                  </p>
                  {invalidMessageRules && (
                    <p role="alert" className="text-xs text-nofx-danger">
                      {t('copytrade.rulesInvalid', language)}
                    </p>
                  )}
                  {unsupportedFields && (
                    <div role="alert">
                      <p>{t('copytrade.reservedUnsupported', language)}</p>
                      <button
                        type="button"
                        onClick={() =>
                          setCopyConfig((prev) => ({
                            ...prev,
                            reasoning_effort: '',
                          }))
                        }
                      >
                        {language === 'zh'
                          ? '清除预留字段'
                          : 'Clear reserved fields'}
                      </button>
                    </div>
                  )}
                </div>
                {/* Channel profile */}
                <div>
                  <label className="text-sm text-nofx-text block mb-2">
                    {t('copytrade.channelNotes', language)}
                  </label>
                  <p className="text-xs text-nofx-text-muted mb-2">
                    {t('copytrade.channelNotesHint', language)}
                  </p>
                  <textarea
                    value={copyConfig.channel_notes || ''}
                    onChange={(e) =>
                      handleCopyConfigChange('channel_notes', e.target.value)
                    }
                    rows={8}
                    className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text text-sm focus:border-nofx-gold focus:outline-none"
                    placeholder={t(
                      'copytrade.channelNotesPlaceholder',
                      language
                    )}
                  />
                  <div className="flex flex-wrap gap-2 mt-2">
                    <button
                      type="button"
                      onClick={() => {
                        if (copyConfig.channel_notes?.trim()) return
                        handleCopyConfigChange(
                          'channel_notes',
                          language === 'zh'
                            ? CHANNEL_PROFILE_TEMPLATE_ZH
                            : CHANNEL_PROFILE_TEMPLATE_EN
                        )
                      }}
                      className="px-2.5 py-1 rounded text-xs bg-nofx-bg-deeper text-nofx-text-muted hover:text-nofx-text"
                    >
                      {t('copytrade.channelNotesTemplate', language)}
                    </button>
                    {isEditMode && traderData?.trader_id && (
                      <button
                        type="button"
                        disabled={isGeneratingProfile}
                        onClick={async () => {
                          if (isGeneratingProfile) return
                          setIsGeneratingProfile(true)
                          try {
                            const draft = await api.generateCopyTradeProfile(
                              traderData.trader_id!
                            )
                            handleCopyConfigChange('channel_notes', draft)
                            toast.success(
                              t('copytrade.channelNotesGenerated', language)
                            )
                          } catch (err) {
                            toast.error(
                              err instanceof Error && err.message
                                ? err.message
                                : t(
                                    'copytrade.channelNotesGenerateFailed',
                                    language
                                  )
                            )
                          } finally {
                            setIsGeneratingProfile(false)
                          }
                        }}
                        className="px-2.5 py-1 rounded text-xs bg-nofx-gold text-white disabled:opacity-50"
                      >
                        {isGeneratingProfile
                          ? t('copytrade.channelNotesGenerating', language)
                          : t('copytrade.channelNotesGenerate', language)}
                      </button>
                    )}
                  </div>
                </div>

                {/* Risk mode */}
                <div>
                  <label className="text-sm text-nofx-text block mb-2">
                    {t('copytrade.riskMode', language)}
                  </label>
                  <div className="flex gap-2">
                    {(
                      [
                        ['by_loss', t('copytrade.riskByLoss', language)],
                        ['percent', t('copytrade.riskPercent', language)],
                        ['fixed', t('copytrade.riskFixed', language)],
                      ] as const
                    ).map(([mode, label]) => (
                      <button
                        key={mode}
                        type="button"
                        onClick={() =>
                          handleCopyConfigChange('risk_mode', mode)
                        }
                        className={`flex-1 px-3 py-2 rounded text-sm ${
                          copyConfig.risk_mode === mode
                            ? 'bg-nofx-gold text-white'
                            : 'bg-nofx-bg-lighter text-nofx-text-muted border border-nofx-gold/20'
                        }`}
                      >
                        {label}
                      </button>
                    ))}
                  </div>
                  <p className="text-xs text-nofx-text-muted mt-1">
                    {copyConfig.risk_mode === 'by_loss'
                      ? t('copytrade.riskByLossHint', language)
                      : copyConfig.risk_mode === 'percent'
                        ? t('copytrade.riskPercentHint', language)
                        : t('copytrade.riskFixedHint', language)}
                  </p>
                </div>

                {/* Risk amount + max notional */}
                <div className="grid grid-cols-2 gap-4">
                  <div>
                    <label
                      htmlFor="copy-risk-amount"
                      className="text-sm text-nofx-text block mb-2"
                    >
                      {copyConfig.risk_mode === 'percent'
                        ? t('copytrade.riskAmountPct', language)
                        : t('copytrade.riskAmountUsd', language)}
                    </label>
                    <input
                      id="copy-risk-amount"
                      type="number"
                      min="0"
                      step="any"
                      {...numericInputProps('risk_amount_usd')}
                      className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text focus:border-nofx-gold focus:outline-none"
                    />
                    {fieldError(copyErrors.risk_amount_usd)}
                  </div>
                  <div>
                    <label
                      htmlFor="copy-max-notional"
                      className="text-sm text-nofx-text block mb-2"
                    >
                      {t('copytrade.maxNotional', language)}
                    </label>
                    <input
                      id="copy-max-notional"
                      type="number"
                      min="0"
                      step="any"
                      {...numericInputProps('max_position_notional_usd')}
                      className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text focus:border-nofx-gold focus:outline-none"
                    />
                    {fieldError(copyErrors.max_position_notional_usd)}
                  </div>
                </div>

                {/* Leverage */}
                <div className="grid grid-cols-3 gap-4">
                  <div>
                    <label
                      htmlFor="copy-major-leverage"
                      className="text-sm text-nofx-text block mb-2"
                    >
                      {t('copytrade.majorLeverage', language)}
                    </label>
                    <input
                      id="copy-major-leverage"
                      type="number"
                      min="1"
                      max="125"
                      step="1"
                      {...numericInputProps('major_leverage')}
                      className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text focus:border-nofx-gold focus:outline-none"
                    />
                    {fieldError(copyErrors.major_leverage)}
                  </div>
                  <div>
                    <label
                      htmlFor="copy-alt-leverage"
                      className="text-sm text-nofx-text block mb-2"
                    >
                      {t('copytrade.altLeverage', language)}
                    </label>
                    <input
                      id="copy-alt-leverage"
                      type="number"
                      min="1"
                      max="125"
                      step="1"
                      {...numericInputProps('altcoin_leverage')}
                      className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text focus:border-nofx-gold focus:outline-none"
                    />
                    {fieldError(copyErrors.altcoin_leverage)}
                  </div>
                  <div>
                    <label
                      htmlFor="copy-max-positions"
                      className="text-sm text-nofx-text block mb-2"
                    >
                      {t('copytrade.maxPositions', language)}
                    </label>
                    <input
                      id="copy-max-positions"
                      type="number"
                      min="1"
                      step="1"
                      {...numericInputProps('max_open_positions')}
                      className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text focus:border-nofx-gold focus:outline-none"
                    />
                    {fieldError(copyErrors.max_open_positions)}
                  </div>
                </div>

                {/* TP ratios */}
                <div>
                  <label
                    htmlFor="copy-tp-ratios"
                    className="text-sm text-nofx-text block mb-2"
                  >
                    {t('copytrade.tpRatios', language)}
                  </label>
                  <input
                    id="copy-tp-ratios"
                    type="text"
                    aria-invalid={!!copyErrors.default_tp_ratios}
                    value={copyConfig.default_tp_ratios}
                    onChange={(e) =>
                      handleCopyConfigChange(
                        'default_tp_ratios',
                        e.target.value
                      )
                    }
                    className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text font-mono focus:border-nofx-gold focus:outline-none"
                    placeholder="50,30,20"
                  />
                  <p className="text-xs text-nofx-text-muted mt-1">
                    {t('copytrade.tpRatiosHint', language)}
                  </p>
                  {fieldError(copyErrors.default_tp_ratios)}
                </div>

                {/* Unfilled entry order lifetime */}
                <div>
                  <label
                    htmlFor="copy-entry-timeout-minutes"
                    className="text-sm text-nofx-text block mb-2"
                  >
                    {t('copytrade.entryTimeout', language)}
                  </label>
                  <input
                    id="copy-entry-timeout-minutes"
                    type="number"
                    min="0"
                    max="153722867"
                    step="1"
                    value={entryTimeoutInput}
                    onChange={(e) => setEntryTimeoutInput(e.target.value)}
                    aria-invalid={invalidEntryTimeout}
                    aria-describedby="copy-entry-timeout-hint"
                    className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text focus:border-nofx-gold focus:outline-none"
                  />
                  <p
                    id="copy-entry-timeout-hint"
                    className="text-xs text-nofx-text-muted mt-1"
                  >
                    {t('copytrade.entryTimeoutHint', language)}
                  </p>
                  {invalidEntryTimeout && (
                    <p role="alert" className="text-xs text-nofx-danger mt-1">
                      {t('copytrade.entryTimeoutInvalid', language)}
                    </p>
                  )}
                  {!invalidEntryTimeout && entryTimeoutMinutes === 0 && (
                    <p role="status" className="text-xs text-nofx-danger mt-1">
                      {t('copytrade.entryTimeoutUnlimited', language)}
                    </p>
                  )}
                </div>

                {/* Entry price offset thresholds */}
                <div>
                  <div className="grid grid-cols-2 gap-4">
                    <div>
                      <label
                        htmlFor="copy-major-offset"
                        className="text-sm text-nofx-text block mb-2"
                      >
                        {t('copytrade.majorOffset', language)}
                      </label>
                      <input
                        id="copy-major-offset"
                        type="number"
                        min="0"
                        step="any"
                        {...numericInputProps('major_price_offset_pct')}
                        className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text focus:border-nofx-gold focus:outline-none"
                      />
                      {fieldError(copyErrors.major_price_offset_pct)}
                    </div>
                    <div>
                      <label
                        htmlFor="copy-alt-offset"
                        className="text-sm text-nofx-text block mb-2"
                      >
                        {t('copytrade.altOffset', language)}
                      </label>
                      <input
                        id="copy-alt-offset"
                        type="number"
                        min="0"
                        step="any"
                        {...numericInputProps('altcoin_price_offset_pct')}
                        className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text focus:border-nofx-gold focus:outline-none"
                      />
                      {fieldError(copyErrors.altcoin_price_offset_pct)}
                    </div>
                  </div>
                  <p className="text-xs text-nofx-text-muted mt-1">
                    {t('copytrade.offsetHint', language)}
                  </p>
                </div>

                {alwayswinAIAvailable && (
                  <div>
                    <label className="flex items-center gap-2 text-sm text-nofx-text">
                      <input
                        type="checkbox"
                        checked={!!copyConfig.alwayswin_ai}
                        onChange={(ev) =>
                          handleCopyConfigChange(
                            'alwayswin_ai',
                            ev.target.checked
                          )
                        }
                      />
                      {language === 'zh'
                        ? 'AI 理解作者意图'
                        : 'AI reads author intent'}
                    </label>
                    <p className="text-xs text-nofx-text-muted mt-1">
                      {language === 'zh'
                        ? '开启后，非固定卡片格式的消息交给已配置的模型解读，按原文证据校验后才执行；可能增加模型调用费用。'
                        : 'Messages outside the fixed card format are read by the configured model and executed only after evidence checks; this may add model costs.'}
                    </p>
                    {copyConfig.alwayswin_ai && (
                      <div className="grid grid-cols-1 sm:grid-cols-2 gap-3 mt-3">
                        <div>
                          <label
                            htmlFor="copy-provisional-sl-pct"
                            className="text-sm text-nofx-text block mb-2"
                          >
                            {language === 'zh'
                              ? '未带止损时的临时止损 %（0 为关闭）'
                              : 'Provisional stop % when no stop is given (0 = off)'}
                          </label>
                          <input
                            id="copy-provisional-sl-pct"
                            type="number"
                            min="0"
                            max="10"
                            step="any"
                            value={provisionalPctInput}
                            onChange={(e) =>
                              setProvisionalPctInput(e.target.value)
                            }
                            aria-invalid={invalidProvisional}
                            className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text focus:border-nofx-gold focus:outline-none"
                          />
                        </div>
                        <div>
                          <label
                            htmlFor="copy-provisional-sl-alert"
                            className="text-sm text-nofx-text block mb-2"
                          >
                            {language === 'zh'
                              ? '未补止损提醒（分钟）'
                              : 'Missing-stop alert (minutes)'}
                          </label>
                          <input
                            id="copy-provisional-sl-alert"
                            type="number"
                            min="0"
                            max="240"
                            step="1"
                            value={provisionalAlertInput}
                            onChange={(e) =>
                              setProvisionalAlertInput(e.target.value)
                            }
                            aria-invalid={invalidProvisional}
                            className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text focus:border-nofx-gold focus:outline-none"
                          />
                        </div>
                        <p className="text-xs text-nofx-text-muted sm:col-span-2">
                          {language === 'zh'
                            ? '没有止损的开仓先按此百分比挂止损，作者补发后自动替换；超时发邮件提醒（提醒分钟填 0 按 15 分钟）。'
                            : 'Entries without a stop open with a stop at this percentage; the author’s later stop replaces it automatically. An email is sent if it is still missing after the delay (0 minutes = 15).'}
                        </p>
                        {invalidProvisional && (
                          <p
                            role="alert"
                            className="text-xs text-nofx-danger sm:col-span-2"
                          >
                            {language === 'zh'
                              ? '临时止损需在 0–10% 之间，提醒分钟需为 0–240 的整数。'
                              : 'Provisional stop must be 0–10% and the alert delay an integer of 0–240 minutes.'}
                          </p>
                        )}
                      </div>
                    )}
                  </div>
                )}
                {goldAvailable && (
                  <label className="flex items-center gap-2 text-sm text-nofx-text">
                    <input
                      type="checkbox"
                      checked={!!copyConfig.alwayswin_okx_gold}
                      onChange={(ev) =>
                        handleCopyConfigChange(
                          'alwayswin_okx_gold',
                          ev.target.checked
                        )
                      }
                    />
                    {language === 'zh'
                      ? '允许 AI 解读黄金图文并跟单至 OKX XAU 永续'
                      : 'Allow AI gold signals to trade the OKX XAU perpetual'}
                  </label>
                )}
                {/* Toggles */}
                <div className="grid grid-cols-2 gap-3">
                  {(
                    [
                      [
                        'limit_to_market_within_threshold',
                        t('copytrade.limitToMarket', language),
                      ],
                      ['parse_images', t('copytrade.parseImages', language)],
                      [
                        'auto_breakeven_after_tp',
                        t('copytrade.autoBreakeven', language),
                      ],
                      ['paused', t('copytrade.paused', language)],
                    ] as const
                  ).map(([field, label]) => (
                    <button
                      key={field}
                      type="button"
                      onClick={() =>
                        handleCopyConfigChange(field, !copyConfig[field])
                      }
                      className={`px-3 py-2 rounded text-sm text-left flex items-center justify-between ${
                        copyConfig[field]
                          ? field === 'paused'
                            ? 'bg-nofx-danger/20 text-nofx-danger border border-nofx-danger/40'
                            : 'bg-nofx-gold/15 text-nofx-text border border-nofx-gold/40'
                          : 'bg-nofx-bg-lighter text-nofx-text-muted border border-nofx-gold/20'
                      }`}
                    >
                      <span>{label}</span>
                      <span className="text-xs font-mono">
                        {copyConfig[field]
                          ? t('copytrade.on', language)
                          : t('copytrade.off', language)}
                      </span>
                    </button>
                  ))}
                </div>
                <div
                  data-testid="copy-dup-protection"
                  className="px-3 py-2 rounded text-sm bg-nofx-bg-lighter border border-nofx-gold/20 flex items-center justify-between"
                >
                  <span>{t('copytrade.dupProtection', language)}</span>
                  <span className="text-xs text-nofx-text-muted text-right ml-3">
                    {t('copytrade.dupProtectionAlwaysOn', language)}
                  </span>
                </div>
              </div>
            </div>
          )}

          {/* Strategy Selection */}
          {!isCopyTrading && (
            <div className="bg-nofx-bg border border-nofx-gold/20 rounded-lg p-5">
              <h3 className="text-lg font-semibold text-nofx-text mb-5 flex items-center gap-2">
                <span className="text-nofx-gold">2</span>{' '}
                {t('selectTradingStrategy', language)}
                <Sparkles className="w-4 h-4 text-nofx-gold" />
              </h3>
              <div className="space-y-4">
                <div>
                  <label className="text-sm text-nofx-text block mb-2">
                    {t('useStrategy', language)}
                  </label>
                  <NofxSelect
                    value={formData.strategy_id}
                    onChange={(val) => handleInputChange('strategy_id', val)}
                    className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text"
                    options={[
                      { value: '', label: t('noStrategyManual', language) },
                      ...strategies.map((strategy) => ({
                        value: strategy.id,
                        label:
                          strategy.name +
                          (strategy.is_active
                            ? t('strategyActive', language)
                            : '') +
                          (strategy.is_default
                            ? t('strategyDefault', language)
                            : ''),
                      })),
                    ]}
                  />
                  {strategies.length === 0 && (
                    <p className="text-xs text-nofx-text-muted mt-2">
                      {t('noStrategyHint', language)}
                    </p>
                  )}
                </div>

                {/* Strategy Preview */}
                {selectedStrategy && (
                  <div className="mt-3 p-4 bg-nofx-bg-lighter border border-nofx-gold/20 rounded-lg">
                    <div className="flex items-center gap-2 mb-2">
                      <span className="text-nofx-gold text-sm font-medium">
                        {t('strategyDetails', language)}
                      </span>
                      {selectedStrategy.is_active && (
                        <span className="px-2 py-0.5 bg-nofx-success/20 text-nofx-success text-xs rounded">
                          {t('activating', language)}
                        </span>
                      )}
                    </div>
                    <p className="text-sm text-nofx-text-muted mb-2">
                      {selectedStrategy.description ||
                        (language === 'zh'
                          ? 'No description'
                          : 'No description')}
                    </p>
                    {selectedStrategy.config.strategy_type === 'grid_trading' &&
                    selectedStrategy.config.grid_config ? (
                      <div className="grid grid-cols-2 gap-2 text-xs text-nofx-text-muted">
                        <div>
                          {language === 'zh' ? 'Symbol' : 'Symbol'}:{' '}
                          {selectedStrategy.config.grid_config.symbol || '-'}
                        </div>
                        <div>
                          {language === 'zh' ? 'Grids' : 'Grids'}:{' '}
                          {selectedStrategy.config.grid_config.grid_count}
                        </div>
                      </div>
                    ) : (
                      (() => {
                        const aiConfig = getStrategyAIConfig(selectedStrategy)
                        if (!aiConfig) return null
                        return (
                          <div className="grid grid-cols-2 gap-2 text-xs text-nofx-text-muted">
                            <div>
                              {t('coinSource', language)}:{' '}
                              {aiConfig.coin_source.source_type === 'static'
                                ? language === 'zh'
                                  ? 'Fixed US stocks'
                                  : 'Fixed US stocks'
                                : aiConfig.coin_source.source_type ===
                                    'vergex_signal'
                                  ? language === 'zh'
                                    ? 'Vergex signal board'
                                    : 'Vergex signal board'
                                  : aiConfig.coin_source.source_type ===
                                      'hyper_rank'
                                    ? language === 'zh'
                                      ? 'Claw402 board'
                                      : 'Claw402 board'
                                    : aiConfig.coin_source.source_type ===
                                        'hyper_all'
                                      ? language === 'zh'
                                        ? 'Hyperliquid all markets'
                                        : 'Hyperliquid all markets'
                                      : aiConfig.coin_source.source_type ===
                                          'hyper_main'
                                        ? language === 'zh'
                                          ? 'Hyperliquid main markets'
                                          : 'Hyperliquid main markets'
                                        : aiConfig.coin_source.source_type ===
                                            'ai500'
                                          ? 'AI500'
                                          : aiConfig.coin_source.source_type ===
                                              'oi_top'
                                            ? 'OI Top'
                                            : aiConfig.coin_source
                                                  .source_type === 'oi_low'
                                              ? 'OI Low'
                                              : '-'}
                            </div>
                            <div>
                              {t('marginLimit', language)}:{' '}
                              {(
                                (aiConfig.risk_control?.max_margin_usage ||
                                  0.9) * 100
                              ).toFixed(0)}
                              %
                            </div>
                          </div>
                        )
                      })()
                    )}
                  </div>
                )}
              </div>
            </div>
          )}

          {/* Trading Parameters */}
          <div className="bg-nofx-bg border border-nofx-gold/20 rounded-lg p-5">
            <h3 className="text-lg font-semibold text-nofx-text mb-5 flex items-center gap-2">
              <span className="text-nofx-gold">3</span>{' '}
              {t('tradingParams', language)}
            </h3>
            <div className="space-y-4">
              {isCopyTrading ? (
                <p className="text-xs text-nofx-text-muted">
                  {t('copytrade.marginModeExchangeHint', language)}
                </p>
              ) : (
                <div className="grid grid-cols-2 gap-4">
                  <div>
                    <label className="text-sm text-nofx-text block mb-2">
                      {t('marginMode', language)}
                    </label>
                    <div className="flex gap-2">
                      <button
                        type="button"
                        onClick={() =>
                          handleInputChange('is_cross_margin', true)
                        }
                        className={`flex-1 px-3 py-2 rounded text-sm ${
                          formData.is_cross_margin
                            ? 'bg-nofx-gold text-white'
                            : 'bg-nofx-bg-lighter text-nofx-text-muted border border-nofx-gold/20'
                        }`}
                      >
                        {t('crossMargin', language)}
                      </button>
                      <button
                        type="button"
                        onClick={() =>
                          handleInputChange('is_cross_margin', false)
                        }
                        className={`flex-1 px-3 py-2 rounded text-sm ${
                          !formData.is_cross_margin
                            ? 'bg-nofx-gold text-white'
                            : 'bg-nofx-bg-lighter text-nofx-text-muted border border-nofx-gold/20'
                        }`}
                      >
                        {t('isolatedMargin', language)}
                      </button>
                    </div>
                  </div>
                  <div>
                    <label className="text-sm text-nofx-text block mb-2">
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
                      className="w-full px-3 py-2 bg-nofx-bg-lighter border border-nofx-gold/20 rounded text-nofx-text focus:border-nofx-gold focus:outline-none"
                      min="3"
                      max="60"
                      step="1"
                    />
                    <p className="text-xs text-nofx-text-muted mt-1">
                      {t('scanIntervalRecommend', language)}
                    </p>
                  </div>
                </div>
              )}

              {/* Competition visibility */}
              <div>
                <label className="text-sm text-nofx-text block mb-2">
                  {t('competitionDisplay', language)}
                </label>
                <div className="flex gap-2">
                  <button
                    type="button"
                    onClick={() =>
                      handleInputChange('show_in_competition', true)
                    }
                    className={`flex-1 px-3 py-2 rounded text-sm ${
                      formData.show_in_competition
                        ? 'bg-nofx-gold text-white'
                        : 'bg-nofx-bg-lighter text-nofx-text-muted border border-nofx-gold/20'
                    }`}
                  >
                    {t('show', language)}
                  </button>
                  <button
                    type="button"
                    onClick={() =>
                      handleInputChange('show_in_competition', false)
                    }
                    className={`flex-1 px-3 py-2 rounded text-sm ${
                      !formData.show_in_competition
                        ? 'bg-nofx-gold text-white'
                        : 'bg-nofx-bg-lighter text-nofx-text-muted border border-nofx-gold/20'
                    }`}
                  >
                    {t('hide', language)}
                  </button>
                </div>
                <p className="text-xs text-nofx-text-muted mt-1">
                  {t('hiddenInCompetition', language)}
                </p>
              </div>

              <div className="p-3 bg-nofx-bg-lighter border border-nofx-gold/20 rounded flex items-center gap-2">
                <svg
                  xmlns="http://www.w3.org/2000/svg"
                  className="w-4 h-4 text-nofx-gold"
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
                <span className="text-sm text-nofx-text-muted">
                  {t('autoFetchBalanceInfo', language)}
                </span>
              </div>
            </div>
          </div>
        </div>

        {/* Footer */}
        <div className="flex justify-end gap-3 p-6 border-t border-nofx-gold/20 bg-nofx-bg-lighter sticky bottom-0 z-10 rounded-b-xl">
          <button
            onClick={onClose}
            className="px-6 py-3 bg-nofx-bg-deeper text-nofx-text rounded-lg hover:bg-nofx-bg transition-all duration-200 border border-nofx-gold/20"
          >
            {t('cancel', language)}
          </button>
          {onSave && (
            <button
              onClick={handleSave}
              disabled={
                isSaving ||
                !formData.trader_name ||
                !formData.ai_model ||
                !formData.exchange_id ||
                (isCopyTrading &&
                  (!copyConfig.primary_channel_id.trim() ||
                    invalidEntryPolicy ||
                    invalidEntryTimeout ||
                    invalidProvisional ||
                    invalidMessageRules ||
                    unsupportedFields ||
                    hasCopyErrors))
              }
              className="px-8 py-3 bg-nofx-gold text-white rounded-lg hover:bg-nofx-gold/90 transition-all duration-200 disabled:bg-nofx-bg-deeper disabled:text-nofx-text-muted disabled:cursor-not-allowed font-medium shadow-lg"
            >
              {isSaving
                ? t('saving', language)
                : isEditMode
                  ? t('editTrader', language)
                  : t('createTraderButton', language)}
            </button>
          )}
        </div>
      </div>
    </div>
  )
}
