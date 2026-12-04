<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, errorMessage } from './api'
import type { TransferSettings } from './api'

const settings = ref<TransferSettings>()
const busy = ref(false)
const notice = ref({ text: '正在读取传输设置…', error: false })

onMounted(async () => {
  try {
    settings.value = await api<TransferSettings>('/api/transfer')
    notice.value = { text: '', error: false }
  } catch (error) {
    notice.value = { text: errorMessage(error), error: true }
  }
})

async function save() {
  if (!settings.value || busy.value) return
  const { dht, antiLeech, encryption, utp } = settings.value
  busy.value = true
  notice.value = { text: '正在保存传输设置…', error: false }
  try {
    settings.value = await api<TransferSettings>('/api/transfer', JSON.stringify({ dht, antiLeech, encryption, utp }), 40000)
    notice.value = { text: '传输设置已保存', error: false }
  } catch (error) {
    notice.value = { text: errorMessage(error), error: true }
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <section id="transfer-settings" class="panel" aria-labelledby="transfer-title">
    <h2 id="transfer-title">传输</h2>
    <form @submit.prevent="save">
      <fieldset v-if="settings" id="transfer-fields" :disabled="busy">
        <div class="transfer-row">
          <label for="transfer-dht">允许加入到公用 DHT 网络</label>
          <input id="transfer-dht" v-model="settings.dht" type="checkbox">
        </div>
        <div class="transfer-row">
          <div>
            <label for="transfer-anti-leech">启用反吸血保护</label>
            <p class="detail" id="transfer-rules">通过 IP 规则列表屏蔽已知异常节点。{{ settings.rules > 0
              ? '已载入 ' + settings.rules + ' 条规则。' : '首次开启时下载规则。' }}</p>
          </div>
          <input id="transfer-anti-leech" v-model="settings.antiLeech" type="checkbox" aria-describedby="transfer-rules">
        </div>
        <div class="transfer-row">
          <label for="transfer-encryption">协议加密（防范 BT 协议过滤）</label>
          <select id="transfer-encryption" v-model="settings.encryption">
            <option value="allowed">允许加密</option>
            <option value="preferred">优先加密</option>
            <option value="required">强制加密</option>
          </select>
        </div>
        <div class="transfer-row">
          <label for="transfer-utp">为 BT 连接启用 uTP 传输协议</label>
          <input id="transfer-utp" v-model="settings.utp" type="checkbox">
        </div>
        <button type="submit">保存传输设置</button>
      </fieldset>
      <p v-if="notice.text" id="transfer-notice" role="status" :class="{ error: notice.error }">{{ notice.text }}</p>
    </form>
  </section>
</template>
