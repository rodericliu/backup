<script setup lang="ts">
import { onMounted, reactive, ref } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Plus } from '@element-plus/icons-vue'
import { api, errorMessage } from '@/api'
import { isAdmin } from '@/auth'
import { ago, datetime } from '@/format'
import type { APIToken } from '@/types'
import { t } from '@/i18n'
import McpClientConfig from '@/components/McpClientConfig.vue'

// Personal API tokens of MCP clients. Users manage their own tokens,
// administrators see and revoke everyone's.
const tokens = ref<APIToken[]>([])
const loading = ref(false)

async function load() {
  loading.value = true
  try {
    tokens.value = await api.get<APIToken[]>('/api-tokens')
  } catch (e) {
    ElMessage.error(errorMessage(e))
  } finally {
    loading.value = false
  }
}
onMounted(load)

const expired = (tok: APIToken) => new Date(tok.expires_at).getTime() <= Date.now()

const dialog = ref(false)
const form = reactive({ note: '', expires_in_days: 90 })
const created = ref<APIToken | null>(null)
const creating = ref(false)
function openCreate() {
  created.value = null
  form.note = ''
  form.expires_in_days = 90
  dialog.value = true
}
async function create() {
  if (!form.note.trim()) {
    ElMessage.warning(t('apiTokens.noteRequired'))
    return
  }
  creating.value = true
  try {
    created.value = await api.post<APIToken>('/api-tokens', form)
    load()
  } catch (e) {
    ElMessage.error(errorMessage(e))
  } finally {
    creating.value = false
  }
}
function closeDialog() {
  // The token is shown only once.
  created.value = null
}

async function revoke(tok: APIToken) {
  try {
    await ElMessageBox.confirm(t('apiTokens.revokeConfirm', { note: tok.note }), t('apiTokens.revokeTitle'), {
      type: 'warning',
      confirmButtonText: t('apiTokens.revoke'),
    })
  } catch {
    return
  }
  try {
    await api.del(`/api-tokens/${tok.id}`)
    ElMessage.success(t('apiTokens.revoked'))
    load()
  } catch (e) {
    ElMessage.error(errorMessage(e))
  }
}

async function copy(text: string) {
  try {
    await navigator.clipboard.writeText(text)
    ElMessage.success(t('common.copied'))
  } catch {
    ElMessage.warning(t('common.copyFailed'))
  }
}
</script>

<template>
  <div class="bk-panel">
    <div class="toolbar">
      <el-button type="primary" :icon="Plus" @click="openCreate">{{ $t('apiTokens.add') }}</el-button>
      <span class="muted">{{ isAdmin ? $t('apiTokens.hintAdmin') : $t('apiTokens.hint') }}</span>
    </div>
    <el-table v-loading="loading" :data="tokens" :empty-text="$t('apiTokens.empty')">
      <el-table-column v-if="isAdmin" :label="$t('apiTokens.user')" min-width="120">
        <template #default="{ row }"><b>{{ row.username }}</b></template>
      </el-table-column>
      <el-table-column prop="note" :label="$t('apiTokens.note')" min-width="180" show-overflow-tooltip />
      <el-table-column :label="$t('hosts.createdAt')" min-width="160"><template #default="{ row }">{{ datetime(row.created_at) }}</template></el-table-column>
      <el-table-column :label="$t('apiTokens.expiresAt')" min-width="200">
        <template #default="{ row }">
          {{ datetime(row.expires_at) }}
          <el-tag v-if="expired(row)" type="info" size="small" class="ml">{{ $t('apiTokens.expired') }}</el-tag>
        </template>
      </el-table-column>
      <el-table-column :label="$t('apiTokens.lastUsed')" min-width="140">
        <template #default="{ row }">
          <el-tooltip :content="datetime(row.last_used_at)" :disabled="!row.last_used_at">
            <span>{{ row.last_used_at ? ago(row.last_used_at) : $t('apiTokens.never') }}</span>
          </el-tooltip>
        </template>
      </el-table-column>
      <el-table-column :label="$t('projects.actions')" width="100">
        <template #default="{ row }">
          <el-button link type="danger" @click="revoke(row)">{{ $t('apiTokens.revoke') }}</el-button>
        </template>
      </el-table-column>
    </el-table>

    <div class="bk-panel__body clients">
      <h4 class="section-label">{{ $t('apiTokens.clients') }}</h4>
      <p class="muted">{{ $t('apiTokens.clientsHint') }}</p>
      <McpClientConfig />
    </div>

    <el-dialog v-model="dialog" :title="$t('apiTokens.add')" width="640px" @closed="closeDialog">
      <template v-if="!created">
        <el-form :label-width="$t('hosts.tokenLabelWidth')" @submit.prevent="create">
          <el-form-item :label="$t('apiTokens.note')" required>
            <el-input v-model="form.note" :placeholder="$t('apiTokens.notePlaceholder')" maxlength="200" />
          </el-form-item>
          <el-form-item :label="$t('apiTokens.expiresIn')">
            <el-radio-group v-model="form.expires_in_days">
              <el-radio-button :value="30">{{ $t('hosts.days', { n: 30 }) }}</el-radio-button>
              <el-radio-button :value="90">{{ $t('hosts.days', { n: 90 }) }}</el-radio-button>
              <el-radio-button :value="365">{{ $t('apiTokens.oneYear') }}</el-radio-button>
            </el-radio-group>
          </el-form-item>
        </el-form>
      </template>
      <template v-else>
        <el-alert :title="$t('apiTokens.once')" type="warning" show-icon :closable="false" />
        <div class="token">
          <code class="mono">{{ created.token }}</code>
          <el-button size="small" @click="copy(created.token!)">{{ $t('common.copy') }}</el-button>
        </div>
        <p>{{ $t('apiTokens.expiresOn', { time: datetime(created.expires_at) }) }}</p>
        <McpClientConfig :token="created.token" />
      </template>
      <template #footer>
        <el-button v-if="!created" @click="dialog = false">{{ $t('common.cancel') }}</el-button>
        <el-button v-if="!created" type="primary" :loading="creating" @click="create">{{ $t('hosts.generate') }}</el-button>
        <el-button v-else type="primary" @click="dialog = false">{{ $t('common.done') }}</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<style scoped>
.ml {
  margin-left: 6px;
}
.clients {
  border-top: 1px solid var(--bk-border);
}
.clients h4 {
  margin: 0 0 4px;
}
.token {
  display: flex;
  align-items: center;
  gap: 8px;
  margin: 16px 0;
  padding: 10px;
  background: var(--bk-subtle);
  border: 1px solid var(--bk-border);
  border-radius: 8px;
  word-break: break-all;
}
</style>
