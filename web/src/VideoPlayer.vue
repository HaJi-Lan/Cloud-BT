<script setup lang="ts">
import { onUnmounted, ref } from 'vue'
import type { VideoFile } from './api'

type PlaybackMode = 'direct' | 'compatible' | 'reencode'

const dialog = ref<HTMLDialogElement>()
const video = ref<HTMLVideoElement>()
const name = ref('')
const status = ref('')
const failed = ref(false)
let request: AbortController | undefined
let currentURL = ''
let mode: PlaybackMode

function stop() {
  request?.abort()
  request = undefined
  const element = video.value
  if (element?.hasAttribute('src')) {
    element.pause()
    element.removeAttribute('src')
    element.load()
  }
}

function showError(message: string) {
  status.value = message
  failed.value = true
}

async function play(url: string, nextMode: PlaybackMode) {
  stop()
  const current = new AbortController()
  request = current
  mode = nextMode
  failed.value = false
  status.value = mode === 'direct' ? '正在加载视频…' : '正在准备视频…'
  const source = new URL(url, location.href)
  if (mode !== 'direct') {
    source.searchParams.set('transcode', '1')
    if (mode === 'reencode') source.searchParams.set('reencode', '1')
    try {
      const signal = AbortSignal.any([current.signal, AbortSignal.timeout(15000)])
      const response = await fetch(source, { method: 'HEAD', signal })
      if (current.signal.aborted) return
      if (!response.ok) {
        const messages: Record<number, string> = {
          429: '当前转码任务已满，请稍后重试。',
          503: '服务器需要安装 FFmpeg 才能预览此视频。',
        }
        showError(messages[response.status] || '视频文件暂时无法预览。')
        return
      }
    } catch {
      if (!current.signal.aborted) showError('无法连接到视频预览服务。')
      return
    }
  }
  if (!video.value) return
  video.value.src = source.href
  void video.value.play().catch(() => {})
}

function onPlaybackError() {
  if (!request || !video.value?.hasAttribute('src')) return
  if (mode === 'reencode') {
    showError('转码播放失败。请稍后重试，或下载原文件播放。')
    return
  }
  void play(currentURL, mode === 'direct' ? 'compatible' : 'reencode')
}

function open(file: VideoFile, url: string) {
  name.value = file.name
  currentURL = url
  dialog.value?.showModal()
  void play(url, file.directPreview ? 'direct' : 'compatible')
}

function close() {
  stop()
  dialog.value?.close()
}

onUnmounted(stop)
defineExpose({ open, close })
</script>

<template>
  <dialog id="video-preview" ref="dialog" aria-labelledby="video-title" @close="stop">
    <div class="section-head">
      <h2 id="video-title">视频预览</h2>
      <button type="button" class="secondary" autofocus @click="close">关闭</button>
    </div>
    <p id="video-name" class="detail">{{ name }}</p>
    <div id="video-player">
      <video ref="video" controls playsinline preload="auto" @loadeddata="status = ''" @error="onPlaybackError"></video>
    </div>
    <p v-if="status" id="video-status" class="detail" :class="{ error: failed }" role="status">{{ status }}</p>
  </dialog>
</template>
