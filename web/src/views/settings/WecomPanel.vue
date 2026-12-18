<script setup lang="ts">
import { onMounted, reactive, ref } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { api, errorMessage } from '@/api'
import { datetime } from '@/format'
import type { WecomResult, WecomSettings } from '@/types'
import { t } from '@/i18n'

// WeCom group robot for the daily report and alerts (PRD W-1 ~ W-5). The
// webhook URL contains the robot key; it is stored encrypted and never sent
// back to the browser.
const settings = ref<WecomSettings | null>(null)
const loading = ref(false)
const saving = ref(false)
const testing = ref(false)
const reporting = ref(false)
const result = ref<{ title: string; ok: boolean; error?: string } | null>(null)
const form = reactive({ webhook: '', web_url: '', report: true, report_time: '09:00', alerts: true })

function fill(s: WecomSettings) {
  settings.value = s
  Object.assign(form, {
    webhook: '',
    web_url: s.web_url || (s.configured ? '' : window.location.origin),
    report: s.report,
    report_time: s.report_time,
    alerts: s.alerts,
  })
}

async function load() {
  loading.value = true
  try {
    fill(await api.get<WecomSettings>('/settings/wecom'))
  } catch (e) {
    ElMessage.error(errorMessage(e))
  } finally {
    loading.value = false
  }
}
onMounted(load)

const canSave = () => !!form.webhook.trim() || (!!settings.value?.configured && !settings.value.error)

async function save() {
  if (!canSave()) return
  saving.value = true
  try {
    fill(await api.put<WecomSettings>('/settings/wecom', { ...form, webhook: form.webhook.trim() }))
    result.value = null
    ElMessage.success(t('wecom.saved'))
  } catch (e) {
    ElMessage.error(errorMessage(e))
  } finally {
    saving.value = false
  }
}

// test sends a test message to the entered webhook, or the saved one.
async function test() {
  testing.value = true
  result.value = null
  try {
    const r = await api.post<WecomResult>('/settings/wecom/test', { webhook: form.webhook.trim() || undefined, web_url: form.web_url.trim() })
    result.value = { title: r.ok ? t('wecom.testOk') : t('wecom.testFailed'), ok: r.ok, error: r.error }
  } catch (e) {
    ElMessage.error(errorMessage(e))
  } finally {
    testing.value = false
  }
}

async function sendReport() {
  reporting.value = true
  result.value = null
  try {
    const r = await api.post<WecomResult>('/settings/wecom/report')
    result.value = { title: r.ok ? t('wecom.reportOk') : t('wecom.reportFailed'), ok: r.ok, error: r.error }
  } catch (e) {
    ElMessage.error(errorMessage(e))
  } finally {
    reporting.value = false
  }
}

async function remove() {
  await ElMessageBox.confirm(t('wecom.removeConfirm'), t('wecom.removeTitle'), { type: 'warning', confirmButtonText: t('common.delete') })
  try {
    fill(await api.del<WecomSettings>('/settings/wecom'))
    result.value = null
    ElMessage.success(t('wecom.removed'))
  } catch (e) {
    ElMessage.error(errorMessage(e))
  }
}
</script>

<template>
  <div v-loading="loading" class="bk-panel">
    <div v-if="settings" class="bk-panel__body">
      <el-alert v-if="settings.error" type="error" :closable="false" show-icon :title="$t('wecom.decryptError')" class="alert" />
      <el-alert
        v-if="settings.last_error"
        type="warning"
        :closable="false"
        show-icon
        :title="$t('wecom.lastError', { time: datetime(settings.last_error_at) })"
        :description="settings.last_error"
        class="alert"
      />

      <el-descriptions :column="1" border class="info">
        <el-descriptions-item :label="$t('job.status')">
          <el-tag :type="settings.configured ? 'success' : 'info'" size="small">
            {{ settings.configured ? $t('wecom.configured') : $t('wecom.notConfigured') }}
          </el-tag>
        </el-descriptions-item>
        <template v-if="settings.configured">
          <el-descriptions-item :label="$t('wecom.current')"><code>{{ settings.hint }}</code></el-descriptions-item>
          <el-descriptions-item :label="$t('aiKey.updated')">{{ datetime(settings.updated_at) }} · {{ settings.updated_by }}</el-descriptions-item>
          <el-descriptions-item :label="$t('wecom.nextReport')">
            {{ settings.report ? datetime(settings.next_report) : $t('wecom.off') }}
          </el-descriptions-item>
          <el-descriptions-item :label="$t('wecom.lastReport')">{{ settings.last_report_at ? datetime(settings.last_report_at) : '-' }}</el-descriptions-item>
          <el-descriptions-item :label="$t('wecom.lastAlert')">{{ settings.last_alert_at ? datetime(settings.last_alert_at) : '-' }}</el-descriptions-item>
        </template>
      </el-descriptions>

      <el-form label-width="140px" class="form" @submit.prevent>
        <el-form-item :label="$t('wecom.webhook')" :required="!settings.configured">
          <el-input
            v-model="form.webhook"
            type="password"
            show-password
            autocomplete="off"
            placeholder="https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=..."
          />
          <div v-if="settings?.configured" class="muted field-hint">{{ $t('wecom.webhookKeep') }}</div>
        </el-form-item>
        <el-form-item :label="$t('wecom.webUrl')">
          <el-input v-model="form.web_url" placeholder="https://backup.example.com" />
          <div class="muted field-hint">{{ $t('wecom.webUrlHint') }}</div>
        </el-form-item>
        <el-form-item :label="$t('wecom.report')">
          <el-switch v-model="form.report" />
          <el-time-picker
            v-model="form.report_time"
            :disabled="!form.report"
            format="HH:mm"
            value-format="HH:mm"
            :clearable="false"
            class="time"
          />
          <span class="muted zone">{{ settings?.timezone }}</span>
          <div class="muted field-hint">{{ $t('wecom.reportHint') }}</div>
        </el-form-item>
        <el-form-item :label="$t('wecom.alerts')">
          <el-switch v-model="form.alerts" />
          <div class="muted field-hint">{{ $t('wecom.alertsHint') }}</div>
        </el-form-item>
        <el-form-item>
          <el-button type="primary" :loading="saving" :disabled="!canSave()" @click="save">{{ $t('common.save') }}</el-button>
          <el-button :loading="testing" :disabled="!form.webhook.trim() && !settings?.configured" @click="test">{{ $t('wecom.test') }}</el-button>
          <el-button v-if="settings?.configured" :loading="reporting" @click="sendReport">{{ $t('wecom.sendReport') }}</el-button>
          <el-button v-if="settings?.configured" type="danger" plain @click="remove">{{ $t('wecom.remove') }}</el-button>
        </el-form-item>
      </el-form>
      <el-alert v-if="result" :type="result.ok ? 'success' : 'error'" :closable="false" show-icon :title="result.title" :description="result.error" class="alert result" />
      <p class="muted hint">{{ $t('wecom.hint') }}</p>
    </div>
  </div>
</template>

<style scoped>
.alert {
  margin-bottom: 14px;
}
.info {
  max-width: 640px;
  margin-bottom: 20px;
}
.info :deep(.el-descriptions__label) {
  width: 160px;
}
.form {
  max-width: 720px;
}
.field-hint {
  width: 100%;
  font-size: 12px;
  line-height: 1.6;
  margin-top: 4px;
}
.time {
  width: 110px;
  margin-left: 12px;
}
.zone {
  margin-left: 8px;
  font-size: 12px;
}
.result {
  margin-top: 4px;
  max-width: 640px;
}
.hint {
  margin-top: 14px;
  max-width: 640px;
  font-size: 12px;
}
</style>
