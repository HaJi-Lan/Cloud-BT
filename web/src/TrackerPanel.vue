<script setup lang="ts">
import { ref } from 'vue'
import { api, errorMessage } from './api'
import type { Subscription, TrackerSettings } from './api'
import { pollWhenVisible } from './display'

const servers = ref('')
const subscriptionURL = ref('')
const subscriptions = ref<Subscription[]>([])
const ready = ref(false)
const busy = ref(false)
const trackerNotice = ref({ text: '', error: false })
const subscriptionNotice = ref({ text: '', error: false })
const expanded = new Map<string, boolean>()
const dateFormat = new Intl.DateTimeFormat('zh-CN', { dateStyle: 'medium', timeStyle: 'short' })
let revision = 0

function feedStatus(feed: Subscription) {
  const status: string[] = []
  if (feed.lastSuccess) status.push('上次成功 ' + dateFormat.format(new Date(feed.lastSuccess)))
  if (feed.error && feed.lastAttempt) status.push('上次尝试 ' + dateFormat.format(new Date(feed.lastAttempt)))
  return status.join(' · ') || '等待更新'
}

function updateSubscriptions(settings: TrackerSettings) {
  subscriptions.value = settings.subscriptions || []
  const ids = new Set(subscriptions.value.map(feed => feed.id))
  for (const id of expanded.keys()) {
    if (!ids.has(id)) expanded.delete(id)
  }
}

async function readSettings() {
  if (busy.value) return
  const requestRevision = revision
  try {
    const settings = await api<TrackerSettings>('/api/trackers')
    if (requestRevision !== revision) return
    if (!ready.value) {
      servers.value = settings.trackers
      ready.value = true
      trackerNotice.value = { text: '', error: false }
    }
    updateSubscriptions(settings)
  } catch (error) {
    if (!ready.value) trackerNotice.value = { text: errorMessage(error), error: true }
  }
}

async function changeSettings(path: string, body: string, onSuccess: (settings: TrackerSettings) => string) {
  if (busy.value || !ready.value) return
  const notice = path === '/api/trackers' ? trackerNotice : subscriptionNotice
  busy.value = true
  revision++
  notice.value = { text: path.endsWith('/refresh') ? '正在更新订阅…' : '', error: false }
  try {
    const settings = await api<TrackerSettings>(path, body, 40000)
    updateSubscriptions(settings)
    notice.value = {
      text: [onSuccess(settings), settings.applyError].filter(Boolean).join('。'),
      error: Boolean(settings.applyError),
    }
  } catch (error) {
    notice.value = { text: errorMessage(error), error: true }
  } finally {
    busy.value = false
  }
}

function saveServers() {
  return changeSettings('/api/trackers', servers.value, settings => {
    servers.value = settings.trackers
    return '已保存服务器列表'
  })
}

function addSubscription() {
  return changeSettings('/api/trackers/subscriptions', subscriptionURL.value.trim(), () => {
    subscriptionURL.value = ''
    return '已添加订阅'
  })
}

function removeSubscription(feed: Subscription) {
  return changeSettings('/api/trackers/subscriptions/' + encodeURIComponent(feed.id) + '/remove', '', () => '已移除订阅')
}

function refreshSubscriptions() {
  return changeSettings('/api/trackers/refresh', '', () => {
    const failed = subscriptions.value.filter(feed => feed.error).length
    return failed ? '已更新 ' + (subscriptions.value.length - failed) + ' 个，失败 ' + failed + ' 个' : '订阅已更新'
  })
}

function rememberExpanded(feed: Subscription, event: Event) {
  expanded.set(feed.id, (event.currentTarget as HTMLDetailsElement).open)
}

pollWhenVisible(readSettings, () => 10000)
</script>

<template>
  <div id="tracker-settings">
    <section class="panel" aria-labelledby="tracker-servers-title">
      <h2 id="tracker-servers-title">Tracker 服务器列表</h2>
      <form id="tracker-form" @submit.prevent="saveServers">
        <label for="tracker-list">手动添加服务器，每行一个 HTTP、HTTPS、UDP、WS 或 WSS 地址，空行分组。</label>
        <textarea id="tracker-list" v-model="servers" rows="5" spellcheck="false" :disabled="!ready || busy"></textarea>
        <button id="save-trackers" type="submit" :disabled="!ready || busy">保存服务器列表</button>
        <p v-if="trackerNotice.text" role="status" :class="{ error: trackerNotice.error }">{{ trackerNotice.text }}</p>
      </form>
    </section>
    <section class="panel" aria-labelledby="tracker-subscriptions-title">
      <header class="section-head">
        <h2 id="tracker-subscriptions-title">订阅列表</h2>
        <button type="button" class="secondary" :disabled="!ready || busy || !subscriptions.length"
          @click="refreshSubscriptions">立即更新</button>
      </header>
      <p class="tracker-help">订阅每天自动更新。Transmission 当前可在公开任务中使用 HTTP、HTTPS 和 UDP Tracker。</p>
      <form id="subscription-form" @submit.prevent="addSubscription">
        <input id="subscription-url" v-model="subscriptionURL" type="url" aria-label="订阅地址"
          placeholder="公开的 HTTP 或 HTTPS 纯文本订阅地址" maxlength="4096" required autocomplete="off" spellcheck="false"
          :disabled="!ready || busy">
        <button type="submit" :disabled="!ready || busy">添加订阅</button>
      </form>
      <p v-if="subscriptionNotice.text" id="subscription-notice" role="status"
        :class="{ error: subscriptionNotice.error }">{{ subscriptionNotice.text }}</p>
      <p v-if="ready && !subscriptions.length" id="subscription-empty">暂无订阅。</p>
      <ul class="list">
        <li v-for="feed in subscriptions" :key="feed.id" class="subscription">
          <div class="section-head">
            <h3>{{ feed.url }}</h3>
            <button type="button" class="secondary" :disabled="busy" :aria-label="'移除订阅 ' + feed.url"
              @click="removeSubscription(feed)">移除</button>
          </div>
          <p class="detail">{{ feedStatus(feed) }}</p>
          <p v-if="feed.error" class="error">更新失败 · {{ feed.error }}</p>
          <details v-if="feed.addresses?.length" :open="expanded.get(feed.id) ?? true" @toggle="rememberExpanded(feed, $event)">
            <summary>查看已获取的 {{ feed.addresses.length }} 个地址</summary>
            <ul class="subscription-addresses">
              <li v-for="address in feed.addresses" :key="address">{{ address }}</li>
            </ul>
          </details>
        </li>
      </ul>
    </section>
  </div>
</template>
