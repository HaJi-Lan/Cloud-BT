<script setup lang="ts">
import { computed, ref } from 'vue'
import { api, errorMessage } from './api'
import type { SiteVideo } from './api'
import { percent, pollWhenVisible, size } from './display'
import VideoPlayer from './VideoPlayer.vue'

const source = ref('')
const jobs = ref<SiteVideo[]>([])
const ready = ref(false)
const busy = ref(false)
const player = ref<InstanceType<typeof VideoPlayer>>()
const previewing = ref('')
const loadError = ref('')
const actionError = ref('')
const running = computed(() => jobs.value.some(job => job.state === 'running'))
const statuses = { running: '处理中', paused: '已暂停', done: '已完成', failed: '失败' }
let revision = 0

function videoURL(job: SiteVideo, action: string) {
  return '/api/videos/' + encodeURIComponent(job.id) + '/' + action
}

async function refresh() {
  if (busy.value) return
  const requestRevision = revision
  try {
    const result = await api<SiteVideo[]>('/api/videos')
    if (requestRevision !== revision) return
    jobs.value = result
    ready.value = true
    loadError.value = ''
  } catch (error) {
    if (requestRevision === revision) loadError.value = errorMessage(error)
  }
}

async function submit() {
  if (busy.value || running.value) return
  busy.value = true
  revision++
  actionError.value = ''
  try {
    const job = await api<SiteVideo>('/api/videos', source.value.trim())
    jobs.value.unshift(job)
    source.value = ''
  } catch (error) {
    actionError.value = errorMessage(error)
  } finally {
    busy.value = false
    void refresh()
  }
}

function play(job: SiteVideo) {
  previewing.value = job.id
  player.value?.open(job, videoURL(job, 'preview'))
}

async function control(job: SiteVideo, action: 'pause' | 'resume' | 'cancel' | 'remove') {
  if (busy.value) return
  if (action === 'cancel' && !window.confirm('取消此任务并清理已下载的视频片段？')) return
  if (action === 'remove') {
    if (!window.confirm('删除此任务及服务器上的视频文件？')) return
    if (previewing.value === job.id) player.value?.close()
  }
  busy.value = true
  revision++
  actionError.value = ''
  try {
    if (action === 'pause' || action === 'resume') {
      const updated = await api<SiteVideo>(videoURL(job, action), '')
      jobs.value = jobs.value.map(item => item.id === updated.id ? updated : item)
    } else {
      await api<void>(videoURL(job, action), '')
      jobs.value = jobs.value.filter(item => item.id !== job.id)
    }
  } catch (error) {
    actionError.value = errorMessage(error)
  } finally {
    busy.value = false
    void refresh()
  }
}

pollWhenVisible(refresh, () => running.value ? 1500 : 5000)
</script>

<template>
  <section class="panel composer" aria-labelledby="site-video-title">
    <h2 id="site-video-title">视频解析</h2>
    <p id="video-source-help" class="detail">支持公开的视频直链，以及页面中直接提供视频文件的播放页。</p>
    <form class="download-controls" @submit.prevent="submit">
      <input id="video-source" v-model="source" type="url" aria-label="视频网址"
        aria-describedby="video-source-help" placeholder="粘贴视频网址" maxlength="4096"
        required autocomplete="off" :disabled="busy">
      <button type="submit" :disabled="busy || running || !ready">
        {{ running ? '正在处理当前任务' : '解析并下载' }}
      </button>
    </form>
    <p v-if="actionError" id="notice" class="error" role="alert">{{ actionError }}</p>
  </section>
  <section class="panel" aria-labelledby="site-video-list-title">
    <h2 id="site-video-list-title">视频下载 <span class="task-count">{{ jobs.length }} 项</span></h2>
    <p v-if="loadError" class="site-video-feedback error" role="alert">{{ loadError }}</p>
    <p v-else-if="ready && !jobs.length" id="empty">暂无视频任务。</p>
    <p v-else-if="!ready" class="site-video-feedback detail" role="status">正在读取视频任务…</p>
    <ul class="list">
      <li v-for="job in jobs" :key="job.id" class="task">
        <div class="task-body">
          <div class="task-heading">
            <h3>{{ job.name || job.source }}</h3>
            <span class="task-state" :class="{
              'state-active': job.state === 'running', 'state-seeding': job.state === 'done',
              'state-error': job.state === 'failed',
            }">{{ statuses[job.state] }}</span>
          </div>
          <div v-if="(job.state === 'running' || job.state === 'paused') && job.total" class="task-progress">
            <progress :max="job.total" :value="job.bytes" aria-label="视频下载进度"></progress>
            <span>{{ percent(job.bytes / job.total) }}</span>
          </div>
          <p class="task-metrics detail site-video-meta">
            <span v-if="job.name">{{ job.source }}</span>
            <span v-if="job.width && job.height">{{ job.width }} × {{ job.height }}</span>
            <span v-else-if="job.quality">标称 {{ job.quality }}p</span>
            <span v-if="job.bytes">{{ size(job.bytes) }}{{ (job.state === 'running' || job.state === 'paused') && job.total ? ' / ' + size(job.total) : '' }}</span>
            <span v-else-if="job.state === 'running'">正在读取视频来源…</span>
          </p>
          <p v-if="job.error" class="error">{{ job.error }}</p>
        </div>
        <div class="task-actions">
          <template v-if="job.state === 'running' || job.state === 'paused'">
            <button v-if="job.state === 'running'" type="button" class="secondary" :disabled="busy"
              @click="control(job, 'pause')">暂停</button>
            <button v-else type="button" class="secondary" :disabled="busy || running"
              @click="control(job, 'resume')">继续</button>
            <button type="button" class="danger" :disabled="busy" @click="control(job, 'cancel')">取消</button>
          </template>
          <template v-if="job.state === 'done'">
            <button type="button" class="secondary" @click="play(job)">预览</button>
            <a :href="videoURL(job, 'download')" download>下载到本地</a>
          </template>
          <button v-if="job.state === 'done' || job.state === 'failed'" type="button" class="danger"
            :disabled="busy" @click="control(job, 'remove')">删除</button>
        </div>
      </li>
    </ul>
  </section>
  <VideoPlayer ref="player" />
</template>
