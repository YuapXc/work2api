import axios, { type AxiosInstance, type InternalAxiosRequestConfig } from 'axios'
import { isLiveRead } from '@/lib/liveRead'
import { toast } from '@/lib/toast'
import type {
  AABenchmark, AABenchmarkBinding, AABenchmarkBindingOptions,
  ActiveSession, SessionRow, SessionAccountOption,
  AccountInfo,
  AppInfo,
  CheckinResponse,
  ModelInfo,
  ModelRefreshResult,
  OAuthOption,
  Overview,
  ProviderDetail,
  ProviderSummary,
  RecordsResponse,
  Settings,
  UsagePoint,
  UsageRecord,
  UsageSummary,
} from '@/types'

const http: AxiosInstance = axios.create({
  baseURL: '/',
  timeout: 30000,
  // 管理端认证走 HttpOnly 会话 cookie（/admin/login 签发），浏览器自动携带。
  withCredentials: true,
})

// Management uses only the login cookie. Retire legacy stored recovery credentials
// so they cannot override an individual administrator's identity or audit actor.
localStorage.removeItem('workbuddy_admin_token')
http.interceptors.request.use((config) => {
  const userToken = localStorage.getItem('workbuddy_user_token') || ''
  if (userToken) {
    config.headers['X-User-Token'] = userToken
  }
  return config
})

// 响应拦截：统一错误处理 + GET 幂等请求的指数退避重试
// 说明：仅对 GET（读数据、幂等）自动重试，POST/DELETE 等写操作不重试，避免重复副作用。
const MAX_RETRIES = 2

// 错误提示：toast 自带去重（同文案窗口期内只弹一次），这里直接透传。
function toastOnce(msg: string) {
  toast.error(`请求失败：${msg}`)
}

http.interceptors.response.use(
  (resp) => resp.data,
  async (err) => {
    if (axios.isCancel(err)) return Promise.reject(err)
    const config = err?.config as (InternalAxiosRequestConfig & { _retry?: number }) | undefined
    const method = typeof config?.method === 'string' ? config.method.toLowerCase() : ''
    const status = err?.response?.status as number | undefined
    const localOverload = status === 429 && err?.response?.data?.error?.type === "local_overload"
    // 可重试条件：GET 请求 + （网络错误 / 5xx 服务端错误）+ 未超过重试次数
    const retriable =
      method === 'get' && !isLiveRead(config?.signal) &&
      config !== undefined &&
      (status === undefined || status >= 500 || localOverload) &&
      (config._retry ?? 0) < MAX_RETRIES
    if (retriable) {
      config!._retry = (config!._retry ?? 0) + 1
      const retryAfter = Number(err?.response?.headers?.['retry-after'])
      const base = localOverload && Number.isFinite(retryAfter) && retryAfter > 0
        ? Math.min(retryAfter * 1000, 10000) : 500 * 2 ** ((config!._retry ?? 1) - 1)
      const delay = base + Math.random() * 300
      await new Promise((resolve) => setTimeout(resolve, delay))
      if (config!.signal?.aborted) return Promise.reject(new axios.CanceledError())
      return http(config!)
    }
    const data = err?.response?.data
    const detail = data?.detail
    const msg =
      typeof detail === 'string'
        ? detail
        : data?.error?.message || (typeof data?.error === 'string' ? data.error : '') || data?.message || detail?.error?.message || detail?.message || err.message
    if (!isLiveRead(config?.signal)) toastOnce(msg)
    return Promise.reject(err)
  },
)



export function setUserToken(token: string) {
  if (token) localStorage.setItem('workbuddy_user_token', token)
  else localStorage.removeItem('workbuddy_user_token')
}

export interface ModelRoute { id: number; model: string; name: string; enabled: boolean; members: string[]; revision: number }
export interface RouteMember { id: string; name?: string; provider: string; vision?: boolean; context_length?: number; max_output_tokens?: number }

export interface UsageExport {
  id: string
  status: 'running' | 'cancelling' | 'ready' | 'cancelled' | 'failed'
  count: number
  error?: string
  expires_at?: number
}

export const api = {
 updateStatus: () => http.get<unknown, import('@/types').UpdateStatus>('/admin/update'),
 updateCheck: () => http.post<unknown, import('@/types').UpdateStatus>('/admin/update/check'),
 updateDownload: () => http.post('/admin/update/download'),
 updateInstall: (allow_migration: boolean, expected_digest: string) => http.post('/admin/update/install', {allow_migration,expected_digest}),
 updatePolicy: (policy: import('@/types').UpdatePolicy) => http.post('/admin/update/policy',policy),
 modelRoutes: () => http.get<unknown, { routes: ModelRoute[]; models: RouteMember[]; suggestions: ModelRoute[] }>('/admin/model-routes'),
 saveModelRoute: (route: ModelRoute) => http.post<unknown, { ok: boolean }>('/admin/model-routes', route),
 deleteModelRoute: (route: ModelRoute) => http.delete(`/admin/model-routes/${route.id}?revision=${route.revision}`),
  portalInviteHistory: (code: string, offset = 0) => http.get<unknown, {records: import('./portal').InviteRedemption[]; next_offset: number}>(`/admin/portal/invites/${encodeURIComponent(code)}/history`, {params:{offset}}),
  portalOverview: (signal?: AbortSignal) => http.get<unknown, import('./portal').PortalOverview>('/admin/portal/overview', { signal }),
  adminIdentity: () => http.get<unknown, { identity: import('./portal').AdminIdentity; owner_exists: boolean }>('/admin/identity'),
  adminReauth: (body: { password?: string; token?: string }) => http.post('/admin/identity/reauth', body),
  adminPassword: (old_password: string, new_password: string) => http.post('/admin/identity/password', { old_password, new_password }),
  adminOwner: (target_id: number, claim: boolean) => http.post<unknown, { ok: boolean; login_required: boolean }>('/admin/identity/owner', { target_id, claim }),
  identityAudit: () => http.get<unknown, { records: { id: number; ts: number; actor_name: string; target_name: string; auth_method: string; action: string; before_value: string; after_value: string }[] }>('/admin/identity/audit'),
  portalWrite: (path: string, body: unknown) => http.post<unknown, Record<string, unknown>>('/admin/portal/' + path, body),
  portalDelete: (path: string) => http.delete<unknown, { ok: boolean }>('/admin/portal/' + path),
  health: (signal?: AbortSignal) => http.get<unknown, { available_providers: number; total_providers: number }>('/admin/health', { signal }),
  overview: (signal?: AbortSignal) => http.get<unknown, Overview>('/admin/overview?compact=1', { signal }),
  accounts: () => http.get<unknown, { accounts: AccountInfo[] }>('/admin/accounts'),
  setEnabled: (uid: string, enabled: boolean) =>
    http.post<unknown, { ok: boolean }>(`/admin/accounts/${uid}/${enabled ? 'enable' : 'disable'}`),
  setPriority: (uid: string, priority: number) =>
    http.post<unknown, { ok: boolean; priority: number }>(`/admin/accounts/${uid}/priority`, { priority }),
  // 设置/清除账号别名（传空串即清除，展示回退 nickname → uid 短码）
  setAccountAlias: (uid: string, alias: string) =>
    http.post<unknown, { ok: boolean; alias: string }>(`/admin/accounts/${uid}/alias`, { alias }),
  deleteAccount: (uid: string) => http.delete<unknown, { ok: boolean }>(`/admin/accounts/${uid}`),
  refreshCredits: () => http.post<unknown, { ok: boolean; accounts: AccountInfo[] }>('/admin/credits/refresh'),
  checkin: () => http.post<unknown, CheckinResponse>('/admin/checkin'),
  checkinHistory: (days = 35, signal?: AbortSignal) =>
    http.get<unknown, { days: number; since: string; history: Record<string, string[]>; calendars: Record<string, { history: Record<string, string[]>; today: string; window_date: string; timezone: string }> }>(
      `/admin/checkin/history?days=${days}`, { signal },
    ),
  saveModelDefaults: (model: string, effort: string | null, window: number | null) =>
    http.post('/admin/models/defaults', { model, effort, window }),
  modelTest: (model: string, prompt: string) =>
    http.post<unknown, { ok: boolean; model: string; latency_ms: number; content?: string; error?: string; source?: string; finish_reason?: string }>(
      '/admin/models/test',
      { model, prompt },
      { timeout: 100000 },
    ),
  sessions: () => http.get<unknown, { sessions: SessionRow[] }>('/admin/sessions'),
  sessionAccounts: (id: string) => http.get<unknown, { session: ActiveSession; accounts: SessionAccountOption[] }>(`/admin/sessions/${encodeURIComponent(id)}/accounts`),
  sessionControl: (id: string, version: number, action: 'switch' | 'reselect' | 'cancel', uid = '') => http.post(`/admin/sessions/${encodeURIComponent(id)}`, { version, action, uid }),
  usageSummary: (signal?: AbortSignal) => http.get<unknown, UsageSummary>('/admin/usage/summary', { signal }),
  usageTimeseries: (granularity = 'hour', points = 24, model?: string, signal?: AbortSignal) =>
    http.get<unknown, { granularity: string; points: number; data: UsagePoint[] }>(
      `/admin/usage/timeseries?granularity=${granularity}&points=${points}${model ? `&model=${encodeURIComponent(model)}` : ''}`,
      { signal },
    ),
  // 服务端分页：page/page_size + 筛选条件，返回 records + total（总数驱动分页器）
  startUsageExport: (input: { channel?: string; account_uid?: string; protocol?: string; model?: string; app_name?: string; status?: string; search?: string; timezone: string }) =>
    http.post<unknown, UsageExport>('/admin/usage/exports', input),
  usageExport: (id: string, signal?: AbortSignal) =>
    http.get<unknown, UsageExport>(`/admin/usage/exports/${encodeURIComponent(id)}`, { signal }),
  cancelUsageExport: (id: string) =>
    http.delete<unknown, UsageExport>(`/admin/usage/exports/${encodeURIComponent(id)}`),
  usageRecent: (page = 1, pageSize = 20, filters: { channel?: string; account_uid?: string; protocol?: string; model?: string; app_name?: string; status?: string; search?: string } = {}, signal?: AbortSignal) => {
    const p = new URLSearchParams({ page: String(page), page_size: String(pageSize), light: '1', group: 'request' })
    if (filters.channel) p.set('channel', filters.channel)
    if (filters.account_uid) p.set('account_uid', filters.account_uid)
    if (filters.protocol) p.set('protocol', filters.protocol)
    if (filters.model) p.set('model', filters.model)
    // app_name 允许空字符串（筛"未记录应用"的旧记录），用 != null 判断而非真值
    if (filters.app_name != null) p.set('app_name', filters.app_name)
    if (filters.status) p.set('status', filters.status)
    // 内容关键字（在输入/输出/思考链三列里做字面匹配，服务端已转义通配符）
    if (filters.search) p.set('search', filters.search)
    return http.get<unknown, RecordsResponse>(`/admin/usage/recent?${p.toString()}`, { signal })
  },
  // 单条记录详情（含完整输入/输出/COT）：列表走 light 投影，点开详情才按需取大文本
  usageDetail: (id: number) => http.get<unknown, { record: UsageRecord }>(`/admin/usage/${id}`),
  usageFilters: (signal?: AbortSignal) =>
    http.get<unknown, {
      accounts: {channel:string;id:string}[]
      protocols: string[]
      models: string[]
      apps: string[]          // 现存应用（与应用页一致）
      apps_history: string[]  // 已删除应用的历史记录名
      has_unnamed?: boolean   // 是否存在未记录应用的旧记录
      statuses: string[]
    }>('/admin/usage/filters', { signal }),
  models: (signal?: AbortSignal) => http.get<unknown, { models: ModelInfo[]; source?: 'dynamic' | 'static' }>('/admin/models', { signal }),
  modelCatalog: (signal?: AbortSignal) => http.get<unknown, { models: ModelInfo[] }>('/admin/models/catalog', { signal }),
  modelsRefresh: (provider?: string) =>
    http.post<unknown, { ok: boolean; models: ModelInfo[]; source?: 'dynamic' | 'static'; warnings?: string[]; providers?: ModelRefreshResult[] }>('/admin/models/refresh', {}, { params: provider ? { provider } : undefined }),
  // AA（Artificial Analysis）评测：按带命名空间的模型 id 返回智能/编码/数学指数
  benchmarks: (signal?: AbortSignal) =>
    http.get<unknown, { configured: boolean; models: Record<string, AABenchmark>; binding_states?: Record<string, 'review' | 'conflict'> }>('/admin/models/benchmarks', { signal }),
  benchmarksRefresh: () =>
    http.post<unknown, { ok: boolean; configured: boolean }>('/admin/models/benchmarks/refresh'),
  benchmarkBinding: (model: string, q?: string) =>
    http.get<unknown, AABenchmarkBindingOptions>('/admin/models/benchmarks/binding', { params: { model, q } }),
  saveBenchmarkBinding: (model: string, binding: AABenchmarkBinding) =>
    http.post<unknown, { ok: boolean }>('/admin/models/benchmarks/binding', { model, binding }),

  // ---------- 多供应商（workbuddy / qoder / opencode）统一管理 ----------
  // 摘要列表：驱动左侧导航的供应商子项与概览页的供应商卡片
  getProviders: (signal?: AbortSignal) => http.get<unknown, { providers: ProviderSummary[] }>('/admin/providers', { signal }),
  // 单供应商详情：摘要字段 + accounts[] + models[]
  getProvider: (name: string, signal?: AbortSignal) =>
    http.get<unknown, ProviderDetail>(`/admin/providers/${encodeURIComponent(name)}`, { signal }),
  // 供应商签到（qoder 返回逐账号结果；workbuddy 另含 skipped/accounts）
  providerCheckin: (name: string) =>
    http.post<unknown, Record<string, unknown>>(`/admin/providers/${encodeURIComponent(name)}/checkin`),
  // 供应商额度刷新（qoder 返回 quota 或 unsupported；workbuddy 返回 accounts）
  providerCredits: (name: string) =>
    http.post<unknown, Record<string, unknown>>(`/admin/providers/${encodeURIComponent(name)}/credits/refresh`),

  // ---------- 供应商逐账号动作（qoder 原生账号）：激活 / 重命名 / 删除 ----------
  // 设为激活账号（qoder 对应 workbuddy 的优先级：由哪个账号服务请求）
  providerAccountSettings: (name: string, id: string, patch: { enabled?: boolean; priority?: number }) =>
    http.post<unknown, { ok: boolean }>(`/admin/providers/${encodeURIComponent(name)}/accounts/${encodeURIComponent(id)}/settings`, patch),
  providerRenewAccount: (name: string, id: string) => http.post(`/admin/providers/${encodeURIComponent(name)}/accounts/${encodeURIComponent(id)}/renew`),
  providerActivateAccount: (name: string, id: string) =>
    http.post<unknown, { ok: boolean }>(
      `/admin/providers/${encodeURIComponent(name)}/accounts/${encodeURIComponent(id)}/activate`),
  // 重命名账号（body 传 name）
  providerRenameAccount: (name: string, id: string, name2: string) =>
    http.post<unknown, { ok: boolean }>(
      `/admin/providers/${encodeURIComponent(name)}/accounts/${encodeURIComponent(id)}/rename`, { name: name2 }),
  // 删除账号
  providerDeleteAccount: (name: string, id: string) =>
    http.delete<unknown, { ok: boolean }>(
      `/admin/providers/${encodeURIComponent(name)}/accounts/${encodeURIComponent(id)}`),
  // 凭 token 添加账号（qoder PAT；无浏览器/扫码的服务器路径）
  providerImportAccount: (name: string, token: string, opts: Record<string, unknown>) =>
    http.post<unknown, { ok: boolean; account: Record<string, unknown>; models_verified?: boolean; message?: string }>(
      `/admin/providers/${encodeURIComponent(name)}/accounts/import`, { token, ...opts }),
	providerImportLocal: (name:string) => http.post<unknown,{results:{status:string;message?:string}[]}>(`/admin/providers/${encodeURIComponent(name)}/accounts/import-local`,{}),

  // ---------- 供应商扫码登录（OAuth）：options / begin / poll ----------
  // 登录可选项（如 qoder 的区域 cn / global），驱动弹窗里的选择项
  providerOAuthOptions: (name: string) =>
    http.get<unknown, { options: OAuthOption[] }>(`/admin/providers/${encodeURIComponent(name)}/oauth/options`),
  // 发起扫码登录：返回 login_id 与可在浏览器打开的授权链接
  providerOAuthBegin: (name: string, opts: Record<string, unknown>, signal?: AbortSignal) =>
    http.post<unknown, { login_id: string; login_url: string; expires_at?: number; manual_callback?: boolean }>(`/admin/providers/${encodeURIComponent(name)}/oauth/begin`, opts, { signal }),
	providerOAuthComplete: (name:string,loginId:string,callbackURL:string) => http.post(`/admin/providers/${encodeURIComponent(name)}/oauth/complete`,{login_id:loginId,callback_url:callbackURL}),
  // 轮询登录状态：pending 等待授权，ready 成功（含 account），error 失败（含 message）
  providerOAuthPoll: (name: string, loginId: string, signal?: AbortSignal) =>
    http.post<unknown, { status: 'pending' | 'ready' | 'error' | 'expired'; models_verified?: boolean; message?: string; account?: Record<string, unknown> }>(
      `/admin/providers/${encodeURIComponent(name)}/oauth/poll`, { login_id: loginId }, { signal }),

  // 供应商配置编辑（opencode 密钥层级）：读取 / 保存并热重载
  providerDeviceAuthorization: (name: string, action: string, payload: Record<string, unknown> = {}, signal?: AbortSignal) =>
    http.post<unknown, Record<string, any>>(`/admin/providers/${encodeURIComponent(name)}/device-authorization`, { ...payload, action }, { signal }),
  providerGetConfig: (name: string) =>
    http.get<unknown, Record<string, unknown>>(`/admin/providers/${encodeURIComponent(name)}/config`),
  providerSaveConfig: (name: string, patch: Record<string, unknown>) =>
    http.post<unknown, { ok: boolean; config?: Record<string, unknown> }>(
      `/admin/providers/${encodeURIComponent(name)}/config`, patch),

  accountIdentity: (name: string, id: string) => http.get<unknown, { profile: string; endpoint: string; headers: Record<string,string>; present: Record<string,boolean>; local_only: boolean }>(`/admin/providers/${encodeURIComponent(name)}/accounts/${encodeURIComponent(id)}/identity`),
  accountCheckSnapshots: () => http.get<unknown, { results: { provider: string; id: string; check: Record<string, any> | null; test: Record<string, any> | null }[] }>('/admin/account-checks'),
  checkAccount: (name: string, id: string) => http.post<unknown, Record<string, any>>(`/admin/providers/${encodeURIComponent(name)}/accounts/${encodeURIComponent(id)}/check`, {}, { timeout: 35000 }),
  accountTestModels: (name: string, id: string) => http.get<unknown, { models: { id: string; name: string }[] }>(`/admin/providers/${encodeURIComponent(name)}/accounts/${encodeURIComponent(id)}/test-models`),
  testAccount: (name: string, id: string, model: string) => http.post<unknown, Record<string, any>>(`/admin/providers/${encodeURIComponent(name)}/accounts/${encodeURIComponent(id)}/test`, { model }, { timeout: 95000 }),

  // 自动签到 / 额度刷新 设置
  getSettings: (signal?: AbortSignal) => http.get<unknown, Settings>('/admin/settings', { signal }),
  backupStatus: (signal?: AbortSignal) => http.get<unknown, { status: string; last_success: number | null }>('/admin/backups', { signal }),
  createBackup: () => http.post<unknown, { status: string; last_success: number | null }>('/admin/backups', {}, { timeout: 150000 }),
  saveSettings: (data: Partial<Settings>) => http.post<unknown, Settings & { ok: boolean }>('/admin/settings', data),

  // 上传 auth 文件（后端接收 multipart 的 file 字段）
  uploadAuth: (file: File) => {
    const form = new FormData()
    form.append('file', file)
    return http.post<unknown, { ok: boolean; account: AccountInfo; models_verified?: boolean; message?: string }>('/admin/accounts/upload', form, {
      headers: { 'Content-Type': 'multipart/form-data' },
    })
  },

  // 扫码登录（对齐 work2api Go 后端：sites / begin / poll）
  oauthSites: () => http.get<unknown, { sites: string[] }>('/admin/oauth/sites'),
  oauthBegin: (site: string, signal?: AbortSignal) =>
    http.post<unknown, { state: string; authUrl: string; site: string; expires_at?: number }>('/admin/oauth/begin', { site }, { signal }),
  oauthPoll: (state: string, site: string, signal?: AbortSignal) =>
    http.post<unknown, { status: 'pending' | 'ready' | 'expired' | 'error'; message?: string; uid?: string; added?: boolean; ok?: boolean }>(
      '/admin/oauth/poll', { state, site }, { signal }),

  // 应用 API Key
  apps: (signal?: AbortSignal) => http.get<unknown, { apps: AppInfo[] }>('/admin/apps', { signal }),
  createApp: (name: string, note = '', allowed_models?: string[]) =>
    http.post<unknown, { ok: boolean; id: number; app_id: number; name: string; key: string }>(
      '/admin/apps', { name, note, allowed_models }),
  appKey: (id: number) =>
    http.get<unknown, { ok: boolean; key: string | null; unavailable?: boolean; message?: string }>(`/admin/apps/${id}/key`),
  toggleApp: (id: number) => http.post<unknown, { ok: boolean; enabled: boolean }>(`/admin/apps/${id}/toggle`),
  setAppModels: (id: number, allowedModels: string[] | null, model_policy: "follow" | "fixed" = "fixed") =>
    http.post<unknown, { ok: boolean; allowed_models: string[]; warnings: string[] }>(
      `/admin/apps/${id}/models`, { allowed_models: allowedModels,model_policy }),
  deleteApp: (id: number) => http.delete<unknown, { ok: boolean }>(`/admin/apps/${id}`),

  // ---------- 管理员登录（HttpOnly 会话 cookie） ----------
  // 空 body 的 POST /admin/login 即会话探测，后端不消耗限速配额
  loginProbe: () => http.post<unknown, { ok: boolean; probe?: boolean }>('/admin/login', {}),
  login: (token: string) => http.post<unknown, { ok: boolean; message?: string }>('/admin/login', { token }),
  logout: () => http.post<unknown, { ok: boolean }>('/admin/logout'),
}
