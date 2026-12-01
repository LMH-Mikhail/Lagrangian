import { createApp } from 'vue'
import './styles/theme.css'
import { initTheme } from './utils/theme'
import App from './App.vue'

initTheme()
createApp(App).mount('#app')
