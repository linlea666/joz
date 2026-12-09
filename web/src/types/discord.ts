// Discord copy-trading types

export interface DiscordChannelStatus {
  channel_id: string
  state: string
  last_message_id?: string
  updated_at?: string
  last_message_at?: string
  last_error?: string
  paused_until?: string
}

export interface DiscordMonitorStatus {
  status: 'unknown' | 'ok' | 'invalid'
  last_checked_at?: string
  last_error?: string
  invalid_since?: string
  last_alert_at?: string
  alerts_sent: number
}

export interface DiscordConfig {
  configured: boolean
  token_masked: string
  run_mode: 'observe' | 'live'
  execution_since?: string
  collector?: {
    ipc_connected?: boolean
    diagnostic_failures?: number
    error_detail?: {
      code?: string
      stage?: string
      exception_type?: string
      file?: string
      function?: string
      line?: number
      occurred_at?: string
    }

    state: string
    last_error?: string
    last_heartbeat?: string
    last_message?: string
    backlog: number
    applied_version?: string
    desired_version?: string
  }
  enabled: boolean
  alert_email: string
  monitor_enabled: boolean
  smtp_configured: boolean
  monitor_status?: DiscordMonitorStatus
  channels?: DiscordChannelStatus[]
}

export interface DiscordChannelPreviewMessage {
  message_id: string
  author_id: string
  author_name: string
  content: string
  timestamp: string
  has_embeds: boolean
  attachments: number
  edited: boolean
}

// Per-trader copy trading config (mirrors Go copytrader.CopyTradingConfig)
export interface CopyTradingConfig {
  primary_channel_id: string
  source_author_ids?: string[]
  channel_notes?: string
  interpretation_profile?:
    | 'default'
    | 'tyler_v1'
    | 'cmm_v1'
    | 'jonzi_v1'
    | 'alwayswin_v1'
  entry_policy?:
    | 'legacy'
    | 'market_reference_split'
    | 'market_reference_participate'
  market_dual_price_mode?: 'legacy' | 'range' | 'market_then_limit' | 'reject'
  default_reduce_ratio?: number
  source_channel_ids?: string[]
  source_mode?: 'channel' | 'chroma'
  source_author_names?: string[]
  reasoning_effort?: string // Reserved; not supported

  alwayswin_okx_gold?: boolean
  alwayswin_ai?: boolean
  // Alwayswin AI only: provisional stop % for entries without a stop (0 = off)
  alwayswin_provisional_sl_pct?: number
  // Minutes before emailing about a filled trade still on its provisional stop (0 = 15)
  alwayswin_provisional_sl_alert_minutes?: number
  parse_images: boolean
  send_position_snapshot: boolean
  signal_context_enabled: boolean
  context_lookback_days: number

  risk_mode: 'by_loss' | 'percent' | 'fixed'
  risk_amount_usd: number
  max_position_notional_usd: number
  max_open_positions: number
  major_leverage: number
  altcoin_leverage: number

  major_price_offset_pct: number
  altcoin_price_offset_pct: number
  limit_to_market_within_threshold: boolean
  open_signal_ttl_seconds: number
  management_signal_ttl_seconds: number
  entry_timeout_minutes: number

  default_tp_ratios: string
  auto_breakeven_after_tp: boolean

  duplicate_open_protection: boolean
  paused: boolean
}

export const DEFAULT_COPY_TRADING_CONFIG: CopyTradingConfig = {
  primary_channel_id: '',
  channel_notes: '',
  interpretation_profile: 'default',
  entry_policy: 'legacy',
  market_dual_price_mode: 'legacy',
  default_reduce_ratio: 50,
  parse_images: true,
  send_position_snapshot: true,
  signal_context_enabled: true,
  context_lookback_days: 5,
  risk_mode: 'by_loss',
  risk_amount_usd: 50,
  max_position_notional_usd: 30000,
  max_open_positions: 5,
  major_leverage: 20,
  altcoin_leverage: 10,
  major_price_offset_pct: 0.3,
  altcoin_price_offset_pct: 1.0,
  limit_to_market_within_threshold: true,
  open_signal_ttl_seconds: 300,
  management_signal_ttl_seconds: 1800,
  entry_timeout_minutes: 240,
  default_tp_ratios: '50,30,20',
  auto_breakeven_after_tp: false,
  duplicate_open_protection: true,
  paused: false,
}

// Observability records (mirror Go store/copytrade.go JSON tags)

export interface CopyTradeEvent {
  id: number
  trace_id: string
  signal_id: string
  trader_id: string
  channel_id: string
  message_id: string
  level: 'info' | 'success' | 'warn' | 'error'
  event: string
  message: string
  context_json?: string
  duration_ms: number
  occurred_at: string
  created_at: string
}

export interface CopyTradeActionResult {
  id: string
  action: string
  symbol: string
  direction: string
  status: string
  context_id?: string
  trade_state?: string
  recovery_error?: string
  error?: string
}
export interface CopyTradeOrderLeg {
  id: string
  role: string
  symbol: string
  direction: string
  order_type: string
  price: number
  quantity: number
  executed_qty: number
  avg_price: number
  status: string
  order_id?: string
  last_error?: string
}
export interface CopyTradeInstructionResult {
  reduce_tp_level?: number
  cancel_pending_entry?: boolean
  action_ids?: string[]
  context_ids?: string[]
  order_ids?: string[]
  index: number
  action: string
  symbol: string
  direction?: string
  status: string
  skip_reason?: string
  detail?: string
}
export interface CopyTradeSignal {
  source_event_id?: string
  delivery_id?: number
  logical_channel_id?: string
  queue_ms?: number
  rules_snapshot_json?: string
  action_results?: CopyTradeActionResult[]
  order_legs?: CopyTradeOrderLeg[]
  instruction_results?: CopyTradeInstructionResult[]
  retry_count?: number
  next_retry_at?: string
  id: string
  trader_id: string
  channel_id: string
  message_id: string
  message_revision: number
  ai_run_id: number
  trade_context_id: string
  // Current state of a uniquely linked trade; signal.status is processing only.
  trade_state?: string
  recovery_error?: string
  classification: string
  action: string
  symbol: string
  direction: string
  interpretation_json: string
  has_execution_intent: boolean
  status: string
  skip_reason: string
  error_message: string
  message_timestamp: string
  received_at: string
  receive_latency_ms: number
  media_download_ms: number
  prompt_build_ms: number
  llm_request_ms: number
  risk_calc_ms: number
  exchange_submit_ms: number
  end_to_end_ms?: number | null
  retry_wait_ms?: number | null
  total_ms: number
  created_at: string
}

export interface CopyTradeContext {
  stop_intent_json?: string
  execution_version?: number
  entry_policy?: string
  entry_disabled?: boolean
  entry_working?: boolean
  has_add_fill?: boolean
  entry_deadline?: string
  breakeven_tp_level?: number
  id: string
  trader_id: string
  channel_id: string
  root_message_id: string
  symbol: string
  raw_symbol: string
  direction: string
  state: string
  planned_entry_price: number
  avg_fill_price: number
  quantity: number
  leverage: number
  stop_loss_price: number
  tp_plan_json: string
  tp_hit_count: number
  breakeven_applied: boolean
  entry_order_id: string
  last_action: string
  last_error: string
  opened_at?: string
  closed_at?: string
  created_at: string
  updated_at: string
}

export interface CopyTradeAIStat {
  model: string
  provider: string
  runs: number
  errors: number
  avg_ms: number
  min_ms: number
  max_ms: number
}

// Dry-run recognition replay (accuracy testing, no execution/persistence).
export interface CopyTradeReplayItem {
  evaluations?: {
    action: string
    symbol: string
    canonical?: string
    source: CopyTradeReplayCheck
    parameters: CopyTradeReplayCheck
    market: CopyTradeReplayCheck
    contract: CopyTradeReplayCheck
    entry_check?: CopyTradeReplayCheck
    entry_plan?: {
      entry_policy?: string
      origin: string
      second_limit?: number
      decision: {
        order_type: string
        entry_price: number
        reference_price?: number
        adverse_deviation_pct?: number
        threshold_pct: number
        threshold_applied?: boolean
      }
    }
    market_price?: number
    checked_at: string
  }[]
  processing_path?: string
  processing_model?: string
  rules_snapshot_json?: string
  evaluation_scope?: string
  unchecked_gates?: string[]
  message_id: string
  timestamp: string
  author: string
  excerpt: string
  image_count: number
  images_sent: number
  llm_ms: number
  classification?: string
  action?: string
  symbol?: string
  canonical?: string
  direction?: string
  entries?: string
  stop_loss?: string
  take_profits?: string
  verdict: 'EXECUTE' | 'SKIP' | 'INVALID' | 'ERROR'
  verdict_detail?: string
  reasoning?: string
  warnings?: string[]
  error?: string
  image_error?: string
  system_prompt?: string
  user_prompt?: string
  raw_response?: string
  parsed_json?: string
}

export interface CopyTradeReplayCheck {
  status:
    | 'passed'
    | 'failed'
    | 'unavailable'
    | 'needs_price'
    | 'not_checked'
    | 'not_required'
  code?: string
  detail?: string
}

export interface CopyTradeAIRun {
  attempts?: CopyTradeAIRun[]
  status?: string
  attempt?: number
  started_at?: string
  finished_at?: string
  rules_snapshot_json?: string
  id: number
  trader_id: string
  channel_id: string
  message_id: string
  model: string
  provider: string
  prompt_version: string
  system_prompt: string
  input_prompt: string
  image_count: number
  raw_response: string
  parsed_json: string
  error: string
  duration_ms: number
}

export interface CopyTradeReplayReport {
  status: 'running' | 'done' | 'aborted'
  total: number
  done: number
  started_at: string
  finished_at?: string
  items: CopyTradeReplayItem[]
}

export interface CopyTradePreset {
  id: NonNullable<CopyTradingConfig['interpretation_profile']>
  name: string
  description: string
  recommended_config: Pick<
    CopyTradingConfig,
    'market_dual_price_mode' | 'default_reduce_ratio' | 'channel_notes'
  >
}

export interface EmailDraft {
  host: string
  port: number
  security: 'tls' | 'starttls'
  user: string
  password: string
  recipient: string
  enabled: boolean
}
export interface EmailSettings extends Omit<EmailDraft, 'password'> {
  source: 'none' | 'environment' | 'database'
  password_set: boolean
  configured: boolean
}

export interface ChannelMonitor {
  id: string
  channel_id: string
  label: string
  enabled: boolean
  generation: number
  activated_at: string
}
export interface ChannelNotificationConfig {
  revision: number
  enabled: boolean
  recipient: string
  monitors: ChannelMonitor[]
}
export interface ChannelNotificationState {
  config: ChannelNotificationConfig
  smtp_configured: boolean
  collection_enabled: boolean
  credential_configured: boolean
  applied: boolean
  apply_error?: string
  channels: {
    monitor_id: string
    channel_id: string
    state: string
    applied: boolean
    last_message_at?: string
    last_error?: string
    last_result?: {
      status: string
      attempts: number
      error?: string
      updated_at: string
    }
  }[]
}

export interface RecoveryReviewTicket {
  id: string
  context_id: string
  evidence_json: string
  expires_at: string
  confirmed_at?: string
}
export interface HistorySyncState {
  last_attempt?: string
  last_success?: string
  last_error: string
}
