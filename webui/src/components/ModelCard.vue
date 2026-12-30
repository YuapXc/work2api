<script setup lang="ts">
import { computed, ref } from 'vue'
import ModelInfoCard from './ModelInfoCard.vue'
import WButton from './ui/WButton.vue'
import WModal from './ui/WModal.vue'
import WSelect from './ui/WSelect.vue'
import WIcon from './ui/WIcon.vue'
import { api } from '@/api/client'
import { toast } from '@/lib/toast'
import { dt, testSourceLabel } from '@/lib/format'
const props = defineProps<{ model: Record<string, any>; provider: string; benchmarkBinding?: boolean }>()
const emit = defineEmits<{ 'bind-benchmark': []; saved: [] }>()
const m = computed(() => props.model)
const accounts = computed(() => (m.value.accounts || []) as any[])
function accountHint(a: Record<string, any>): string {
  const lines = [a.label || a.uid, a.site_label, a.enabled === false ? '已停用' : '']
  if (a.model_cooldown) {
    lines.push(`当前模型：${m.value.id}`, a.model_cooldown_reason || '当前模型暂不可用')
    if (a.model_cooldown_until) lines.push(`可重试时间：${dt(a.model_cooldown_until, 'YYYY-MM-DD HH:mm:ss')}`)
    lines.push('此冷却仅针对当前模型，其他模型状态单独判断')
  } else if (a.cooldown_until) {
    lines.push(`账号冷却，可重试时间：${dt(a.cooldown_until, 'YYYY-MM-DD HH:mm:ss')}`)
  } else if (!a.healthy) lines.push('当前不可用，请到账号页查看健康详情')
  return lines.filter(Boolean).join('\n')
}
const media = computed(() => ['image', 'video', 'audio'].includes(m.value.model_type))
const systemOne = computed(() => String(m.value.native_protocol || '').toLowerCase() === 'systemone')
const workspaceMode = computed(() => {
  if (systemOne.value) return 'decision'
  if (m.value.model_type === 'audio') return 'transcription'
  if (m.value.model_type === 'video') return 'video'
  return (m.value.media_tags || []).includes('text-to-image') ? 'image' : 'edit'
})
// ---- 一键测试（单模型单次）----
// 不做批量：一次只测一个模型，prompt 可编辑（默认 hi），max_tokens 上限 64。
// 后端有 5s 最小间隔 + 单飞频控。SystemOne 决策模型不支持聊天调用，不给按钮。
interface TestResult {
  ok: boolean
  latency_ms: number
  content?: string
  error?: string
  source?: string
  finish_reason?: string
}
const testResult = ref<TestResult | null>(null)
const testing = ref(false)
const testPrompt = ref('')

const defaultsOpen = ref(false)
const saving = ref(false)
const effort = ref('')
const windowSize = ref('')
const options = computed(() => m.value.defaults)
function editDefaults() {
  effort.value = options.value.effort || ''
  windowSize.value = String(options.value.window || '')
  defaultsOpen.value = true
}
async function saveDefaults() {
  if (saving.value) return
  saving.value = true
  try {
    await api.saveModelDefaults(m.value.id, effort.value || null, Number(windowSize.value) || null)
    defaultsOpen.value = false
    toast.success('模型默认参数已保存')
    emit('saved')
  } finally { saving.value = false }
}

async function runTest() {
  if (testing.value || systemOne.value || media.value) return
  testing.value = true
  testResult.value = null
  try {
    const res: TestResult = await api.modelTest(m.value.id, testPrompt.value || 'hi')
    testResult.value = res
    if (!res.ok) toast.error(`测试失败：${res.error || '未知错误'}`)
  } catch (e: any) {
    testResult.value = { ok: false, latency_ms: 0, error: e?.message || String(e) }
    toast.error('测试请求失败')
  } finally {
    testing.value = false
  }
}

</script>
<template>
  <ModelInfoCard v-bind="props">
    <template #actions>
      <div v-if="systemOne || media" class="flex justify-end">
        <RouterLink
          :to="{ path: '/media', query: { mode: workspaceMode, model: m.id } }"
          class="inline-flex h-8 items-center whitespace-nowrap rounded-lg border border-line px-3 text-small font-medium text-brand transition-colors hover:border-brand focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-brand"
        >{{ systemOne ? '打开决策工作台' : '打开工作台' }}</RouterLink>
      </div>
      <div v-else>
        <div class="flex items-center gap-2">
          <WButton size="sm" variant="ghost" :loading="testing" @click="runTest">
            <WIcon v-if="!testing" name="bolt" :size="14" /> 测试
          </WButton>
          <input
            v-model="testPrompt"
            type="text"
            aria-label="模型测试语"
            placeholder="hi（可编辑测试语）"
            class="mono h-8 min-w-0 flex-1 rounded-lg border border-line bg-bg/40 px-2 text-micro text-ink placeholder:text-faint focus:border-brand focus:outline-none"
            @keydown.enter="runTest"
          />
          <WButton v-if="options" size="sm" variant="subtle" @click="editDefaults">
            <span :class="{ 'text-brand': options.effort || options.window }">默认参数</span>
          </WButton>
          <WButton v-if="benchmarkBinding && m.catalog_source !== 'fallback' && m.id !== 'workbuddy/auto'" size="sm" variant="subtle" @click="emit('bind-benchmark')">
            <span :class="{ 'text-warn': m.benchmark_state }">{{ m.benchmark_state ? '评测待复核' : '评测绑定' }}</span>
          </WButton>
        </div>
        <div v-if="testResult" class="mt-2 rounded-lg border px-2.5 py-1.5 text-micro leading-relaxed"
          :class="testResult.ok ? 'border-live/30 bg-live/5 text-muted' : 'border-fault/30 bg-fault/5 text-fault'">
          <span class="mono">{{ testResult.latency_ms }}ms</span>
          <template v-if="testResult.ok"> · <span class="text-live">通过</span><template v-if="testResult.finish_reason"> · {{ testResult.finish_reason }}</template> · <span>{{ testResult.content }}</span></template>
          <template v-else> · <span v-if="testSourceLabel(testResult.source)">{{ testSourceLabel(testResult.source) }} · </span><span>{{ testResult.error || '失败' }}</span></template>
        </div>
      </div>
    </template>
    <template #footer>
      <!-- Account rows start at the same shared track, including wrapped labels. -->
      <div v-if="accounts.length" class="flex flex-wrap items-center gap-1.5">
        <span class="text-micro text-faint">{{ provider === 'trae' ? '账号状态' : '可用账号' }}</span>
        <span
          v-for="a in accounts.slice(0, 6)"
          :key="a.uid"
          class="inline-flex max-w-full items-center gap-1 rounded-md bg-elevated px-1.5 py-0.5 text-micro"
          tabindex="0"
          :class="a.enabled === false ? 'text-faint' : a.model_cooldown ? 'text-warn' : a.healthy ? 'text-live' : 'text-faint'"
          :title="accountHint(a)"
          :aria-label="accountHint(a)"
        >
          <span class="h-1.5 w-1.5 rounded-full" :class="a.enabled === false ? 'bg-faint' : a.model_cooldown ? 'bg-warn' : a.healthy ? 'bg-live' : 'bg-faint'" />
          <span class="truncate">{{ a.label || a.uid.slice(0, 6) }}</span>
        </span>
        <span v-if="accounts.length > 6" class="text-micro text-faint">+{{ accounts.length - 6 }}</span>
      </div>
    </template>
  </ModelInfoCard>
  <WModal v-if="defaultsOpen && options" v-model:open="defaultsOpen" title="模型默认参数" size="sm" :dismissible="!saving">
    <div class="space-y-4 text-small">
      <p class="mono break-all">{{ m.id }}</p>
      <label v-if="options.efforts?.length || options.effort" class="block">思考强度
        <WSelect v-model="effort" class="mt-1" :disabled="saving" :options="[{ value: '', label: '跟随模型' }, ...(options.efforts || []).map((v: string) => ({ value: v, label: v }))]" />
      </label>
      <label v-if="options.windows?.length || options.window" class="block">本地上下文窗口
        <WSelect v-model="windowSize" class="mt-1" :disabled="saving" :options="[{ value: '', label: '不额外限制' }, ...(options.windows || []).map((v: number) => ({ value: String(v), label: v.toLocaleString() + ' tokens' }))]" />
        <span class="mt-1 block text-micro text-muted">估算输入超过窗口的 88% 时停止发送，历史保持完整。此设置不会扩大模型实际窗口。</span>
      </label>
      <p class="text-muted">仅在客户端未指定时生效，适用于所有调用此模型的密钥。更高的思考强度可能增加等待时间和消耗。</p>
    </div>
    <template #footer>
      <WButton variant="ghost" :disabled="saving" @click="effort = ''; windowSize = ''">恢复默认</WButton>
      <WButton :loading="saving" @click="saveDefaults">保存</WButton>
    </template>
  </WModal>
</template>
