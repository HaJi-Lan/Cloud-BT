<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import { api, errorMessage } from './api'
import type { ArchiveResult, TaskFile, VideoFile } from './api'
import { percent, size } from './display'
import ArchiveTree from './ArchiveTree.vue'

const props = defineProps<{ file: TaskFile; url: string }>()
const emit = defineEmits<{ preview: [VideoFile, string] }>()
const complete = computed(() => props.file.bytesCompleted === props.file.length)
const opened = ref(false)
const pending = ref(false)
const result = ref<ArchiveResult>()
const message = ref('')
const failed = ref(false)
const controller = new AbortController()

async function loadArchive(start = false) {
  if (pending.value || result.value?.state === 'done') return
  opened.value = true
  pending.value = true
  failed.value = false
  message.value = start ? '正在启动解压…' : '正在读取解压文件…'
  const url = props.url + '/archive'
  try {
    let response = await api<ArchiveResult>(url, start ? '' : undefined, 15000, controller.signal)
    while (response.state === 'running' && !controller.signal.aborted) {
      message.value = '服务器正在解压…'
      await new Promise(resolve => window.setTimeout(resolve, 1400))
      if (controller.signal.aborted) return
      response = await api<ArchiveResult>(url, undefined, 15000, controller.signal)
    }
    if (controller.signal.aborted) return
    if (response.state !== 'done') throw new Error(response.error || '解压已中断，请重试')
    result.value = response
    message.value = response.files?.length ? '' : '解压目录为空'
  } catch (error) {
    if (controller.signal.aborted) return
    failed.value = true
    message.value = errorMessage(error)
  } finally {
    pending.value = false
  }
}

function toggleArchive(event: Event) {
  opened.value = (event.currentTarget as HTMLDetailsElement).open
  if (opened.value && props.file.archiveState) void loadArchive()
}

watch(() => props.file.archiveState, state => {
  if (state === 'running') void loadArchive()
}, { immediate: true })
onUnmounted(() => controller.abort())
</script>

<template>
  <li class="file">
    <span>{{ file.name }}</span>
    <span>{{ size(file.length) }}</span>
    <div v-if="complete" class="file-actions">
      <button v-if="file.preview" type="button" class="secondary" :aria-label="'预览 ' + file.name"
        @click="emit('preview', file, url + '/preview')">预览</button>
      <a :href="url" :aria-label="'下载 ' + file.name">下载</a>
      <button v-if="file.archive && file.archiveState !== 'done' && result?.state !== 'done'" type="button"
        class="secondary" :aria-label="'解压 ' + file.name" :disabled="pending" @click="loadArchive(true)">解压</button>
    </div>
    <span v-else>{{ percent(file.bytesCompleted / file.length) }}</span>
    <details v-if="file.archive && (file.archiveState || pending || message || result)" class="archive-results"
      :open="opened" @toggle="toggleArchive">
      <summary>解压文件</summary>
      <p v-if="message" class="detail" :class="{ error: failed }" role="status">{{ message }}</p>
      <ArchiveTree v-if="result?.files?.length" :files="result.files" :url="url + '/archive'"
        @preview="(file, url) => emit('preview', file, url)" />
    </details>
  </li>
</template>
