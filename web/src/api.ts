export interface Task {
  hashString: string
  name: string
  status: number
  percentDone: number
  metadataPercentComplete: number
  totalSize: number
  rateDownload: number
  rateUpload: number
  diskState?: string
  errorString: string
}

export interface VideoFile {
  name: string
  preview?: boolean
  directPreview?: boolean
}

export interface SiteVideo extends VideoFile {
  id: string
  source: string
  bytes: number
  total?: number
  width?: number
  height?: number
  quality?: number
  state: 'running' | 'paused' | 'done' | 'failed'
  error?: string
  created: string
}

export interface TaskFile extends VideoFile {
  length: number
  bytesCompleted: number
  archive?: boolean
  archiveState?: 'running' | 'done'
}

export interface ExtractedFile extends VideoFile {
  size: number
  directory?: boolean
}

export interface ArchiveResult {
  state: 'idle' | 'running' | 'failed' | 'done'
  files?: ExtractedFile[]
  error?: string
}

export interface Subscription {
  id: string
  url: string
  addresses: string[]
  lastSuccess?: string
  lastAttempt?: string
  error?: string
}

export interface TrackerSettings {
  trackers: string
  subscriptions: Subscription[]
  applyError?: string
}

export interface TransferSettings {
  dht: boolean
  antiLeech: boolean
  encryption: 'allowed' | 'preferred' | 'required'
  utp: boolean
  rules: number
}

export class APIError extends Error {
  constructor(message: string, readonly status: number) {
    super(message)
  }
}

export async function api<T>(url: string, body?: BodyInit, timeout = 15000, signal?: AbortSignal): Promise<T> {
  const deadline = AbortSignal.timeout(timeout)
  const response = await fetch(url, {
    method: body === undefined ? 'GET' : 'POST',
    headers: body === undefined ? undefined : { 'X-Cloud-BT': '1' },
    body,
    signal: signal ? AbortSignal.any([signal, deadline]) : deadline,
  })
  if (!response.ok) {
    const data = await response.json().catch(() => null)
    throw new APIError(data?.error || `请求失败（${response.status}）`, response.status)
  }
  return response.status === 204 ? undefined as T : response.json()
}

export function errorMessage(error: unknown) {
  return error instanceof Error ? error.message : '请求失败'
}

export function taskURL(hash: string, suffix: string) {
  return '/api/tasks/' + encodeURIComponent(hash) + '/' + suffix
}
