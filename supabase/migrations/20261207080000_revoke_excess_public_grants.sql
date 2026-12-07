-- 收回 anon、authenticated 在既有物件上多出來的權限。
--
-- 背景：remote_schema 時期對這兩個角色 GRANT ALL，其中 TRUNCATE、TRIGGER、REFERENCES
-- 不受 RLS 限制；20260818090000 只修正了「之後新建物件」的預設權限，既有物件仍保留這些權限。
--
-- 瀏覽器前端只透過 Go API 讀資料，不直接使用 Supabase API，因此：
--   - 有公開讀取 policy 的表只保留 SELECT（實際可讀的資料列仍由 RLS policy 決定）
--   - 沒有公開 policy 的表全部收回（原本就因 RLS 預設拒絕而讀不到任何資料列）
-- 後端使用資料庫擁有者連線，service_role 也不在此調整，兩者都不受影響。

BEGIN;

-- 行情與帳號相關的表沒有任何 anon/authenticated policy，全部收回。
-- users 含 pwd 欄位，更不應保留任何公開權限。
REVOKE ALL ON TABLE
  public.exchange,
  public.exchange_symbol,
  public.klines,
  public.symbol,
  public.user_choose,
  public.users
FROM anon, authenticated;

-- 這兩張表有 *_public_read policy，只保留 SELECT。
REVOKE ALL ON TABLE
  public.daily_reports,
  public.report_symbols
FROM anon, authenticated;

GRANT SELECT ON TABLE
  public.daily_reports,
  public.report_symbols
TO anon, authenticated;

-- 公開角色不能寫入任何表，也就不需要取得序號。
REVOKE ALL ON SEQUENCE
  public.daily_reports_id_seq,
  public.exchange_id_seq,
  public.exchange_symbol_id_seq,
  public.symbol_id_seq,
  public.user_choose_id_seq,
  public.users_id_seq
FROM anon, authenticated;

COMMIT;
