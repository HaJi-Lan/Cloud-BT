<script setup lang="ts">
import { nextTick, onMounted, onUnmounted, ref, shallowRef } from 'vue'
import { api, APIError, errorMessage, taskURL } from './api'
import type { Task, TaskFile, VideoFile } from './api'
import { percent, pollWhenVisible, size } from './display'
import TaskFileRow from './TaskFileRow.vue'
import VideoPlayer from './VideoPlayer.vue'

const connection = ref<{ message: string; online?: boolean }>({ message: '正在连接' })
const states = ['已暂停', '等待校验', '校验中', '排队中', '下载中', '等待做种', '做种中']
const tasks = shallowRef<Task[]>([])
const files = shallowRef<TaskFile[]>([])
const selected = shallowRef<Task>()
const filePanel = ref<HTMLElement>()
const player = ref<InstanceType<typeof VideoPlayer>>()
const port = ref<number | string>('—')
const diskSpace = ref('—')
const assignableSpace = ref('—')
const diskLow = ref(false)
const magnet = ref('')
const magnetInput = ref<HTMLInputElement>()
const torrentInput = ref<HTMLInputElement>()
const draggingFiles = ref(false)
const submitting = ref(false)
const notice = ref({ text: '', error: false })
const taskActions = ref(new Map<string, string>())
let activeTasks = false
let refreshing = false
let pendingRefresh = false
let dragDepth = 0

function taskState(task: Task) {
  return task.diskState || (task.metadataPercentComplete < 1 && task.status !== 0
    ? '正在获取种子信息' : states[task.status] || '状态未知')
}

function closeFiles() {
  player.value?.close()
  selected.value = undefined
  files.value = []
}

async function showFiles(task: Task) {
  if (selected.value?.hashString !== task.hashString) {
    files.value = []
    selected.value = task
  }
  await nextTick()
  filePanel.value?.scrollIntoView({ block: 'nearest' })
  void refresh()
}

function showVideo(file: VideoFile, url: string) {
  player.value?.open(file, url)
}

async function refresh() {
  if (refreshing) {
    pendingRefresh = true
    return
  }
  refreshing = true
  try {
    tasks.value = await api<Task[] | null>('/api/tasks') || []
    activeTasks = tasks.value.some(task => (task.status >= 1 && task.status <= 5) || task.rateUpload > 0)
    connection.value = { message: '已连接', online: true }
    const task = selected.value
    if (!task) return
    if (!tasks.value.some(item => item.hashString === task.hashString)) {
      closeFiles()
      return
    }
    const result = await api<TaskFile[] | null>(taskURL(task.hashString, 'files'))
    if (selected.value === task) files.value = result || []
  } catch (error) {
    connection.value = { message: errorMessage(error), online: false }
  } finally {
    refreshing = false
    if (pendingRefresh) {
      pendingRefresh = false
      void refresh()
    }
  }
}

async function taskAction(task: Task, action: 'pause' | 'resume' | 'remove') {
  if (taskActions.value.has(task.hashString)) return
  if (action === 'remove' && !window.confirm('删除此任务及服务器上的下载文件和解压文件？此操作无法撤销。')) return
  taskActions.value.set(task.hashString, action)
  try {
    await api<void>(taskURL(task.hashString, action), '')
    notice.value = { text: action === 'remove' ? '已删除任务及相关文件' : '已更新任务状态', error: false }
    if (action === 'remove') void refreshDisk()
    await refresh()
  } catch (error) {
    notice.value = { text: errorMessage(error), error: true }
  } finally {
    taskActions.value.delete(task.hashString)
  }
}

async function refreshPort() {
  try {
    port.value = (await api<{ port: number }>('/api/peer-port')).port
  } catch {
    port.value = '暂不可用'
  }
}

async function refreshDisk() {
  try {
    const { available, total, assignable } = await api<{ available: number; total: number; assignable?: number }>('/api/disk-space')
    diskLow.value = (assignable ?? available) < 1024 ** 3
    diskSpace.value = size(available) + ' / ' + size(total)
    assignableSpace.value = assignable === undefined ? '暂不可用' : size(assignable)
  } catch {
    diskSpace.value = '暂不可用'
    assignableSpace.value = '暂不可用'
    diskLow.value = false
  }
}

function isFileDrag(event: DragEvent) {
  return event.dataTransfer?.types.includes('Files') === true
}

function enterFiles(event: DragEvent) {
  if (!isFileDrag(event)) return
  dragDepth++
  draggingFiles.value = true
}

function leaveFiles(event: DragEvent) {
  if (!isFileDrag(event)) return
  dragDepth = Math.max(0, dragDepth - 1)
  draggingFiles.value = dragDepth > 0
}

function hoverFiles(event: DragEvent) {
  if (!isFileDrag(event) || !event.dataTransfer) return
  event.preventDefault()
  event.dataTransfer.dropEffect = submitting.value ? 'none' : 'copy'
}

function dropFiles(event: DragEvent) {
  if (!isFileDrag(event)) return
  event.preventDefault()
  dragDepth = 0
  draggingFiles.value = false
  void addTorrents(Array.from(event.dataTransfer?.files ?? []))
}

onMounted(() => {
  window.addEventListener('dragenter', enterFiles)
  window.addEventListener('dragleave', leaveFiles)
  window.addEventListener('dragover', hoverFiles)
  window.addEventListener('drop', dropFiles)
})

onUnmounted(() => {
  window.removeEventListener('dragenter', enterFiles)
  window.removeEventListener('dragleave', leaveFiles)
  window.removeEventListener('dragover', hoverFiles)
  window.removeEventListener('drop', dropFiles)
})

function selectTorrents() {
  const input = torrentInput.value
  if (!input?.files?.length) return
  const files = Array.from(input.files)
  input.value = ''
  void addTorrents(files)
}

async function addTorrents(files: File[]) {
  if (submitting.value || !files.length) return
  submitting.value = true
  const errors: string[] = []
  let added = 0
  notice.value = { text: '正在添加种子文件…', error: false }
  for (const file of files) {
    try {
      if (!file.name.toLowerCase().endsWith('.torrent')) throw new Error('请选择 .torrent 文件')
      if (file.size > 8 * 1024 * 1024) throw new Error('种子文件大小上限为 8 MiB')
      await api<Task>('/api/torrent', file)
      added++
    } catch (error) {
      errors.push(file.name + '：' + errorMessage(error))
    }
  }
  notice.value = { text: [added ? `已添加 ${added} 个种子任务` : '', ...errors].filter(Boolean).join('\n'), error: errors.length > 0 }
  submitting.value = false
  void refresh()
  void refreshDisk()
}

async function addMagnet() {
  if (submitting.value) return
  const source = magnet.value.trim()
  if (!source) {
    notice.value = { text: '请粘贴磁力链接', error: true }
    magnetInput.value?.focus()
    return
  }
  submitting.value = true
  notice.value = { text: '', error: false }
  try {
    const task = await api<Task>('/api/magnet', source)
    magnet.value = ''
    notice.value = { text: '已添加任务 ' + task.name, error: false }
    void refresh()
  } catch (error) {
    notice.value = { text: errorMessage(error), error: true }
    if (error instanceof APIError && error.status === 507) void refresh()
  } finally {
    submitting.value = false
  }
}

pollWhenVisible(refresh, () => activeTasks ? 3000 : 15000)
pollWhenVisible(refreshPort, () => 10000)
pollWhenVisible(refreshDisk, () => 30000)
</script>

<template>
  <div id="dashboard">
    <section class="panel composer" :class="{ 'torrent-dragging': draggingFiles && !submitting }" aria-labelledby="add-title">
      <header class="section-head">
        <h2 id="add-title">新建下载</h2>
        <span id="connection" role="status"
          :class="{ online: connection.online === true, error: connection.online === false }">{{ connection.message }}</span>
      </header>
      <form id="download-form" @submit.prevent="addMagnet">
        <div class="download-controls">
          <input id="magnet" ref="magnetInput" v-model="magnet" type="text" aria-label="磁力链接"
            placeholder="输入 BTIH 哈希或粘贴磁力链接" maxlength="16384" autocomplete="off" spellcheck="false" :disabled="submitting">
          <div class="download-actions">
            <button id="add-download" type="submit" :disabled="submitting">添加下载</button>
          </div>
        </div>
      </form>
      <div class="torrent-drop">
        <p>{{ draggingFiles && !submitting ? '松开鼠标即可添加种子' : '拖入 .torrent 文件，自动添加下载' }}</p>
        <input id="torrent" ref="torrentInput" type="file" accept=".torrent,application/x-bittorrent" hidden multiple
          :disabled="submitting" @change="selectTorrents">
        <button id="choose-torrent" type="button" class="secondary" :disabled="submitting" @click="torrentInput?.click()">选择种子</button>
      </div>
      <p v-if="notice.text" id="notice" class="download-notice" role="status" :class="{ error: notice.error }">{{ notice.text }}</p>
    </section>

    <section class="panel task-panel" aria-labelledby="tasks-title">
      <header class="section-head">
        <h2 id="tasks-title">下载任务 <span class="task-count">{{ tasks.length }} 项</span></h2>
        <dl class="task-summary">
          <div><dt>当前 BT 端口</dt><dd id="peer-port">{{ port }}</dd></div>
          <div><dt>下载盘剩余</dt><dd id="disk-space">{{ diskSpace }}</dd></div>
          <div><dt>可分配给新任务</dt><dd :class="{ error: diskLow }">{{ assignableSpace }}</dd></div>
        </dl>
      </header>
      <p v-if="!tasks.length" id="empty">暂无任务。添加磁力链接或上传种子后，任务会显示在这里。</p>
      <ul id="tasks" class="list">
        <li v-for="task in tasks" :key="task.hashString" class="task">
          <div class="task-body">
            <div class="task-heading">
              <h3>{{ task.name }}</h3>
              <span class="task-state" :class="{
                'state-active': task.status === 4 && !task.diskState && !task.errorString,
                'state-seeding': task.status === 6 && !task.diskState && !task.errorString,
                'state-error': task.errorString,
              }">{{ taskState(task) }}</span>
            </div>
            <div class="task-progress">
              <progress :value="task.percentDone * 100" max="100" aria-label="下载进度"></progress>
              <span aria-hidden="true">{{ percent(task.percentDone) }}</span>
            </div>
            <p class="task-metrics detail">
              <span>{{ size(task.totalSize) }}</span>
              <span>下载 {{ size(task.rateDownload) }}/s</span>
              <span>上传 {{ size(task.rateUpload) }}/s</span>
            </p>
            <p v-if="task.errorString" class="error">{{ task.errorString }}</p>
          </div>
          <div class="task-actions">
            <button type="button" class="secondary" data-action="files"
              :aria-expanded="selected?.hashString === task.hashString" @click="showFiles(task)">文件</button>
            <button type="button" class="secondary" data-action="toggle" :disabled="taskActions.has(task.hashString)"
              @click="taskAction(task, task.status === 0 ? 'resume' : 'pause')">{{ task.status === 0 ? '继续' : '暂停' }}</button>
            <button type="button" class="danger" data-action="remove" :disabled="taskActions.has(task.hashString)"
              @click="taskAction(task, 'remove')">删除</button>
          </div>
        </li>
      </ul>
    </section>

    <section v-if="selected" id="file-panel" ref="filePanel" class="panel" aria-labelledby="files-title">
      <header class="section-head">
        <h2 id="files-title">任务文件</h2>
        <button id="close-files" type="button" class="secondary" @click="closeFiles">收起</button>
      </header>
      <p id="file-task">{{ selected.name }}</p>
      <ul id="files" :key="selected.hashString" class="list">
        <li v-if="!files.length">等待种子文件列表</li>
        <TaskFileRow v-for="(file, index) in files" :key="index" :file="file"
          :url="taskURL(selected.hashString, 'files/' + index)" @preview="showVideo" />
      </ul>
    </section>
    <VideoPlayer ref="player" />
  </div>
</template>
