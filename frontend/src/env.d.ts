/// <reference types="vite/client" />

// 前端只能讀到 VITE_ 開頭的變數，且會在 build 時直接寫進打包後的 JS，
// 任何人都看得到，所以這裡只能放公開資訊，不可放 token 或金鑰。
interface ImportMetaEnv {
  readonly VITE_API_BASE_URL?: string
}

interface ImportMeta {
  readonly env: ImportMetaEnv
}

// 宣告所有 .vue 檔案的型別，讓 TypeScript 可以正常 import Vue 元件
declare module '*.vue' {
  import type { DefineComponent } from 'vue'
  const component: DefineComponent<{}, {}, any>
  export default component
}
