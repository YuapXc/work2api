<script setup lang="ts">
import { useLiveRead } from '@/lib/liveRead'
import { ref, reactive, computed, watch } from 'vue'
import { api } from '@/api/client'
import type { Settings, ProviderSummary } from '@/types'
import { toast } from '@/lib/toast'
import { confirm } from '@/lib/confirm'
import UpdateManager from '@/components/UpdateManager.vue'
import WPage from '@/components/ui/WPage.vue'
import WCard from '@/components/ui/WCard.vue'
import WButton from '@/components/ui/WButton.vue'
import WInput from '@/components/ui/WInput.vue'
import WTextarea from '@/components/ui/WTextarea.vue'
import WToggle from '@/components/ui/WToggle.vue'
import WSpinner from '@/components/ui/WSpinner.vue'


const loadFailed = ref(false)
const saving = ref(false)
const s = reactive<Record<string, string>>({
  checkin_hours: '',
  credit_refresh_min: '',
 account_check_interval_min: '30',
  model_refresh_hour: '',
  model_ttl_min: '',
  aa_refresh_hour: '',
  keepalive_hour: '',
  model_aliases: '',
  expiry_priority_days: '',
  alert_webhook: '',
  alert_threshold_percent: '',
  alert_expiry_days: '',
  qoder_machine_salt: '',
})
const accountChecks = ref(true)
const keepalive = ref(true)
const maintenanceProviders = ref<ProviderSummary[]>([])
const maintenanceFailed = ref(false)
const maintenanceValues = reactive<Record<string, boolean>>({})
const backupEnabled = ref(false)
const backingUp = ref(false)
const backup = ref<{ status: string; last_success: number | null }>({ status: '', last_success: null })
const backupFailed = ref(false)
async function createBackup() {
  backingUp.value = true
  try { backup.value = await api.createBackup(); backupFailed.value = false; void backupRead.refresh(); toast.success('完整备份已保存到服务器数据目录') }
  finally { backingUp.value = false }
}
const costAware = ref(true)
const alertOn = ref(false)
const aaKeyInput = ref('')
const aaMasked = ref('')
const aaEnabled = ref(false)
const clearAA = ref(false)

let settingsSnapshot: (Settings & Record<string,string>) | undefined
function initializeMaintenance() {
  if (!settingsSnapshot) return
  for (const p of maintenanceProviders.value) for (const option of p.maintenance || []) {
    if (!(option.key in maintenanceValues)) maintenanceValues[option.key] = String(settingsSnapshot[option.key] ?? (option.default ? '1' : '0')) === '1'
  }
}
const settingsRead = useLiveRead(signal => api.getSettings(signal), raw => {
  const data = raw as Settings & Record<string,string>
  const previous=settingsSnapshot
  for (const k of Object.keys(s)) if(data[k]!=null && (!previous || s[k]===String(previous[k]??''))) s[k]=String(data[k])
  for(const [target,key,fallback] of [[accountChecks,'account_check_enabled','1'],[keepalive,'keepalive_enabled','1'],[backupEnabled,'backup_enabled','0'],[costAware,'cost_aware_routing','1'],[alertOn,'alert_enabled','0']] as const) {
    if(!previous || target.value===(String(previous[key]??fallback)==='1')) target.value=String(data[key]??fallback)==='1'
  }
  settingsSnapshot=data
  aaEnabled.value=!!data.aa_enabled;aaMasked.value=data.aa_api_key_masked||''
  loadFailed.value=false
  initializeMaintenance()
}, { interval: 30000, enabled: () => loadFailed.value && !saving.value })
const providerRead = useLiveRead(signal => api.getProviders(signal), result => {
  maintenanceProviders.value=result.providers.filter(p=>p.maintenance?.length)
  initializeMaintenance()
  maintenanceFailed.value=false
}, { interval: 30000, enabled: () => maintenanceFailed.value && !saving.value })
const backupRead = useLiveRead(signal => api.backupStatus(signal), value => { backup.value=value;backupFailed.value=false }, { interval: 30000, enabled: () => !backingUp.value })
const loading=settingsRead.loading
watch(settingsRead.error, value => { loadFailed.value=!!value })
watch(providerRead.error, value => { maintenanceFailed.value=!!value })
watch(backupRead.error, value => { backupFailed.value=!!value })
async function load() { await Promise.all([settingsRead.refresh(),providerRead.refresh(),backupRead.refresh()]) }

async function save() {
  if (loading.value || loadFailed.value || saving.value) return
  saving.value = true
  try {
    if (maintenanceValues.qoder_continue_with_credits && settingsSnapshot?.qoder_continue_with_credits !== '1') {
      if (!await confirm({ title: '允许 Qoder 使用 Credits 继续调用？', body: '模型当日额度用尽且上游明确要求确认时，网关会再发送一次请求，该次调用可能扣除账号 Credits。', okText: '确认启用' })) return
    }
    const payload: Record<string, unknown> = {
      ...s,
      account_check_enabled: accountChecks.value ? '1' : '0',
      keepalive_enabled: keepalive.value ? '1' : '0',
      backup_enabled: backupEnabled.value ? '1' : '0',
      cost_aware_routing: costAware.value ? '1' : '0',
      alert_enabled: alertOn.value ? '1' : '0',
    }
    for (const p of maintenanceProviders.value) for (const option of p.maintenance || []) payload[option.key] = maintenanceValues[option.key] ? '1' : '0'
    if (clearAA.value) payload.clear_aa_api_key = true
    else if (aaKeyInput.value.trim()) payload.aa_api_key = aaKeyInput.value.trim()
    await api.saveSettings(payload as Partial<Settings>)
    aaKeyInput.value = ''
    clearAA.value = false
    toast.success('设置已保存')
    await load()
  } finally {
    saving.value = false
  }
}

const aaStatus = computed(() => (clearAA.value ? '将在保存后清除' : aaEnabled.value ? `已配置 ${aaMasked.value}` : '未配置'))

// 凭证导出：拉取 JSON 并触发浏览器下载（axios 拦截器返回 data 本身）
const exporting = ref(false)
async function exportCreds() {
  exporting.value = true
  try {
    const resp = await fetch('/admin/credentials/export', {
      headers: { 'X-Admin-Token': localStorage.getItem('workbuddy_admin_token') || '' },
    })
    if (!resp.ok) throw new Error(`HTTP ${resp.status}`)
    const blob = await resp.blob()
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = resp.headers.get('Content-Disposition')?.match(/filename="([^"]+)"/)?.[1] || 'work2api-credentials.json'
    a.click()
    URL.revokeObjectURL(url)
    toast.success('凭证已导出')
  } catch (e) {
    toast.error(`导出失败：${e instanceof Error ? e.message : e}`)
  } finally {
    exporting.value = false
  }
}


</script>

<template>
  <WPage title="设置" sub="自动签到、额度刷新、模型缓存、保活与额度预警的全局配置。">
    <UpdateManager class="mb-4" />
    <template #actions>
      <WButton variant="primary" :disabled="loading || loadFailed" :loading="saving" @click="save"><span>保存设置</span></WButton>
    </template>

    <div v-if="loadFailed" role="alert" class="mb-3 text-small text-warn">设置读取不完整，已暂停保存以避免覆盖现有配置。<WButton class="ml-2" @click="load">重新读取</WButton></div>
    <WSpinner v-if="loading" center label="加载中" />
    <div v-else class="grid gap-4 lg:grid-cols-2">
      <!-- 定时任务 -->
      <WCard title="定时任务" sub="时间用 0–23 的整点，多个用英文逗号分隔。">
        <div class="space-y-3.5">
          <div class="grid grid-cols-[1fr_9rem] items-center gap-3">
            <label class="text-small text-muted">签到时间（时）</label>
            <WInput v-model="s.checkin_hours" placeholder="9,21" />
          </div>
          <div class="grid grid-cols-[1fr_9rem] items-center gap-3">
            <label class="text-small text-muted">额度刷新间隔（分）</label>
            <WInput v-model="s.credit_refresh_min" placeholder="30" />
          </div>
          <div class="rounded-lg border border-line p-3 space-y-3">
            <div class="flex items-center justify-between gap-3"><div><label for="account-checks" class="text-small text-ink">定时账号检查</label><p class="text-micro text-faint">只读验证，复用近期维护结果；不会定时调用模型或启用已停用账号。</p></div><WToggle id="account-checks" v-model="accountChecks" /></div>
            <div class="grid grid-cols-[1fr_9rem] items-center gap-3"><label class="text-small text-muted">检查间隔（分）</label><WInput v-model="s.account_check_interval_min" placeholder="30" :disabled="!accountChecks" /></div>
          </div>
          <p v-if="maintenanceFailed" role="status" class="text-small text-warn">渠道维护选项暂不可用，保存其他设置时会保留当前维护配置。</p>
          <div v-for="p in maintenanceProviders" :key="p.name" class="space-y-3 rounded-lg border border-line p-3">
            <div class="text-small font-medium text-ink">{{ p.display_name }} 设置与维护</div>
            <div v-for="option in p.maintenance" :key="option.key" class="flex items-center justify-between gap-3">
              <div><label :for="option.key" class="text-small text-muted">{{ option.label }}</label><p class="text-micro text-faint">{{ option.description }}</p></div>
              <WToggle :id="option.key" v-model="maintenanceValues[option.key]" />
            </div>
          </div>
          <div class="grid grid-cols-[1fr_9rem] items-center gap-3">
            <label class="text-small text-muted">模型目录刷新（时）</label>
            <WInput v-model="s.model_refresh_hour" placeholder="6" />
          </div>
          <div class="grid grid-cols-[1fr_9rem] items-center gap-3">
            <label class="text-small text-muted">模型缓存 TTL（分）</label>
            <WInput v-model="s.model_ttl_min" placeholder="60" />
          </div>
          <div class="grid grid-cols-[1fr_9rem] items-center gap-3">
            <label class="text-small text-muted">AA 评测刷新（时）</label>
            <WInput v-model="s.aa_refresh_hour" placeholder="7" />
          </div>
        </div>
      </WCard>

      <WCard title="完整备份" sub="保存在服务器 DATA_DIR/backups，含密钥和凭据；请保护并另存副本。">
        <div class="space-y-3.5">
          <div class="flex items-center justify-between">
            <label class="text-small text-muted">每日自动备份（保留最近 7 份）</label>
            <WToggle v-model="backupEnabled" />
          </div>
          <p class="text-micro text-faint">开关在保存设置后生效。有调用或数据操作时稍后重试；捕获快照期间短暂协调数据访问。服务器反代、证书等额外文件需通过 BACKUP_EXTRA_PATHS 配置。</p>
          <p v-if="backupFailed" role="status" class="text-micro text-warn">备份状态暂不可用。</p>
          <p v-else class="text-micro text-muted">最近成功：{{ backup.last_success ? new Date(backup.last_success * 1000).toLocaleString() : '暂无' }} · {{ ({ running: '备份中', failed: '失败，请查看服务日志', complete: '完成' } as Record<string, string>)[backup.status] || '未执行' }}</p>
          <WButton :loading="backingUp" @click="createBackup">立即备份</WButton>
        </div>
      </WCard>

      <!-- 保活 -->
      <WCard title="Token 保活" sub="定时轻量请求，避免长期不用的账号令牌过期。">
        <div class="space-y-3.5">
          <div class="flex items-center justify-between">
            <label class="text-small text-muted">启用保活</label>
            <WToggle v-model="keepalive" />
          </div>
          <div class="grid grid-cols-[1fr_9rem] items-center gap-3">
            <label class="text-small text-muted">保活时间（时）</label>
            <WInput v-model="s.keepalive_hour" placeholder="22" :disabled="!keepalive" />
          </div>
        </div>
      </WCard>

      <!-- 成本优先选号 -->
      <WCard title="成本优先选号" sub="多账号命中同一模型时，优先用该模型成本更低的站点账号；限流/出错再轮询其它账号。">
        <div class="space-y-3.5">
          <div class="flex items-center justify-between">
            <label class="text-small text-muted">启用成本优先</label>
            <WToggle v-model="costAware" />
          </div>
          <p class="text-micro text-faint">
            关闭则回到纯加权轮换。成本为最高优先级：只要有更便宜的账号可用就用它（更贵账号里临近到期的额度可能因此用不完）；限流/冷却时才轮到较贵的账号。
          </p>
          <div class="flex items-center justify-between border-t border-line pt-3">
            <label class="text-small text-muted">临期优先窗口（天）</label>
            <WInput v-model="s.expiry_priority_days" placeholder="7" class="w-24" />
          </div>
          <p class="text-micro text-faint">
            同成本账号里，余额在该天数内到期的会被优先命中；到期临近的账号中，按各资源包「窗口内即将过期的余额」大小加权——过期越多的越先烧，尽量不浪费。按上游逐个资源包的真实到期时间计算，非账号级周期时间。
          </p>
        </div>
      </WCard>

      <WCard title="模型别名" sub="每行一条 别名=真实模型，让客户端用自定义名称调用。">
        <WTextarea v-model="s.model_aliases" :rows="6" placeholder="claude-latest=claude-sonnet-4-5&#10;gpt=gpt-5" />
      </WCard>

      <!-- AA 评测 -->
      <WCard title="AA 评测密钥" :sub="`当前状态：${aaStatus}`">
        <label class="mb-1.5 block text-small text-muted">API Key</label>
        <WInput v-model="aaKeyInput" type="password" placeholder="填写以更新（留空则保持不变）" :disabled="clearAA" class="mb-2.5" />
        <label class="flex items-center gap-2 text-small text-muted">
          <input type="checkbox" v-model="clearAA" class="accent-brand" /> 清除已保存的密钥
        </label>
      </WCard>

      <!-- 额度预警 -->
      <WCard title="额度预警" sub="低于阈值或临近到期时，向 Webhook 推送提醒。" class="lg:col-span-2">
        <div class="space-y-3.5">
          <div class="flex items-center justify-between">
            <label class="text-small text-muted">启用预警推送</label>
            <WToggle v-model="alertOn" />
          </div>
          <div class="grid grid-cols-[10rem_1fr] items-center gap-3">
            <label class="text-small text-muted">Webhook 地址</label>
            <WInput v-model="s.alert_webhook" placeholder="企微 / 飞书 / Bark，按 URL 自动识别" :disabled="!alertOn" />
          </div>
          <div class="grid gap-3 sm:grid-cols-2">
            <div class="grid grid-cols-[10rem_1fr] items-center gap-3">
              <label class="text-small text-muted">余额阈值（%）</label>
              <WInput v-model="s.alert_threshold_percent" placeholder="20" :disabled="!alertOn" />
            </div>
            <div class="grid grid-cols-[10rem_1fr] items-center gap-3">
              <label class="text-small text-muted">到期提前（天）</label>
              <WInput v-model="s.alert_expiry_days" placeholder="7" :disabled="!alertOn" />
            </div>
          </div>
        </div>
      </WCard>

      <!-- 凭证导出 -->
      <WCard title="凭证导出" sub="把当前全部渠道的凭证打包下载；用户归属与共享权限需通过完整备份迁移。">
        <div class="flex items-center gap-3">
          <WButton variant="subtle" :loading="exporting" @click="exportCreds"><span>导出凭证</span></WButton>
          <span class="text-small text-muted">文件包含明文密钥，请妥善保管，不要提交到仓库。</span>
        </div>
      </WCard>

      <!-- 高级 -->
      <WCard title="高级" sub="Qoder 设备指纹盐值；一般无需改动。" class="lg:col-span-2">
        <div class="grid grid-cols-[10rem_1fr] items-center gap-3">
          <label class="text-small text-muted">Qoder 机器盐值</label>
          <WInput v-model="s.qoder_machine_salt" placeholder="留空使用默认" />
        </div>
      </WCard>
    </div>
  </WPage>
</template>
