<script setup lang="ts">
import DownloadPanel from './DownloadPanel.vue'
import SiteVideoPanel from './SiteVideoPanel.vue'
import TrackerPanel from './TrackerPanel.vue'
import TransferPanel from './TransferPanel.vue'

const panels = [
  { id: 'downloads', label: '下载面板', href: '/', component: DownloadPanel },
  { id: 'videos', label: '视频解析', href: '/?panel=videos', component: SiteVideoPanel },
  { id: 'trackers', label: 'Tracker 设置', href: '/?panel=trackers', component: TrackerPanel },
  { id: 'transfer', label: '传输', href: '/?panel=transfer', component: TransferPanel },
]
const panelID = new URLSearchParams(location.search).get('panel')
const active = panels.find(panel => panel.id === panelID) ?? panels[0]

if (active.id !== 'downloads') document.title = active.label + ' · Cloud BT'
</script>

<template>
  <header class="masthead">
    <div class="masthead-inner">
      <h1><a class="brand" href="/"><span class="brand-icon" aria-hidden="true"></span>Cloud BT</a></h1>
      <nav aria-label="面板导航">
        <a v-for="panel in panels" :key="panel.id" :href="panel.href"
          :aria-current="active.id === panel.id ? 'page' : undefined">{{ panel.label }}</a>
      </nav>
    </div>
  </header>
  <main>
    <component :is="active.component" />
  </main>
</template>
