<script setup lang="ts">
import { archiveFileURL } from './archiveTree'
import type { ArchiveNode } from './archiveTree'
import type { VideoFile } from './api'
import { size } from './display'

defineProps<{ nodes: ArchiveNode[]; url: string }>()
const emit = defineEmits<{ preview: [VideoFile, string] }>()
</script>

<template>
  <ul class="archive-tree">
    <li v-for="{ label, file, children } in nodes" :key="file.name" :class="{ file: !file.directory }">
      <details v-if="file.directory">
        <summary>{{ label }}/</summary>
        <ArchiveEntries v-if="children.length" :nodes="children" :url="url"
          @preview="(file, url) => emit('preview', file, url)" />
      </details>
      <template v-else>
        <span>{{ label }}</span>
        <span>{{ size(file.size) }}</span>
        <div class="file-actions">
          <button v-if="file.preview" type="button" class="secondary" :aria-label="'预览 ' + file.name"
            @click="emit('preview', file, archiveFileURL(url, 'preview', file.name))">预览</button>
          <a :href="archiveFileURL(url, 'download', file.name)" :aria-label="'下载 ' + file.name">下载</a>
        </div>
      </template>
    </li>
  </ul>
</template>
