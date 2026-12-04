<script setup lang="ts">
import { computed } from 'vue'
import type { ExtractedFile, VideoFile } from './api'
import { archiveTree } from './archiveTree'
import ArchiveEntries from './ArchiveEntries.vue'

const props = defineProps<{ files: ExtractedFile[]; url: string }>()
const emit = defineEmits<{ preview: [VideoFile, string] }>()
const nodes = computed(() => archiveTree(props.files))
</script>

<template>
  <ArchiveEntries :nodes="nodes" :url="url" @preview="(file, url) => emit('preview', file, url)" />
</template>
