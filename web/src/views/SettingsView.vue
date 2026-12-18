<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { isAdmin, isLocal, user } from '@/auth'
import { adminSettingsTabs } from '@/router'
import { datetime } from '@/format'
import { api } from '@/api'
import UsersPanel from './settings/UsersPanel.vue'
import AuditPanel from './settings/AuditPanel.vue'
import AssistantPanel from './settings/AssistantPanel.vue'
import WecomPanel from './settings/WecomPanel.vue'
import ApiTokensPanel from './settings/ApiTokensPanel.vue'
import PageHeader from '@/components/PageHeader.vue'

const route = useRoute()
const router = useRouter()
// Users only see the API token and account tabs (PRD U-4).
const defaultTab = computed(() => (isAdmin.value ? 'users' : 'about'))
const allowed = (tab: unknown): tab is string => typeof tab === 'string' && (isAdmin.value || !adminSettingsTabs.includes(tab))
const tab = ref(allowed(route.query.tab) ? route.query.tab : defaultTab.value)
watch(tab, (t) => router.replace({ query: { tab: t } }))
watch(isAdmin, () => {
  if (!allowed(tab.value)) tab.value = defaultTab.value
})

// API tokens are only offered when the MCP endpoint is enabled.
const mcp = ref(false)
onMounted(async () => {
  try {
    mcp.value = (await api.get<{ mcp: boolean }>('/info')).mcp
  } catch {
    // keep the tab hidden
  }
  if (!mcp.value && tab.value === 'tokens') tab.value = defaultTab.value
})

const version = ref('')
onMounted(async () => {
  try {
    const r = await fetch('/healthz')
    version.value = (await r.json()).version
  } catch {
    version.value = '-'
  }
})
</script>

<template>
  <div class="bk-page">
    <PageHeader
      :title="$t('nav.settings')"
      :eyebrow="$t('settings.eyebrow')"
      :description="isAdmin ? $t('settings.description') : $t('settings.descriptionUser')"
    />
    <el-tabs v-model="tab">
      <template v-if="isAdmin">
        <el-tab-pane :label="$t('settings.users')" name="users" lazy><UsersPanel /></el-tab-pane>
        <el-tab-pane :label="$t('settings.audit')" name="audit" lazy><AuditPanel /></el-tab-pane>
        <el-tab-pane :label="$t('settings.assistant')" name="assistant" lazy><AssistantPanel /></el-tab-pane>
        <el-tab-pane :label="$t('settings.wecom')" name="wecom" lazy><WecomPanel /></el-tab-pane>
      </template>
      <el-tab-pane v-if="mcp" :label="$t('settings.apiTokens')" name="tokens" lazy><ApiTokensPanel /></el-tab-pane>
      <el-tab-pane :label="$t('settings.about')" name="about" lazy>
        <el-descriptions :column="1" border class="about">
          <el-descriptions-item :label="$t('users.me')">{{ user?.username }}</el-descriptions-item>
          <el-descriptions-item v-if="user?.display_name" :label="$t('users.displayName')">{{ user.display_name }}</el-descriptions-item>
          <el-descriptions-item :label="$t('users.role')">{{ isAdmin ? $t('users.roles.admin') : $t('users.roles.user') }}</el-descriptions-item>
          <el-descriptions-item :label="$t('users.source')">{{ isLocal ? $t('users.sources.local') : $t('users.sources.ldap') }}</el-descriptions-item>
          <el-descriptions-item :label="$t('users.lastLogin')">{{ datetime(user?.last_login_at) }}</el-descriptions-item>
          <el-descriptions-item :label="$t('login.password')">
            <router-link v-if="isLocal" :to="{ name: 'password' }">{{ $t('password.title') }}</router-link>
            <span v-else class="muted">{{ $t('users.ldapPassword') }}</span>
          </el-descriptions-item>
          <el-descriptions-item :label="$t('settings.version')">{{ version }}</el-descriptions-item>
        </el-descriptions>
      </el-tab-pane>
    </el-tabs>
  </div>
</template>

<style scoped>
.about {
  max-width: 640px;
}
.about :deep(.el-descriptions__label) {
  width: 220px;
}
</style>
