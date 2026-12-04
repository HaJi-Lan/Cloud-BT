import vue from '@vitejs/plugin-vue'
import { defineConfig, loadEnv } from 'vite'

export default defineConfig(({ mode }) => {
  const { CLOUDBT_DEV_API } = loadEnv(mode, '.', 'CLOUDBT_')
  return {
    plugins: [vue()],
    server: {
      host: '127.0.0.1',
      proxy: { '/api': CLOUDBT_DEV_API || 'http://127.0.0.1:8080' },
    },
  }
})
