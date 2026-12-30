// 后端 /admin/* API 返回的 TS 类型定义

export interface FreeWindowEstimate {
  model: string
  used: number
  limit: number
  reset_at?: number
  limited_until?: number
}

export interface AccountInfo {
  uid: string
  /** 上游供应商：workbuddy / qoder */
  provider?: 'workbuddy' | 'qoder' | 'opencode' | 'trae'
  /** Qoder 登录方式；WorkBuddy 固定为 workbuddy。 */
  auth_mode?: 'oauth' | 'pat' | 'workbuddy'
  enabled: boolean
  /** 用户自定义别名（可重复）；为空时回退 nickname → uid 短码 */
  alias?: string
  /** 上游账号昵称（可能含乱码，仅作回退） */
  nickname?: string
  /** 禁用原因（手动停用/保活连续失败…），启用时为空 */
  disabled_reason?: string
  healthy: boolean
  /** 站点/产品档位：cn-cli / cn-work / intl-cli / intl-work */
  profile?: string
  /** 站点显示名（国内 / 国际） */
  site?: string
  /** 选号权重（加权随机用） */
  weight?: number
  cooldown_until: number
  paid_cooldown_until?: number
  free_windows?: FreeWindowEstimate[]
  failure_count: number
  credits_remaining: number | null
  credits_total: number | null
  /** 积分最早到期时间戳（秒），无则 null */
  credits_expire_at?: number | null
  /** 选号优先级（越大权重越高，0=默认） */
  priority?: number
  checkin_today?: boolean
  /** 账号来源：project=项目 auths/（上传/扫码），local=本机 CodeBuddy 目录 */
  source?: 'project' | 'local' | 'qoder' | 'unknown'
}

export interface Settings {
 account_check_enabled?: string
 account_check_interval_min?: string
  portal_public_url?: string
  portal_disabled_models?: string
  checkin_hours: string
  credit_refresh_min: string
  model_refresh_hour: string
  /** 模型缓存 TTL（分钟）：推理端点 /v1/models 惰性刷新的缓存新鲜度上限 */
  model_ttl_min?: string
  aa_refresh_hour: string
  keepalive_hour: string
  /** token 保活开关：'1' 开启（默认），'0' 关闭 */
  keepalive_enabled?: string
  /** 成本优先选号开关：'1' 开启（默认），'0' 关闭 */
  cost_aware_routing?: string
  /** 临期优先窗口（天）：余额在该天数内到期的账号优先命中并按临期余额加权 */
  expiry_priority_days?: string
  aa_api_key?: string
  aa_api_key_masked?: string
  aa_enabled?: boolean
  /** 清除 AA key 的标记 */
  clear_aa_api_key?: boolean
  /** 模型别名映射，每行 `别名=真实模型` */
  model_aliases?: string
  /** 积分预警开关：'1' 开启，'0' 关闭（默认关闭） */
  alert_enabled?: string
  /** 预警推送地址（企微/飞书/Bark，按 URL 自动识别平台） */
  alert_webhook?: string
  /** 总余额占总容量低于该百分比时告警 */
  alert_threshold_percent?: string
  /** 有余额的账号在这么多天内到期时告警 */
  alert_expiry_days?: string
}

/** /admin/overview 的预警条目（只读展示，推送由后端定时任务负责） */
export interface OverviewAlert {
  level: 'warning' | 'info'
  kind: 'balance' | 'expiry'
  uid?: string
  message: string
}

export interface ModelReasoning {
  supportsReasoning?: boolean
  onlyReasoning?: boolean
  canDisableThinking?: boolean
  defaultEffort?: string
  supportedEfforts?: string[]
}

export interface AABenchmark {
  name?: string
  creator?: string
  intelligence_index?: number | null
  coding_index?: number | null
  math_index?: number | null
  source?: string
  aa_url?: string
  median_output_tokens_per_second?: number
  median_time_to_first_answer_token_seconds?: number
  price_1m_input_tokens?: number
  price_1m_output_tokens?: number
  variants?: AABenchmarkVariant[]
  default_effort?: string
}

export interface AABenchmarkVariant extends AABenchmark {
  id: string
  effort?: string
}

export interface AABenchmarkFamily {
  id: string
  name: string
  creator?: string
  variants: AABenchmarkVariant[]
}

export interface AABenchmarkBinding {
  entry_id: string
  efforts?: Record<string, string>
}

export interface AABenchmarkBindingOptions {
  ready: boolean
  binding: AABenchmarkBinding
  state?: 'conflict' | 'review' | ''
  efforts?: string[] | null
  families?: AABenchmarkFamily[]
}

export interface ModelInfo {
  id: string
  /** 模型所属供应商。 */
  provider?: 'workbuddy' | 'qoder' | 'opencode' | 'trae'
  owned_by?: string
  name?: string
  context_length?: number
  max_output_tokens?: number
  reasoning?: ModelReasoning
  /** 模态：multimodal=多模态, text=纯文本 */
  modality?: 'multimodal' | 'text'
  supportsToolCall?: boolean
  supportsImages?: boolean
  /** 成本系数（倍率） */
  credits?: number
  /** 每站点成本系数，如 {domestic:0.03, international:0}；仅两站点不同价时前端分列。 */
  credits_by_region?: Record<string, number>
  /** 上游原生协议（opencode）：chat/anthropic/responses/systemone。
   *  systemone 模型无法用普通聊天/消息接口调用，卡片会标注提示。 */
  native_protocol?: string
  temperature?: number
  top_p?: number
  vendor?: string
  description?: string
  /** AA 评测数据（可选） */
  benchmark?: AABenchmark
  /** 支持该模型的档位集合（拉目录时按账号收集） */
  profiles?: string[]
  /** 逐账号模型目录确认的可用账号 UID，仅管理端使用。 */
  account_uids?: string[]
  /** 能调用该模型的账号（后端已叠加实时状态），供账号标签展示 */
  accounts?: ModelAccount[]
}

/** 模型条目里的"可调用账号"（含实时状态） */
export interface ModelAccount {
  uid: string
  /** 显示名：别名 → 昵称(若可读) → uid 短码 */
  label: string
  profile?: string
  /** 站点内部标识（domestic/international），一般用 site_label 展示 */
  site?: string
  /** 站点中文名（国内/国际），由后端下发，前端不再自己维护映射 */
  site_label?: string | null
  enabled?: boolean
  healthy?: boolean
  cooldown_until?: number
  /** 仅当前模型达到每日上限；账号的其它模型仍可使用 */
  model_cooldown?: boolean
  model_cooldown_until?: number
  model_cooldown_reason?: string
}

export interface ProtocolStat {
  protocol: string
  count: number
  tokens: number
}

export interface ModelStat {
  model: string
  count: number
  tokens: number
}

/** 按账号聚合的调用统计 */
export interface AccountStat {
  account_uid: string
  /** 显示名（后端已解析别名，账号删除时回退 uid 短码） */
  label?: string
  site?: string | null
  /** 站点中文名（国内/国际） */
  site_label?: string | null
  profile?: string | null
  enabled?: boolean | null
  healthy?: boolean | null
  /** 账号已被删除（历史记录仍保留） */
  removed?: boolean
  count: number
  tokens: number
  credits: number
  ok_count?: number
  unknown_count?: number
}

export interface UsageSummary {
  total_requests: number
  total_tokens: number
  today_requests: number
  today_tokens: number
  by_protocol: ProtocolStat[]
  by_model: ModelStat[]
  by_app?: { app: string; count: number; tokens: number }[]
  /** 按账号聚合（多账号轮询下的核心视角） */
  by_account?: AccountStat[]
  /** 缓存命中聚合（仅统计上游上报过 cached_tokens 的成功请求） */
  cache?: {
    known_rows: number
    cached_tokens: number
    uncached_tokens: number
    /** 0~1；无已知样本时为 null */
    hit_rate: number | null
  }
}

export interface UsagePoint {
  bucket_ts: number
  bucket: string
  count: number
  tokens: number
}

export interface UsageDiagnostics {
  invalid_tokens?: boolean
 queue?: {waits:number; wait_ms:number; queries:number; first_count?:number; last_count?:number; queued?:boolean; available?:boolean; last_http_status?:number; exit_reason:string}
 upstream_route?: string
 upstream_model?: string
 upstream_finish_reason?: string
 cache_reuse?: {previous_input_tokens:number; account_changed:boolean; read_ratio:number}
 media_task_id?: string
 media?: {operation?: string; size?: string; n?: number; seconds?: number; resolution?: string; aspect_ratio?: string; enable_audio?: boolean; output_video_duration?: number; output_video_coefficient?: number}

 content_cleared?: boolean
 token_details?: { reasoning_tokens?: number | null; cache_creation_tokens?: number | null }
  requested_model?: string
  physical_model?: string
  performance?: {
    request_id: string
    http_status?: number
    response_stream?: boolean
    queue_ms: number
    account_wait_ms: number
    total_ms: number
    first_byte_ms?: number
	first_generation_ms?: number
	first_text_ms?: number
	generation_ms?: number
    execution_ms?: number
    attempts: number
    upstream_429: number
    attempt_stages?: { number: number; header_wait_ms: number; http_status: number; headers_finished: boolean; upstream_request_id?: string; stream_error_status?: number }[]
  }
  finish_reason?: string
  requested_output_limits?: Record<string, number>
  effective_output_limits?: Record<string, number>
  compatibility?: 'original' | 'identity' | 'client_metadata'
  images_removed?: number
  images_repaired?: number
  image_recovery?: 'partial' | 'all'
  error_kind?: string
  upstream_started: boolean
}

export interface UsageRecord {
  user_id?: number | null
  app_id?: number | null
  tokens_known?: boolean | number | null
  logged_attempts?: number
  attempt_records?: UsageRecord[]
  diagnostics?: UsageDiagnostics | null
  id: number
  ts: number
  protocol: string
  model: string
  account_uid: string
  input_tokens: number
  output_tokens: number
  total_tokens: number
  latency_ms: number
  status: string
  error?: string | null
  input_content?: string | null
  output_content?: string | null
  reasoning_content?: string | null
  reasoning_effort?: string | null
  credits?: number | null
  /** 只有上游明确提供积分时才为 true；旧服务未提供此字段。 */
  credit_known?: boolean
  app_name?: string | null
  /** 上游 prompt-cache 命中 tokens；null/undefined = 上游未上报（区别于 0 命中） */
  cached_tokens?: number | null
}

export interface ResourceMetrics {
  sampled_at: number
  heap_objects_bytes: number | null
  heap_goal_bytes: number | null
  gc_cycles: number | null
  goroutines: number
  go_memory_in_use_bytes: number
  request_body_bytes: number
  database_bytes: number | null
  wal_bytes: number | null
  usage: { write_attempts: number; write_errors: number; write_average_ms: number; maintenance_runs: number; maintenance_last_ms: number; maintenance_errors: number; maintenance_running: boolean }
}

export interface Overview {
  providers?: ProviderSummary[]
  resource_metrics?: ResourceMetrics
  display_accounts?: AccountInfo[]
  call_metrics?: { recent?: { request_id: string; attempts: number; http_status: number; attempt_stages?: { number: number; header_wait_ms: number; http_status: number; headers_finished: boolean; upstream_request_id?: string }[] }[]; requests: number; errors: number; incomplete: number; attempts: number; upstream_429: number; wait_p95_ms: number | null; queue_p95_ms: number | null; account_wait_p95_ms: number | null; execution_p95_ms: number | null; first_byte_p95_ms: number | null; total_p95_ms: number | null }
  admission?: { limits_disabled?: boolean; waiting_reasons?: Record<string, number>; memory_pressure?: boolean; buffer_reserved_bytes?: number; buffer_budget_bytes?: number; shared_running?: number; shared_capacity?: number; account_running?: Record<string,number>; account_capacity?: number; running: number; queued: number; capacity: number; queue_capacity: number; oldest_wait_ms: number; wait_limit_ms: number; rejected: Record<string,number> }
  request_body_bytes?: number
  accounts: AccountInfo[]
  /** 预警提示（后端按当前额度状态实时计算，仅用于展示） */
  alerts?: OverviewAlert[]
  models: string[]
  /** 缓存的模型数量 */
  model_count?: number
  /** 模型目录来源：dynamic=上游实时 / static=内置 */
  model_source?: string
  usage: Pick<UsageSummary, 'today_requests' | 'today_tokens'> & Partial<UsageSummary>
  recent: UsageRecord[]
  prediction?: {
    predicted_tokens: number | null
    partial: boolean
    estimated_pools: number
    total_pools: number
    error?: string
    providers: {
      provider: string
      label: string
      predicted_tokens: number | null
      partial: boolean
      estimated_pools: number
      free_models: string[]
      reason?: string
      pools: {
        label: string
        remaining: number | null
        unit: string
        predicted_tokens: number | null
        tokens_per_unit?: number
        status: string
        reason: string
        stale: boolean
        deferred: boolean
        excluded_credits: number
        window_days: number
        samples: number
        legacy_samples: number
        scope: string
        account_count: number
        known_balances: number
        eligible_accounts: number
        accounts: { label: string; remaining: number | null; included: boolean; reason: string; stale: boolean; deferred: boolean; expires_at: number | null; expiring: number }[]
        models: { model: string; token_share: number; credits_per_million_tokens: number | null; samples: number; window_days: number }[]
        missing_models: string[]
      }[]
    }[]
  }
}

export interface CheckinResult {
  uid: string
  ok: boolean
  already: boolean
  message?: string
}

export interface CheckinResponse {
  ok: boolean
  results: CheckinResult[]
  skipped?: string[]
}

export interface RecordsResponse {
  records: UsageRecord[]
  /** 符合筛选条件的总数（服务端分页） */
  total: number
  page?: number
  page_size?: number
}

/** 供应商摘要（GET /admin/providers 的每一项） */
export interface ProviderSummary {

  maintenance?: { key: string; label: string; description: string; default: boolean }[]
  config_editor?: string
  name: string
  display_name: string
  ready: boolean
  default?: boolean
  /** 能力标记，驱动动作按钮/列的显隐：accounts/models/checkin/credits/oauth/upload/config/local_detect/add_account */
  capabilities: string[]
  /** 概览卡片用的摘要数字（各供应商形状不同） */
  status: Record<string, unknown>
  /** 未就绪时的配置指引 */
  notes?: string
}

/** 供应商详情（GET /admin/providers/{name}）：摘要字段 + 账号/模型行 */
export interface ResourceAction {
  label: string
  enabled: boolean
  reason?: string
  value?: string
  confirmation?: string
}
export interface ResourceSummary {
  status?: string
  quota?: { remaining: number | null; total: number | null; expires_at: number | null; stale: boolean; refresh_failed: boolean }
  id: string
  kind: string
  label: string
  source?: string
  region?: string
  actions: Record<string, ResourceAction>
}

export interface ProviderDetail extends ProviderSummary {
  resources?: ResourceSummary[]
  accounts: Record<string, unknown>[]
  models: Record<string, unknown>[]
}

/** 扫码登录可选项（GET /admin/providers/{name}/oauth/options 的每一项） */
export interface OAuthOption {
  key: string
  label: string
  default?: string
  values: { value: string; label: string }[]
}

/** 应用（API Key）信息 */
export interface AppInfo {
  id: number
  name: string
  key_prefix: string
  note: string
  enabled: boolean
  created_at: number
  requests: number
  tokens: number
	tokens_known?: boolean
  credits: number
	credits_known?: boolean
	channel_costs?: {provider:string;credits:number|null;partial?:boolean}[]
  user_id?: number | null
  username?: string
  model_policy?: "follow" | "fixed"
  /** 可用模型白名单（空数组 = 不限制） */
  allowed_models: string[]
}

export interface ActiveSession {
 id: string; model: string; app: string; user_id: number; source: string; version: number
 started_at: number; last_at: number; expires_at: number; requests: number; running: number; waiting: number
 credits: number; credits_known: number; credits_unknown: number; account_uid: string
 pending_action: string; target_uid: string; route_status: string; route_message: string; compatibility?: string
 last_success_uid?: string; last_attempt_uid?: string; agent_requests?: number
}
export interface SessionRow { id: string; provider?: string; controllable?: boolean; session: ActiveSession; account_label: string; target_label: string; last_success_label?: string; last_attempt_label?: string }
export interface SessionAccountOption {
 uid: string; label: string; site: string; remaining: number | null; cost: number | null
 running: number; selectable: boolean; reason: string; cost_relation: string
}

export interface ModelRefreshResult {
  provider: string
  status: 'ok' | 'partial' | 'error' | 'skipped'
  count: number
  added: number
  removed: number
  source: string
  stale: boolean
  message?: string
}

export interface UpdatePolicy { mode: 'off' | 'check' | 'auto'; every_hours: number; start_hour: number; end_hour: number; allow_republished: boolean }
export interface UpdateBuild { application: string; version: string; release_build: boolean; repository: string; commit: string; schema: number; os: string; arch: string; build: string }
export interface UpdateStatus { current: UpdateBuild; deployment: {kind:string;can_install:boolean;reason?:string}; policy:UpdatePolicy;phase:string;message:string;latest?:{tag_name:string;html_url:string;body:string};candidate?:{build:UpdateBuild;digest:string;migration:boolean};last_check?:string;available:boolean;same_version:boolean;timezone:string }
