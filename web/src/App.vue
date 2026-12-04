<script setup lang="ts">
import DownloadPanel from './DownloadPanel.vue'
import TrackerPanel from './TrackerPanel.vue'
import TransferPanel from './TransferPanel.vue'

const panel = new URLSearchParams(location.search).get('panel')
const dashboard = panel !== 'trackers' && panel !== 'transfer'

if (!dashboard) document.title = (panel === 'trackers' ? 'Tracker 设置' : '传输') + ' · Cloud BT'
</script>

<template>
  <header class="masthead">
    <div class="masthead-inner">
      <h1><a class="brand" href="/"><span class="brand-icon" aria-hidden="true"></span>Cloud BT</a></h1>
      <nav aria-label="面板导航">
        <a href="/" :aria-current="dashboard ? 'page' : undefined">下载面板</a>
        <a href="/?panel=trackers" :aria-current="panel === 'trackers' ? 'page' : undefined">Tracker 设置</a>
        <a href="/?panel=transfer" :aria-current="panel === 'transfer' ? 'page' : undefined">传输</a>
      </nav>
    </div>
  </header>
  <main>
    <DownloadPanel v-if="dashboard" />
    <TrackerPanel v-else-if="panel === 'trackers'" />
    <TransferPanel v-else />
  </main>
</template>
