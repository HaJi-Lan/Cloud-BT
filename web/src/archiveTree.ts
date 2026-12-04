import type { ExtractedFile } from './api'

export interface ArchiveNode {
  label: string
  file: ExtractedFile
  children: ArchiveNode[]
}

export function archiveTree(files: ExtractedFile[]): ArchiveNode[] {
  const roots: ArchiveNode[] = []
  const folders = new Map<string, ArchiveNode[]>([['', roots]])
  for (const file of files) {
    const separator = file.name.lastIndexOf('/')
    const children: ArchiveNode[] = []
    const parent = folders.get(file.name.slice(0, Math.max(0, separator)))
    parent?.push({ label: file.name.slice(separator + 1), file, children })
    if (file.directory) folders.set(file.name, children)
  }
  return roots
}

export function archiveFileURL(url: string, action: 'preview' | 'download', name: string) {
  return url + '/' + action + '?' + new URLSearchParams({ path: name })
}
