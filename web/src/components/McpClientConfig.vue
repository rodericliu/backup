<script setup lang="ts">
import { computed, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { t } from '@/i18n'

// Configuration of MCP clients that query the platform with a personal API
// token.
const props = defineProps<{ token?: string }>()

const tab = ref('claude')
const url = `${location.origin}/mcp`
const auth = computed(() => `Bearer ${props.token || 'bk_xxxxxxxx'}`)
const json = (v: unknown) => JSON.stringify(v, null, 2)

const clients = computed(() => [
  {
    name: 'claude',
    label: 'Claude Code',
    hint: t('apiTokens.claudeHint'),
    code: `claude mcp add --transport http backup ${url} \\\n  --header "Authorization: ${auth.value}"`,
  },
  {
    name: 'cursor',
    label: 'Cursor',
    hint: t('apiTokens.cursorHint'),
    code: json({ mcpServers: { backup: { url, headers: { Authorization: auth.value } } } }),
  },
  {
    name: 'opencode',
    label: 'opencode',
    hint: t('apiTokens.opencodeHint'),
    code: json({
      $schema: 'https://opencode.ai/config.json',
      mcp: { backup: { type: 'remote', url, headers: { Authorization: auth.value } } },
    }),
  },
])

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
  <el-tabs v-model="tab">
    <el-tab-pane v-for="c in clients" :key="c.name" :label="c.label" :name="c.name">
      <div class="head">
        <span class="muted">{{ c.hint }}</span>
        <el-button size="small" link type="primary" @click="copy(c.code)">{{ $t('common.copy') }}</el-button>
      </div>
      <pre class="code">{{ c.code }}</pre>
    </el-tab-pane>
  </el-tabs>
</template>

<style scoped>
.head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 8px;
}
</style>
