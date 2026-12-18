import { computed, ref } from 'vue'
import { api, ApiError } from './api'
import type { User } from './types'

// user is the signed-in user, or null.
export const user = ref<User | null>(null)

// isAdmin reports whether the signed-in user may manage the platform; other
// users only read (PRD U-4). The server enforces it on every request.
export const isAdmin = computed(() => user.value?.role === 'admin')

// isLocal reports whether the signed-in user has a password here; directory
// users change it in Windows AD.
export const isLocal = computed(() => user.value?.source === 'local')

let loaded = false

// loadUser fetches the current user once; it returns null when signed out.
export async function loadUser(force = false): Promise<User | null> {
  if (loaded && !force) return user.value
  try {
    user.value = await api.get<User>('/auth/me')
  } catch (e) {
    if (!(e instanceof ApiError) || e.status !== 401) throw e
    user.value = null
  }
  loaded = true
  return user.value
}

export async function login(username: string, password: string) {
  user.value = await api.post<User>('/auth/login', { username, password })
  loaded = true
}

export async function logout() {
  try {
    await api.post('/auth/logout')
  } finally {
    user.value = null
  }
}

export function signedOut() {
  user.value = null
}
