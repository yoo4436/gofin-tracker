// 型別對應後端 backend/internal/newsfeed 的 JSON 格式，修改欄位時兩邊需同步。
export type NewsCategory = 'taiwan' | 'international' | 'us'

export interface NewsArticle {
  id: number
  title: string
  url: string
  image_url: string
  source: string
  category: NewsCategory
  published_at: string
}

export interface NewsFeed {
  query: string
  fetched_at: string
  articles: NewsArticle[]
}

const API_BASE_URL = (import.meta.env.VITE_API_BASE_URL || 'http://localhost:8080').replace(/\/+$/, '')

// API 回應在執行期仍是未經檢查的資料，先驗證格式再交給畫面，
// 後端或上游格式改變時能顯示明確錯誤，而不是在模板中出現 undefined。
const isArticle = (value: unknown): value is NewsArticle => {
  if (!value || typeof value !== 'object') return false
  const article = value as Record<string, unknown>
  return Number.isSafeInteger(article.id)
    && typeof article.title === 'string'
    && typeof article.url === 'string'
    && typeof article.image_url === 'string'
    && typeof article.source === 'string'
    && ['taiwan', 'international', 'us'].includes(String(article.category))
    && typeof article.published_at === 'string'
}

const isFeed = (value: unknown): value is NewsFeed => {
  if (!value || typeof value !== 'object') return false
  const feed = value as Record<string, unknown>
  return typeof feed.query === 'string'
    && typeof feed.fetched_at === 'string'
    && Array.isArray(feed.articles)
    && feed.articles.every(isArticle)
}

// fetchNews 取得最新新聞（query 為空）或搜尋結果。
// AbortError 會原樣拋出，讓呼叫端在切換查詢時能分辨「被取消」與「真的失敗」。
export const fetchNews = async (query: string, signal?: AbortSignal): Promise<NewsFeed> => {
  const params = new URLSearchParams()
  if (query.trim()) params.set('q', query.trim())
  const suffix = params.size > 0 ? `?${params.toString()}` : ''

  let response: Response
  try {
    response = await fetch(`${API_BASE_URL}/api/v1/news${suffix}`, {
      method: 'GET',
      headers: { Accept: 'application/json' },
      signal,
    })
  } catch (cause) {
    if (cause instanceof DOMException && cause.name === 'AbortError') throw cause
    throw new Error('目前無法連上新聞服務，請稍後再試。')
  }

  // 後端只有關鍵字過長時回 400、搜尋過於頻繁時回 429，其餘錯誤統一顯示為來源暫時無法使用。
  if (!response.ok) {
    if (response.status === 400) throw new Error('搜尋關鍵字過長，請縮短後再試。')
    if (response.status === 429) throw new Error('搜尋次數過多，請稍候幾秒再試。')
    throw new Error('新聞來源暫時無法使用，請稍後再試。')
  }

  const payload: unknown = await response.json()
  if (!isFeed(payload)) throw new Error('新聞資料格式異常，請稍後再試。')
  return payload
}
