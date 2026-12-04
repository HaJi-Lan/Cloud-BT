import { onMounted, onUnmounted } from 'vue'

export function size(bytes: number) {
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let index = 0
  while (bytes >= 1024 && index < units.length - 1) {
    bytes /= 1024
    index++
  }
  return bytes.toFixed(index === 0 ? 0 : 1) + ' ' + units[index]
}

export function percent(progress: number) {
  return (progress * 100).toFixed(1) + '%'
}

export function pollWhenVisible(update: () => Promise<void>, delay: () => number) {
  let timer: number | undefined
  let running = false
  let stopped = false

  async function poll() {
    if (stopped || document.hidden || running) return
    running = true
    try {
      await update()
    } finally {
      running = false
      if (!stopped && !document.hidden) timer = window.setTimeout(poll, delay())
    }
  }

  function onVisibility() {
    clearTimeout(timer)
    void poll()
  }

  onMounted(() => {
    document.addEventListener('visibilitychange', onVisibility)
    void poll()
  })
  onUnmounted(() => {
    stopped = true
    clearTimeout(timer)
    document.removeEventListener('visibilitychange', onVisibility)
  })
}
