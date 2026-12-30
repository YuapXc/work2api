<script setup lang="ts">
import { useLiveRead } from '@/lib/liveRead'
import { ref, computed, onMounted, onUnmounted, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api, type UsageExport } from '@/api/client'
import type { UsageSummary, UsagePoint, UsageRecord } from '@/types'
import { int, abbr, pct } from '@/lib/format'
import WPage from '@/components/ui/WPage.vue'
import WCard from '@/components/ui/WCard.vue'
import WTabs from '@/components/ui/WTabs.vue'
import WStat from '@/components/ui/WStat.vue'
import WButton from '@/components/ui/WButton.vue'
import WInput from '@/components/ui/WInput.vue'
import WSelect from '@/components/ui/WSelect.vue'
import WModal from '@/components/ui/WModal.vue'
import WSpinner from '@/components/ui/WSpinner.vue'
import WIcon from '@/components/ui/WIcon.vue'
import TrendChart from '@/components/TrendChart.vue'
import BarList from '@/components/BarList.vue'
import RequestLogTable from '@/components/RequestLogTable.vue'
import RequestLogDetail from '@/components/RequestLogDetail.vue'
import SessionsPanel from '@/components/SessionsPanel.vue'

const route = useRoute()
const router = useRouter()
const tab = ref(['logs', 'sessions'].includes(String(route.query.tab)) ? String(route.query.tab) : 'analytics')
watch(tab, (t) => { router.replace({ query: {...route.query, tab: t !== 'analytics' ? t : undefined} }); loadTab(t) })
watch(() => route.query.tab, (value) => { tab.value = ['logs', 'sessions'].includes(String(value)) ? String(value) : 'analytics' })

// ================= 分析 =================
const summary = ref<UsageSummary | null>(null)
const points = ref<UsagePoint[]>([])
const granularity = ref('hour')
const metric = ref<string>('count')
const summaryRead = useLiveRead(signal => api.usageSummary(signal), value => { summary.value = value }, { interval: 20000, enabled: () => tab.value === 'analytics', immediate: false })
const trendRead = useLiveRead(signal => api.usageTimeseries(granularity.value, granularity.value === 'hour' ? 24 : 30, undefined, signal), value => { points.value = value.data || [] }, { interval: 20000, enabled: () => tab.value === 'analytics', immediate: false })
const anaLoading = summaryRead.loading
const analyticsError = computed(() => summaryRead.error.value || trendRead.error.value)
function loadAnalytics() { void summaryRead.refresh(); void trendRead.refresh() }
watch(granularity, () => { void trendRead.refresh() })

const protocolBars = computed(() =>
  (summary.value?.by_protocol || []).map((p) => ({ label: p.protocol, value: p.count, sub: abbr(p.tokens) + ' tok' })),
)
const modelBars = computed(() =>
  (summary.value?.by_model || []).slice(0, 10).map((m) => ({ label: m.model, value: m.count, sub: abbr(m.tokens) + ' tok' })),
)
const appBars = computed(() =>
  (summary.value?.by_app || []).map((a) => ({ label: a.app || '(未命名)', value: a.count, sub: abbr(a.tokens) + ' tok' })),
)
const accountBars = computed(() =>
  (summary.value?.by_account || []).map((a) => ({
    label: (a.label || a.account_uid.slice(0, 8)) + (a.removed ? ' (已删除)' : ''),
    value: a.count,
    sub: abbr(a.tokens) + ' tok',
  })),
)

// 缓存命中：仅上游上报过 cached_tokens 的请求参与统计。
// cached / (cached + 未命中输入)；输入里包含缓存的增量部分才是"可命中"的总量。
const cacheStats = computed(() => {
  const c = summary.value?.cache
  if (!c || !c.known_rows || c.hit_rate == null) return null
  return { rows: c.known_rows, hitRate: pct(c.hit_rate), cached: c.cached_tokens, uncached: c.uncached_tokens }
})

// ================= 日志 =================
const records = ref<UsageRecord[]>([])
const total = ref(0)
const page = ref(1)
const pageSize = 20

const detailError = ref('')
let logVersion=0, detailVersion=0, disposed=false
onUnmounted(()=>{disposed=true;logVersion++;detailVersion++})
const filters = ref<{ channel?: string; account_uid?: string; protocol?: string; model?: string; app_name?: string; status?: string; search?: string }>({
 channel:typeof route.query.channel==='string'?route.query.channel:undefined,
 account_uid:typeof route.query.channel==='string' && typeof route.query.account_uid==='string'?route.query.account_uid:undefined,
})
const filterOpts = ref<{ accounts:{channel:string;id:string}[]; protocols: string[]; models: string[]; apps: string[]; apps_history: string[]; statuses: string[] }>({
  accounts:[], protocols: [], models: [], apps: [], apps_history: [], statuses: [],
})
const searchInput = ref('')

// Channel-scoped labels prevent identically named resource IDs from colliding.
const labelMap = ref<Record<string, string>>({})
const labelProviders = ref<string[]>([])
const defaultLabelProvider = ref('workbuddy')
const labelsRead=useLiveRead(async signal=>{
  const providers=(await api.getProviders(signal)).providers
  const results=await Promise.allSettled(providers.map(p=>api.getProvider(p.name,signal)))
  return {providers,results}
}, ({providers,results})=>{
  labelProviders.value=providers.map(p=>p.name);defaultLabelProvider.value=providers.find(p=>p.default)?.name||''
  const next: Record<string,string>={}
  results.forEach((result,i)=>{
    const prefix=providers[i].name+'/'
    if(result.status==='rejected'){for(const [key,value] of Object.entries(labelMap.value))if(key.startsWith(prefix))next[key]=value;return}
    const resources=result.value.resources||[], counts=new Map<string,number>()
    for(const resource of resources)counts.set(resource.label,(counts.get(resource.label)||0)+1)
    for(const resource of resources)next[prefix+resource.id]=resource.label+((counts.get(resource.label)||0)>1?' · '+resource.id.slice(0,8):'')
  })
  labelMap.value=next
}, { interval:60000, immediate:false, enabled:()=>tab.value==='logs' })
const loadAccountLabels=()=>labelsRead.refresh()
function acctLabel(uid?: string | null, model = ''): string {
  if (!uid) return '—'
  const channel = labelProviders.value.find(name => model.startsWith(name + '/')) || defaultLabelProvider.value
  return labelMap.value[channel + '/' + uid] || uid.slice(0, 8)
}

const channelOptions=computed(()=>[...new Set([...labelProviders.value,...filterOpts.value.accounts.map(a=>a.channel)])].sort().map(value=>({value,label:value})))
const accountOptions=computed(()=>{
 const channel=filters.value.channel
 if(!channel)return []
 const ids=new Set(filterOpts.value.accounts.filter(a=>a.channel===channel).map(a=>a.id))
 if(filters.value.account_uid)ids.add(filters.value.account_uid)
 return [...ids].map(id=>({value:id,label:labelMap.value[channel+'/'+id] || id+'（历史记录）'}))
})
function changeChannel(){filters.value.account_uid=undefined;applyFilter()}
watch(()=>[route.query.channel,route.query.account_uid],([channel,uid])=>{
 const c=typeof channel==='string'?channel:undefined
 const a=c && typeof uid==='string'?uid:undefined
 if(c===filters.value.channel && a===filters.value.account_uid)return
 filters.value.channel=c;filters.value.account_uid=a
 resetLogPage()
})

const filtersRead=useLiveRead(signal=>api.usageFilters(signal), f=>{
  filterOpts.value={accounts:f.accounts||[],protocols:f.protocols||[],models:f.models||[],apps:f.apps||[],apps_history:f.apps_history||[],statuses:f.statuses||[]}
}, { interval:60000, immediate:false, enabled:()=>tab.value==='logs' })
const loadFilters=()=>filtersRead.refresh()
const logsRead = useLiveRead(signal => api.usageRecent(page.value, pageSize, { ...filters.value }, signal), res => {
  records.value = res.records || []; total.value = res.total || 0
}, { interval: 20000, immediate: false, enabled: () => tab.value === 'logs' && page.value === 1 && !detailOpen.value })
const logLoading = logsRead.loading
const logError = logsRead.error
const loadLogs = () => logsRead.refresh()

function syncAccountFilter(){void router.replace({query:{...route.query,channel:filters.value.channel || undefined,account_uid:filters.value.account_uid || undefined}})}
function applyFilter() {
 syncAccountFilter()
  filters.value.search = searchInput.value.trim() || undefined
  resetLogPage()
}
function resetFilter() {
  filters.value = {}
  syncAccountFilter()
  searchInput.value = ''
  resetLogPage()
}
const logFilterVersion = ref(0)
function resetLogPage() {
  page.value = 1
  logFilterVersion.value++
}
watch([tab, page, logFilterVersion], () => {
  if (tab.value === 'logs') void loadLogs()
}, { flush: 'post', immediate: true })
const totalPages = computed(() => Math.max(1, Math.ceil(total.value / pageSize)))

// 详情
const detailOpen = ref(false)
const detail = ref<UsageRecord | null>(null)
const detailLoading = ref(false)
async function openDetail(id: number) {
  const version=++detailVersion
  detailOpen.value=true;detailLoading.value=true;detail.value=null;detailError.value=''
  try { const result=await api.usageDetail(id);if(!disposed && version===detailVersion)detail.value=result.record }
  catch(e:any){if(!disposed && version===detailVersion)detailError.value=e?.message || '查询调用详情失败'}
  finally {if(!disposed && version===detailVersion)detailLoading.value=false}
}

const exportJob = ref<UsageExport | null>(null)
const exportStarting = ref(false)
const exportCancelling = ref(false)
const exportPollingFailed = ref(false)
const exportActive = computed(() => exportJob.value?.status === 'running' || exportJob.value?.status === 'cancelling')
let exportTimer: ReturnType<typeof setTimeout> | undefined
let exportPoll: AbortController | undefined

function stopExportPoll() {
  clearTimeout(exportTimer)
  exportPoll?.abort()
  exportPoll = undefined
}

function updateExportJob(job: UsageExport) {
  exportJob.value = job
  clearTimeout(exportTimer)
  if (exportActive.value) {
    exportTimer = setTimeout(() => { void pollExport() }, 1000)
  } else if (job.status === 'ready' && job.expires_at) {
    exportTimer = setTimeout(() => {
      exportJob.value = { ...job, status: 'failed', error: '导出任务已过期，请重新导出。' }
    }, Math.max(0, job.expires_at - Date.now()))
  }
}

async function pollExport() {
  const id = exportJob.value?.id
  if (!id || exportPoll || disposed || exportCancelling.value) return
  const controller = new AbortController()
  exportPoll = controller
  exportPollingFailed.value = false
  try {
    const job = await api.usageExport(id, controller.signal)
    if (disposed || exportPoll !== controller || exportJob.value?.id !== id) return
    updateExportJob(job)
  } catch (error: any) {
    if (disposed || controller.signal.aborted || exportJob.value?.id !== id) return
    if (error?.response?.status === 404) exportJob.value = { id, count: 0, status: 'failed', error: '导出任务已过期，请重新导出。' }
    else exportPollingFailed.value = true
  } finally {
    if (exportPoll === controller) exportPoll = undefined
  }
}

async function exportCSV() {
  if (exportStarting.value || exportActive.value) return
  exportStarting.value = true
  exportPollingFailed.value = false
  try {
    const job = await api.startUsageExport({ ...filters.value, timezone: Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC' })
    if (disposed) { void api.cancelUsageExport(job.id).catch(() => {}); return }
    updateExportJob(job)
  } catch { /* The API client presents the server error. */ }
  finally { exportStarting.value = false }
}

async function cancelExport() {
  const id = exportJob.value?.id
  if (!id || exportCancelling.value) return
  exportCancelling.value = true
  stopExportPoll()
  try {
    const job = await api.cancelUsageExport(id)
    if (!disposed) updateExportJob(job)
  } catch { exportPollingFailed.value = true }
  finally { exportCancelling.value = false }
}

onUnmounted(() => {
  stopExportPoll()
  if (exportActive.value && exportJob.value) {
    void fetch('/admin/usage/exports/' + encodeURIComponent(exportJob.value.id), {
      method: 'DELETE', credentials: 'same-origin', keepalive: true,
    }).catch(() => {})
  }
})

function loadTab(value: string) {
  if (value === 'analytics') loadAnalytics()
  if (value === 'logs') {
    void loadFilters().catch(() => {})
    void loadAccountLabels()
  }
}
onMounted(() => loadTab(tab.value))
</script>

<template>
  <WPage title="流量" sub="调用量分析、调用日志与活跃会话账号调整。">
    <template #actions>
      <WTabs v-model="tab" :tabs="[{ key: 'analytics', label: '分析' }, { key: 'logs', label: '日志' }, { key: 'sessions', label: '会话' }]" />
    </template>

    <!-- ============ 分析 ============ -->
    <template v-if="tab === 'analytics'">
      <p v-if="analyticsError" role="status" class="mb-3 text-small text-warn">部分统计读取失败，稍后自动重试；已有数据继续保留。</p>
      <WSpinner v-if="anaLoading && !summary" center label="加载中" />
        <div v-if="summary" class="mb-4 grid grid-cols-2 gap-3 lg:grid-cols-4">
          <WStat label="累计请求" :value="int(summary?.total_requests)" tone="brand" />
          <WStat label="累计 Tokens" :value="abbr(summary?.total_tokens)" tone="route" />
          <WStat label="今日请求" :value="int(summary?.today_requests)" tone="live" />
          <WStat label="今日 Tokens" :value="abbr(summary?.today_tokens)" />
        </div>

        <!-- 缓存命中：有可统计样本才展示（qoder 等不上报的上游自动隐藏） -->
        <WCard v-if="cacheStats" title="提示词缓存" class="mb-4">
          <template #actions>
            <span class="text-micro text-faint">{{ int(cacheStats.rows) }} 次有效调用</span>
          </template>
          <div class="flex flex-wrap items-center gap-6">
            <div class="min-w-24">
              <div class="text-micro text-faint">命中率</div>
              <div class="mono text-2xl font-semibold text-live">{{ cacheStats.hitRate }}</div>
            </div>
            <div class="min-w-24">
              <div class="text-micro text-faint">命中 Tokens</div>
              <div class="mono text-small text-ink">{{ int(cacheStats.cached) }}</div>
            </div>
            <div class="min-w-24">
              <div class="text-micro text-faint">未命中 Tokens</div>
              <div class="mono text-small text-muted">{{ int(cacheStats.uncached) }}</div>
            </div>
            <div class="h-2 min-w-40 flex-1 overflow-hidden rounded-full bg-bg">
              <div class="h-full rounded-full bg-live/70" :style="{ width: cacheStats.hitRate || '0%' }" />
            </div>
          </div>
        </WCard>

        <WCard title="调用趋势" class="mb-4">
          <template #actions>
            <WTabs v-model="metric" :tabs="[{ key: 'count', label: '请求数' }, { key: 'tokens', label: 'Tokens' }]" />
            <WTabs v-model="granularity" :tabs="[{ key: 'hour', label: '24 小时' }, { key: 'day', label: '30 天' }]" />
          </template>
          <WSpinner v-if="trendRead.loading.value && !points.length" center label="趋势加载中" />
          <TrendChart v-else :data="points" :metric="metric" />
        </WCard>

        <div v-if="summary" class="grid gap-4 lg:grid-cols-2">
          <WCard title="按协议"><BarList :items="protocolBars" tone="brand" /></WCard>
          <WCard title="按账号"><BarList :items="accountBars" tone="live" /></WCard>
          <WCard title="按模型（Top 10）"><BarList :items="modelBars" tone="route" /></WCard>
          <WCard title="按应用"><BarList :items="appBars" tone="warn" /></WCard>
        </div>
    </template>

    <!-- ============ 日志 ============ -->
    <template v-else-if="tab === 'logs'">
      <div class="mb-4 flex flex-wrap items-center gap-2">
        <WInput v-model="searchInput" placeholder="搜索输入/输出/思考内容" class="w-full sm:w-64" @enter="applyFilter">
          <template #prefix><WIcon name="search" :size="16" class="text-faint" /></template>
        </WInput>
        <WSelect v-model="filters.protocol" :options="filterOpts.protocols.map((p) => ({ value: p, label: p }))" placeholder="全部协议" class="w-32" @update:model-value="applyFilter" />
        <WSelect v-model="filters.channel" :options="channelOptions" placeholder="全部渠道" class="w-36" aria-label="筛选渠道" @update:model-value="changeChannel" />
        <WSelect v-model="filters.account_uid" :options="accountOptions" :disabled="!filters.channel" placeholder="全部账号" class="w-48" aria-label="筛选账号" @update:model-value="applyFilter" />
        <WSelect v-model="filters.model" :options="filterOpts.models.map((m) => ({ value: m, label: m }))" placeholder="全部模型" class="w-44" @update:model-value="applyFilter" />
        <WSelect v-model="filters.status" :options="filterOpts.statuses.map((s) => ({ value: s, label: s }))" placeholder="全部状态" class="w-28" @update:model-value="applyFilter" />
        <WButton variant="subtle" size="sm" @click="resetFilter">重置</WButton>
        <div class="ml-auto flex items-center gap-2">
          <WButton variant="ghost" size="sm" :loading="exportStarting" :disabled="exportActive" @click="exportCSV"><WIcon name="download" :size="15" /> 导出</WButton>
          <WButton variant="ghost" size="sm" @click="loadLogs"><WIcon name="refresh" :size="15" /> 刷新</WButton>
        </div>
      </div>

      <div v-if="exportJob" class="mb-3 flex flex-wrap items-center gap-2 text-small text-muted" role="status">
        <template v-if="exportActive">
          <span>{{ exportJob.status === 'cancelling' ? '正在取消导出…' : '正在生成 CSV…' }}</span>
          <WButton v-if="exportJob.status === 'running'" size="sm" :loading="exportCancelling" @click="cancelExport">取消导出</WButton>
          <WButton v-if="exportPollingFailed" size="sm" @click="pollExport">重试读取状态</WButton>
        </template>
        <template v-else-if="exportJob.status === 'ready'">
          <span>CSV 已就绪，共 {{ int(exportJob.count) }} 条，最多保留 15 分钟。</span>
          <a :href="'/admin/usage/exports/' + encodeURIComponent(exportJob.id) + '/download'" download target="_blank" rel="noopener" class="text-brand hover:underline">下载 CSV</a>
        </template>
        <span v-else-if="exportJob.status === 'cancelled'">已取消导出。</span>
        <span v-else class="text-fault">{{ exportJob.error || '导出失败，请重试。' }}</span>
      </div>
      <p v-if="filters.account_uid" class="mb-3 text-micro text-muted">匹配包含此账号尝试的请求，列表保留最终结果。</p>
      <p v-if="logError" class="mb-3 text-small text-fault">{{ logError }}</p>
      <WCard flush>
        <WSpinner v-if="logLoading && !records.length" center label="加载中" />
        <RequestLogTable v-else :rows="records" :account-label="acctLabel" admin @detail="openDetail" />
      </WCard>


      <!-- 分页 -->
      <div v-if="total > pageSize" class="mt-4 flex items-center justify-between text-small text-muted">
        <span>共 <span class="mono text-ink">{{ int(total) }}</span> 条</span>
        <div class="flex items-center gap-2">
          <WButton size="sm" variant="subtle" :disabled="page <= 1" @click="page--">上一页</WButton>
          <span class="mono">{{ page }} / {{ totalPages }}</span>
          <WButton size="sm" variant="subtle" :disabled="page >= totalPages" @click="page++">下一页</WButton>
        </div>
      </div>
    </template>

    <!-- 记录详情 -->
    <SessionsPanel v-if="tab === 'sessions'" />

    <WModal v-model:open="detailOpen" size="xl" title="调用详情">
      <WSpinner v-if="detailLoading" label="加载中" />
      <p v-else-if="detailError" class="text-small text-fault">{{ detailError }}</p>
      <RequestLogDetail v-else-if="detail" :record="detail" :account-label="acctLabel" admin />
      <template #footer><WButton variant="primary" @click="detailOpen = false">关闭</WButton></template>
    </WModal>
  </WPage>
</template>
