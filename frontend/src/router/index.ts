import { createRouter, createWebHistory } from 'vue-router'
import ReportsView from '../views/ReportsView.vue'
import ReportDetailView from '../views/ReportDetailView.vue'

// 日報列表與內文是主要入口，直接打包進主程式；
// 儀表板（含圖表套件）與新聞頁改為延遲載入，縮小首次載入的檔案大小。
// 使用 HTML5 history 模式時，正式環境需把所有路徑導回 index.html（見 vercel.json）。
const routes = [
  { path: '/', component: () => import('../views/DashboardView.vue') },
  { path: '/reports', component: ReportsView },
  { path: '/reports/:id', component: ReportDetailView },
  { path: '/news', component: () => import('../views/NewsView.vue') },
]

export const router = createRouter({
  history: createWebHistory(),
  routes,
})
