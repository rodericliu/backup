import { computed, watch } from 'vue'
import { createRouter, createWebHistory, type RouteLocationNormalized, type RouteLocationRaw } from 'vue-router'
import { loadUser, signedOut, user } from './auth'
import { setForbiddenHandler, setUnauthorizedHandler } from './api'
import type { User } from './types'
import { t } from './i18n'
import { loadZone } from './timezone'

// adminSettingsTabs are the settings tabs only administrators see.
export const adminSettingsTabs = ['users', 'audit', 'assistant', 'wecom']

// denied returns where to send a user who may not open route, or null.
// meta.admin marks administrator pages and meta.adminTabs administrator
// tabs (?tab=) of a page (PRD U-4); meta.localOnly pages need a local
// password.
function denied(route: RouteLocationNormalized, u: User): RouteLocationRaw | null {
  if (u.role !== 'admin') {
    if (route.meta.admin) return { name: 'dashboard' }
    const tabs = route.meta.adminTabs as string[] | undefined
    if (tabs?.includes(route.query.tab as string)) return { name: route.name!, query: { ...route.query, tab: undefined } }
  }
  if (route.meta.localOnly && u.source !== 'local') return { name: 'dashboard' }
  return null
}

const router = createRouter({
  history: createWebHistory(),
  routes: [
    { path: '/login', name: 'login', component: () => import('./views/LoginView.vue'), meta: { public: true } },
    {
      path: '/',
      component: () => import('./layouts/MainLayout.vue'),
      children: [
        { path: '', name: 'dashboard', component: () => import('./views/DashboardView.vue'), meta: { title: 'nav.dashboard' } },
        { path: 'hosts', name: 'hosts', component: () => import('./views/HostsView.vue'), meta: { title: 'nav.hosts' } },
        { path: 'projects', name: 'projects', component: () => import('./views/ProjectsView.vue'), meta: { title: 'nav.projects' } },
        { path: 'schedule', name: 'schedule', component: () => import('./views/ScheduleView.vue'), meta: { title: 'nav.schedule' } },
        { path: 'jobs', name: 'jobs', component: () => import('./views/JobsView.vue'), meta: { title: 'nav.jobs' } },
        {
          path: 'manual/xtrabackup24',
          name: 'manual-xtrabackup24',
          component: () => import('./views/manual/Xtrabackup24View.vue'),
          meta: { title: 'nav.manualXtrabackup' },
        },
        {
          path: 'settings',
          name: 'settings',
          component: () => import('./views/SettingsView.vue'),
          meta: { title: 'nav.settings', adminTabs: adminSettingsTabs },
        },
        {
          path: 'password',
          name: 'password',
          component: () => import('./views/PasswordView.vue'),
          meta: { title: 'password.title', allowMustChange: true, localOnly: true },
        },
      ],
    },
    { path: '/:pathMatch(.*)*', redirect: '/' },
  ],
})

router.beforeEach(async (to) => {
  if (to.meta.public) return true
  const u = await loadUser()
  if (!u) return { name: 'login', query: { redirect: to.fullPath } }
  // The initial password must be changed first (PRD U-2).
  if (u.must_change_password && !to.meta.allowMustChange) return { name: 'password' }
  const redirect = denied(to, u)
  if (redirect) return redirect
  if (!u.must_change_password) await loadZone()
  return true
})

// meta.title is a message key; the document title follows the language.
const currentTitle = computed(() => {
  const key = router.currentRoute.value.meta.title as string | undefined
  return key ? `${t(key)} - ${t('app.name')}` : t('app.name')
})
watch(currentTitle, (title) => (document.title = title), { immediate: true })

setUnauthorizedHandler(() => {
  if (!user.value) return
  signedOut()
  const current = router.currentRoute.value
  if (!current.meta.public) router.replace({ name: 'login', query: { redirect: current.fullPath } })
})

// A 403 FORBIDDEN means the role changed: reload the user, which hides the
// administrator controls, and leave a page the user may no longer open.
setForbiddenHandler(async () => {
  const u = await loadUser(true).catch(() => null)
  if (!u) return
  const redirect = denied(router.currentRoute.value, u)
  if (redirect) router.replace(redirect)
})

export default router
