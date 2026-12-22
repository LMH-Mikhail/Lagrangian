/**
 * 前端 SPA 启动入口。
 *
 * 挂载顺序约定：必须在 `createApp(App).mount('#app')` 之前同步执行 `initTheme()`，
 * 以便首帧渲染前即向 `document.documentElement` 写入 `data-theme` 与 `colorScheme`，避免浅/深色闪烁。
 */
import { createApp } from 'vue'
import './styles/theme.css'
import { initTheme } from './utils/theme'
import App from './App.vue'

initTheme()
createApp(App).mount('#app')
