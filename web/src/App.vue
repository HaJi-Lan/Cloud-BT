<script setup lang="ts">
import { ref } from 'vue'
import DownloadPanel from './DownloadPanel.vue'
import TrackerPanel from './TrackerPanel.vue'
import TransferPanel from './TransferPanel.vue'

const panel = new URLSearchParams(location.search).get('panel')
const dashboard = panel !== 'trackers' && panel !== 'transfer'
const connection = ref('正在连接')

if (!dashboard) document.title = (panel === 'trackers' ? 'Tracker 设置' : '传输') + ' · Cloud BT'
</script>

<template>
  <main>
    <header class="masthead">
      <h1>Cloud BT</h1>
      <nav aria-label="面板导航">
        <span v-if="dashboard" id="connection" role="status">{{ connection }}</span>
        <a v-if="panel !== 'trackers'" href="/?panel=trackers">Tracker 设置</a>
        <a v-if="panel !== 'transfer'" href="/?panel=transfer">传输</a>
        <a v-if="!dashboard" href="/">返回下载面板</a>
      </nav>
    </header>
    <DownloadPanel v-if="dashboard" @connection="connection = $event" />
    <TrackerPanel v-else-if="panel === 'trackers'" />
    <TransferPanel v-else />
  </main>
</template>
