export interface CurrencyInfo {
  code: string
  symbol: string
  rate: number
}

export interface FilterOptions {
  providers: string[]
  models: string[]
  accounts: string[]
  api_keys: { id: string; label: string }[]
}

export interface MetaResponse {
  version: string
  currency: string
  currencies: Record<string, CurrencyInfo>
  auth_required: boolean
  authenticated: boolean
  role?: 'admin' | 'viewer'
  scoped_api_key_id?: string
  scoped_api_key_label?: string
  viewer_login_enabled?: boolean
  filters?: FilterOptions
}

export interface LoginResponse {
  authenticated: boolean
  role?: 'admin' | 'viewer'
  scoped_api_key_id?: string
  scoped_api_key_label?: string
}

export interface PricingRate {
  input_per_m: number
  output_per_m: number
  cache_read_per_m: number
  cache_write_per_m: number
}

export interface PricingEntry {
  model_pattern: string
  rate: PricingRate
  source: 'override' | 'config' | 'synced' | 'builtin'
}

export interface PricingSyncStatus {
  synced_count: number
  last_sync_ts: number
  source_url: string
  last_error: string
}

export interface PricingResponse {
  rates: Record<string, PricingEntry['rate']>
  entries: PricingEntry[]
  sync: PricingSyncStatus
}

export interface BackupInfo {
  name: string
  size_bytes: number
  created_at: number
}

export interface SystemDBResponse {
  stats: {
    path: string
    size_bytes: number
    wal_size_bytes: number
    request_count: number
    snapshot_count: number
    override_count: number
    oldest_ts: number
    newest_ts: number
    retention_days: number
  }
  backup: {
    dir: string
    interval_hours: number
    keep: number
    last_backup_ts: number
    last_error: string
    backups: BackupInfo[]
  }
}

export interface PeriodInfo {
  range: string
  days: number
  start_ms: number
  end_ms: number
  prev_start_ms: number
  prev_end_ms: number
}

export interface DayBucket {
  ts: number
  label: string
  requests: number
  errors: number
  tokens: number
  cost_usd: number
}

export interface OverviewResponse {
  period: PeriodInfo
  summary: {
    requests: number
    prev_requests: number
    requests_delta_pct: number
    success_rate: number
    failed: number
    tokens: number
    prev_tokens: number
    tokens_delta_pct: number
    tokens_per_day: number
    cost_usd: number
    prev_cost_usd: number
    cost_delta_pct: number
    cost_per_day: number
    cache_hit_rate: number
    prev_cache_hit_rate: number
    cache_delta_pt: number
    cached_tokens: number
    latency_p95_ms: number
    ttft_p95_ms: number
    live_rpm: number
    live_tpm: number
  }
  daily_strip: DayBucket[]
  prev_daily_strip: DayBucket[]
  usage_series: {
    bucket_seconds: number
    total_tokens: number
    total_requests: number
    total_cost_usd: number
    peak_tokens: number
    peak_requests: number
    peak_cost_usd: number
    series: { key: string; tokens: number; requests: number; cost_usd: number }[]
    buckets: {
      ts: number
      tokens: Record<string, number>
      requests: Record<string, number>
      cost_usd: Record<string, number>
    }[]
  }
  health_matrix: {
    overall_rate: number
    days: number
    window_mins: number
    rows: {
      label: string
      day_ts: number
      cells: { ts: number; requests: number; errors: number; success_rate: number; state: string }[]
    }[]
  }
  token_mix: {
    total: number
    cache_read: number
    uncached: number
    output: number
    reasoning: number
    cache_write: number
  }
  top_models: {
    model: string
    provider: string
    requests: number
    tokens: number
    share_pct: number
    cache_pct: number
    speed_tps: number
    cost_usd: number
    p50_ms: number
    errors: number
  }[]
  providers_share: {
    provider: string
    provider_kind: string
    requests: number
    success_rate: number
    status: string
    status_detail: string
    target_count: number
    attention_count: number
  }[]
  recent_failures: FailureRow[]
  alerts: {
    severity: string
    title: string
    detail: string
    target_id?: string
    action?: string
  }[]
}

export interface FailureRow {
  id: string
  ts: number
  status: number
  model: string
  provider: string
  account_id: string
  error_class: string
  error_detail: string
  duration_ms: number
}

export interface RequestItem {
  id: string
  ts: number
  model: string
  requested_model?: string
  provider: string
  provider_kind?: string
  account_id?: string
  ingress: string
  upstream: string
  endpoint?: string
  transport?: string
  stream: boolean
  status: number
  error_class?: string
  error_detail?: string
  retries?: number
  api_key_id?: string
  api_key_label?: string
  client_name?: string
  effort?: string
  service_tier?: string
  prompt_cache_hint?: string
  session_key?: string
  session_source?: string
  routing_ms: number
  connect_ms: number
  ttft_ms: number
  duration_ms: number
  input_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  output_tokens: number
  reasoning_tokens: number
  cost_usd: number
  total_tokens: number
  uncached_tokens: number
  generation_ms: number
  output_tps: number
  cache_pct: number
}

export interface RequestsResponse {
  period: PeriodInfo
  total: number
  success_count: number
  error_count: number
  limit: number
  offset: number
  histogram: { ts: number; success: number; errors: number }[]
  items: RequestItem[]
}

export interface AnalyticsResponse {
  period: PeriodInfo
  group_by: string
  breakdown: {
    key: string
    sublabel: string
    tokens: number
    share_pct: number
    requests: number
    cost_usd: number
    cache_pct: number
    p50_ms: number
    p95_ms: number
    speed_tps: number
    errors: number
  }[]
  scatter: {
    p95_ttft_ms: number
    p95_duration_ms: number
    models: string[]
    points: { model: string; ttft_ms: number; duration_ms: number }[]
  }
  speed_by_model: {
    model: string
    median_tps: number
    prev_median_tps: number
    delta_tps: number
  }[]
  cache_series: {
    avg_pct: number
    low_ts: number
    low_pct: number
    bucket_hrs: number
    points: { ts: number; cache_pct: number; requests: number }[]
  }
  traffic_heatmap: {
    peak_label: string
    max_count: number
    days: string[]
    grid: number[][]
  }
  errors_by_cause: {
    status: number
    error_class: string
    detail: string
    top_context: string
    count: number
    share_pct: number
  }[]
}

export interface CacheSummary {
  requests: number
  usage_requests: number
  no_usage_requests: number
  hit_requests: number
  request_hit_pct: number
  prompt_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  uncached_input_tokens: number
  cache_hit_ratio: number
  cache_hit_pct: number
  session_requests: number
  distinct_sessions: number
  multi_turn_sessions: number
  sessions_with_subsequent_hit: number
}

export interface CacheRouteRow {
  model: string
  provider: string
  requests: number
  usage_requests: number
  no_usage_requests: number
  hit_requests: number
  request_hit_pct: number
  prompt_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  uncached_input_tokens: number
  cache_hit_ratio: number
  cache_hit_pct: number
  distinct_sessions: number
}

export interface CacheProviderRow {
  provider: string
  provider_kind?: string
  requests: number
  usage_requests: number
  no_usage_requests: number
  hit_requests: number
  request_hit_pct: number
  prompt_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  uncached_input_tokens: number
  cache_hit_ratio: number
  cache_hit_pct: number
  distinct_sessions: number
}

export interface CacheSessionRow {
  session_key: string
  session_source: string
  provider: string
  model: string
  first_seen_ms: number
  last_seen_ms: number
  requests: number
  usage_requests: number
  no_usage_requests: number
  hit_requests: number
  prompt_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  uncached_input_tokens: number
  cache_hit_ratio: number
  cache_hit_pct: number
  subsequent_turns: number
  subsequent_usage_turns: number
  subsequent_hit_turns: number
  subsequent_prompt_tokens: number
  subsequent_cache_read_tokens: number
  subsequent_hit_ratio: number
  subsequent_hit_pct: number
  subsequent_turns_hit_cache: boolean
  prompt_cache_hint?: string
  sticky_used: boolean
  fallback_requests: number
}

export interface CacheBucketRow {
  key: string
  requests: number
  usage_requests: number
  no_usage_requests: number
  hit_requests: number
  request_hit_pct: number
  prompt_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  uncached_input_tokens: number
  cache_hit_ratio: number
  cache_hit_pct: number
}

export interface CacheMetricsResponse {
  period: PeriodInfo
  limit: number
  total_sessions: number
  summary: CacheSummary
  by_route: CacheRouteRow[]
  by_provider: CacheProviderRow[]
  by_session: CacheSessionRow[]
  by_hint: CacheBucketRow[]
  by_session_source: CacheBucketRow[]
  by_routing_mode: CacheBucketRow[]
}

export interface TargetSummary {
  target_id: string
  provider: string
  provider_kind: string
  label: string
  tier: string
  status: string
  status_detail: string
  window_kind: string
  remaining_pct?: number
  secondary_kind?: string
  secondary_pct?: number
  reset_at?: number
  priority: number
  disabled: boolean
  alert_below_pct: number
  budget_window?: string
  budget_limit_usd?: number
  cycle_requests: number
  all_time_requests: number
  cycle_tokens: number
  cycle_value_usd: number
  cycle_success_rate: number
  cycle_failed: number
  enabled_routes: number
  burn_pct_per_hour?: number
  eta_hours?: number
}

export interface TargetsResponse {
  total: number
  need_attention: number
  by_provider: Record<string, number>
  targets: TargetSummary[]
}

export interface TargetDetailResponse {
  target: TargetSummary
  burndown: { ts: number; remaining_pct: number; projected: boolean }[]
  sub_windows: { label: string; used_pct: number; hit_cap: boolean }[]
  current_window: {
    start_ts: number
    end_ts: number
    requests: number
    tokens: number
    value_usd: number
    used_pct: number
    unused_pct: number
    unused_value_usd: number
  }
  previous_window: {
    start_ts: number
    end_ts: number
    requests: number
    tokens: number
    value_usd: number
    used_pct: number
    unused_pct: number
    unused_value_usd: number
  }
  forecast: {
    requests: number
    tokens: number
    value_usd: number
    runs_out_early: boolean
    early_hours?: number
  }
  per_percent: { pct_point: number; value_usd: number; tokens: number; requests: number }[]
  median_value_per_pct: number
  cycles: {
    start_ts: number
    end_ts: number
    status: string
    value_per_pct: number
    used_usd: number
    used_tokens: number
    full_est_usd: number
    unused_pct: number
    unused_usd: number
  }[]
  recent_requests: RequestItem[]
  recent_errors: FailureRow[]
}

async function fetchJSON<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await fetch(url, { credentials: 'same-origin', ...init })
  if (!res.ok) {
    let msg = `HTTP ${res.status}`
    try {
      const body = await res.json()
      if (body?.error?.message) msg = body.error.message
    } catch {
      // ignore
    }
    throw new Error(msg)
  }
  return res.json()
}

export const api = {
  meta: () => fetchJSON<MetaResponse>('/api/meta'),
  login: (key: string) =>
    fetchJSON<LoginResponse>('/api/auth/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ key }),
    }),
  logout: () => fetchJSON<{ authenticated: boolean }>('/api/auth/logout', { method: 'POST' }),
  overview: (params: Record<string, string | number | undefined>) =>
    fetchJSON<OverviewResponse>(`/api/overview?${qs(params)}`),
  requests: (params: Record<string, string | number | undefined>) =>
    fetchJSON<RequestsResponse>(`/api/requests?${qs(params)}`),
  analytics: (params: Record<string, string | number | undefined>) =>
    fetchJSON<AnalyticsResponse>(`/api/analytics?${qs(params)}`),
  cache: (params: Record<string, string | number | undefined>) =>
    fetchJSON<CacheMetricsResponse>(`/api/cache?${qs(params)}`),
  targets: () => fetchJSON<TargetsResponse>('/api/targets'),
  refreshTargets: () =>
    fetchJSON<TargetsResponse>('/api/targets/refresh', { method: 'POST' }),
  targetDetail: (id: string) =>
    fetchJSON<TargetDetailResponse>(`/api/targets/${encodeURIComponent(id)}`),
  refreshTarget: (id: string) =>
    fetchJSON<TargetDetailResponse>(`/api/targets/${encodeURIComponent(id)}/refresh`, {
      method: 'POST',
    }),
  updateTargetSettings: (
    id: string,
    payload: {
      priority: number
      disabled: boolean
      alert_below_pct: number
      custom_label: string
      budget_window: string
      budget_limit_usd: number
    }
  ) =>
    fetchJSON<TargetDetailResponse>(`/api/targets/${encodeURIComponent(id)}/settings`, {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),
  exportCSVUrl: (params: Record<string, string | number | undefined>) =>
    `/api/export.csv?${qs(params)}`,
  pricing: () => fetchJSON<PricingResponse>('/api/pricing'),
  putPricing: (model_pattern: string, rate: PricingEntry['rate']) =>
    fetchJSON<{ status: string; model_pattern: string; rate: PricingEntry['rate'] }>('/api/pricing', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ model_pattern, rate }),
    }),
  deletePricing: (model_pattern: string) =>
    fetchJSON<{ status: string; model_pattern: string }>(
      `/api/pricing?model_pattern=${encodeURIComponent(model_pattern)}`,
      { method: 'DELETE' }
    ),
  syncPricing: (url?: string) =>
    fetchJSON<{ status: string; sync: PricingSyncStatus }>('/api/pricing/sync', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(url ? { url } : {}),
    }),
  repriceHistory: (model_pattern?: string) =>
    fetchJSON<{ status: string; updated: number }>('/api/pricing/reprice', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(model_pattern ? { model_pattern } : {}),
    }),
  systemDB: () => fetchJSON<SystemDBResponse>('/api/system/db'),
  createBackup: () =>
    fetchJSON<{ status: string; backup: BackupInfo }>('/api/system/backups', {
      method: 'POST',
    }),
  backupDownloadUrl: (name: string) => `/api/system/backups/${encodeURIComponent(name)}`,
}

function qs(params: Record<string, string | number | undefined>): string {
  const sp = new URLSearchParams()
  for (const [k, v] of Object.entries(params)) {
    if (v !== undefined && v !== '' && v !== 0) {
      sp.set(k, String(v))
    }
  }
  return sp.toString()
}
