import React, { useCallback, useEffect, useRef, useState } from 'react'
import {
  api,
  type AnalyticsResponse,
  type CacheMetricsResponse,
  type MetaResponse,
  type OverviewResponse,
  type RequestItem,
  type RequestsResponse,
  type TargetDetailResponse,
  type TargetsResponse,
} from './lib/api'
import { fmtInt, getPalette } from './lib/dotmatrix'
import { Shell, type LiveState, type NavTab } from './components/Shell'
import { LoginGate } from './components/LoginGate'
import { ManageDrawer } from './components/ManageDrawer'
import { OverviewPage } from './pages/OverviewPage'
import { RequestsPage } from './pages/RequestsPage'
import { AnalyticsPage } from './pages/AnalyticsPage'
import { TargetsPage } from './pages/TargetsPage'
import { TargetDetailPage } from './pages/TargetDetailPage'

function matchesRequestFilters(
  item: RequestItem,
  f: {
    statusFilter: string
    providerFilter: string
    modelFilter: string
    apiKeyFilter: string
    slowOnly: boolean
    search: string
  }
): boolean {
  const isErr = item.status >= 400
  if (f.statusFilter === 'errors' && !isErr) return false
  if (f.statusFilter === 'success' && isErr) return false
  if (f.providerFilter && item.provider !== f.providerFilter) return false
  if (f.modelFilter && item.model !== f.modelFilter) return false
  if (f.apiKeyFilter && item.api_key_id !== f.apiKeyFilter) return false
  if (f.slowOnly && (item.duration_ms || 0) < 30_000) return false
  if (f.search) {
    const q = f.search.toLowerCase()
    const hay = `${item.id} ${item.model} ${item.requested_model || ''} ${item.provider} ${item.error_class || ''} ${item.error_detail || ''}`.toLowerCase()
    if (!hay.includes(q)) return false
  }
  return true
}

function parseRouteFromLocation(): { tab: NavTab; target: string } {
  const raw = (window.location.pathname || '/').replace(/\/+$/, '') || '/'
  if (raw === '/requests') return { tab: 'requests', target: '' }
  if (raw === '/analytics') return { tab: 'analytics', target: '' }
  if (raw === '/targets') return { tab: 'targets', target: '' }
  if (raw.startsWith('/targets/')) {
    try {
      const id = decodeURIComponent(raw.slice('/targets/'.length))
      if (id) return { tab: 'targets', target: id }
    } catch {
      // fall through
    }
    return { tab: 'targets', target: '' }
  }
  return { tab: 'overview', target: '' }
}

function routePath(tab: NavTab, target: string): string {
  if (target) return `/targets/${encodeURIComponent(target)}`
  if (tab === 'overview') return '/'
  return `/${tab}`
}

export const App: React.FC = () => {
  const initialRoute = parseRouteFromLocation()
  const [theme, setTheme] = useState<'dark' | 'light'>(() =>
    (localStorage.getItem('router_tel_theme') as 'dark' | 'light') || 'dark'
  )
  const [meta, setMeta] = useState<MetaResponse | null>(null)
  const [currency, setCurrency] = useState(() => localStorage.getItem('router_tel_currency') || 'USD')
  const [tab, setTab] = useState<NavTab>(initialRoute.tab)
  const [selectedTarget, setSelectedTarget] = useState<string>(initialRoute.target)
  const [manageOpen, setManageOpen] = useState(false)

  const [range, setRange] = useState('7d')
  const [endMS, setEndMS] = useState<number | undefined>(undefined)

  // Shared filters
  const [providerFilter, setProviderFilter] = useState('')
  const [apiKeyFilter, setApiKeyFilter] = useState('')
  const [modelFilter, setModelFilter] = useState('')
  const [statusFilter, setStatusFilter] = useState('all')
  const [search, setSearch] = useState('')
  const [slowOnly, setSlowOnly] = useState(false)
  const [reqOffset, setReqOffset] = useState(0)
  const [groupBy, setGroupBy] = useState('model')

  // View payloads
  const [overview, setOverview] = useState<OverviewResponse | null>(null)
  const [requests, setRequests] = useState<RequestsResponse | null>(null)
  const [analytics, setAnalytics] = useState<AnalyticsResponse | null>(null)
  const [cacheMetrics, setCacheMetrics] = useState<CacheMetricsResponse | null>(null)
  const [targets, setTargets] = useState<TargetsResponse | null>(null)
  const [targetDetail, setTargetDetail] = useState<TargetDetailResponse | null>(null)
  const [liveStats, setLiveStats] = useState<{ rpm: number; tpm: number } | undefined>(undefined)
  const [liveEnabled, setLiveEnabled] = useState(true)
  const [streamState, setStreamState] = useState<LiveState>('live')
  const [errMsg, setErrMsg] = useState('')

  const refreshSeqRef = useRef(0)
  const debounceTimerRef = useRef<number | null>(null)
  const maxWaitTimerRef = useRef<number | null>(null)
  const metaStaleRef = useRef(false)
  const hiddenStaleRef = useRef(false)

  const P = getPalette(theme)

  useEffect(() => {
    document.documentElement.setAttribute('data-theme', theme)
    localStorage.setItem('router_tel_theme', theme)
  }, [theme])

  useEffect(() => {
    localStorage.setItem('router_tel_currency', currency)
  }, [currency])

  useEffect(() => {
    const onPopState = () => {
      const next = parseRouteFromLocation()
      setTab(next.tab)
      setSelectedTarget(next.target)
    }
    window.addEventListener('popstate', onPopState)
    return () => window.removeEventListener('popstate', onPopState)
  }, [])

  const pushRoute = useCallback((nextTab: NavTab, nextTarget: string) => {
    const dest = routePath(nextTab, nextTarget)
    if (window.location.pathname !== dest) {
      window.history.pushState(null, '', dest)
    }
  }, [])

  const loadMeta = useCallback(
    async (silent = false) => {
      try {
        const m = await api.meta()
        setMeta(m)
        setCurrency((cur) => {
          const stored = localStorage.getItem('router_tel_currency')
          if (stored && m.currencies[stored]) return stored
          return m.currencies[cur] ? cur : m.currency || 'USD'
        })
        if (m.role === 'viewer') {
          setApiKeyFilter(m.scoped_api_key_id || '')
          setSelectedTarget('')
          setManageOpen(false)
          setTab((cur) => {
            if (cur === 'targets') {
              pushRoute('overview', '')
              return 'overview'
            }
            return cur
          })
        }
      } catch (ex) {
        if (!silent) {
          setErrMsg(ex instanceof Error ? ex.message : 'Failed to connect to telemetry server')
        }
      }
    },
    [pushRoute]
  )

  useEffect(() => {
    loadMeta(false)
  }, [loadMeta])

  const isAuthed = Boolean(meta && (!meta.auth_required || meta.authenticated))
  const isViewer = meta?.role === 'viewer'
  const scopedKeyId = meta?.scoped_api_key_id || ''
  const scopedKeyLabel = meta?.scoped_api_key_label || scopedKeyId
  const effectiveApiKeyFilter = isViewer ? scopedKeyId : apiKeyFilter

  // Fetch active tab data (with sequence guard so stale responses never overwrite newer state)
  const refreshTab = useCallback(
    async (silent = false) => {
      if (!isAuthed) return
      const seq = ++refreshSeqRef.current
      if (!silent) setErrMsg('')
      try {
        if (selectedTarget && !isViewer) {
          const d = await api.targetDetail(selectedTarget)
          if (seq !== refreshSeqRef.current) return
          setTargetDetail(d)
          setErrMsg('')
          return
        }
        if (tab === 'overview') {
          const d = await api.overview({ range, end: endMS, provider: providerFilter, api_key: effectiveApiKeyFilter })
          if (seq !== refreshSeqRef.current) return
          setOverview(d)
        } else if (tab === 'requests') {
          const d = await api.requests({
            range,
            end: endMS,
            status: statusFilter,
            q: search,
            model: modelFilter,
            provider: providerFilter,
            api_key: effectiveApiKeyFilter,
            min_latency_ms: slowOnly ? 30_000 : undefined,
            limit: 50,
            offset: reqOffset,
          })
          if (seq !== refreshSeqRef.current) return
          setRequests(d)
        } else if (tab === 'analytics') {
          const [d, c] = await Promise.all([
            api.analytics({
              range,
              end: endMS,
              group_by: groupBy,
              provider: providerFilter,
              api_key: effectiveApiKeyFilter,
            }),
            api.cache({
              range,
              end: endMS,
              provider: providerFilter,
              api_key: effectiveApiKeyFilter,
              limit: 25,
            }),
          ])
          if (seq !== refreshSeqRef.current) return
          setAnalytics(d)
          setCacheMetrics(c)
        } else if (tab === 'targets' && !isViewer) {
          const d = await api.targets()
          if (seq !== refreshSeqRef.current) return
          setTargets(d)
        }
        setErrMsg('')
      } catch (ex) {
        if (seq !== refreshSeqRef.current) return
        if (!silent) {
          setErrMsg(ex instanceof Error ? ex.message : 'Request failed')
        }
      }
    },
    [
      isAuthed,
      isViewer,
      selectedTarget,
      tab,
      range,
      endMS,
      providerFilter,
      effectiveApiKeyFilter,
      statusFilter,
      search,
      modelFilter,
      slowOnly,
      reqOffset,
      groupBy,
    ]
  )

  useEffect(() => {
    refreshTab(false)
  }, [refreshTab])

  // Keep latest view state in refs so SSE and timers stay persistent across tab/filter changes
  const liveCtxRef = useRef({
    tab,
    selectedTarget,
    endMS,
    reqOffset,
    statusFilter,
    providerFilter,
    modelFilter,
    apiKeyFilter: effectiveApiKeyFilter,
    slowOnly,
    search,
    meta,
    refreshTab,
    loadMeta,
  })
  liveCtxRef.current = {
    tab,
    selectedTarget,
    endMS,
    reqOffset,
    statusFilter,
    providerFilter,
    modelFilter,
    apiKeyFilter: effectiveApiKeyFilter,
    slowOnly,
    search,
    meta,
    refreshTab,
    loadMeta,
  }

  const scheduleLiveRefresh = useCallback(() => {
    const run = () => {
      if (debounceTimerRef.current !== null) {
        window.clearTimeout(debounceTimerRef.current)
        debounceTimerRef.current = null
      }
      if (maxWaitTimerRef.current !== null) {
        window.clearTimeout(maxWaitTimerRef.current)
        maxWaitTimerRef.current = null
      }
      if (document.visibilityState === 'hidden') {
        hiddenStaleRef.current = true
        return
      }
      const ctx = liveCtxRef.current
      if (ctx.endMS) return
      if (ctx.tab === 'requests' && !ctx.selectedTarget && ctx.reqOffset > 0) return
      ctx.refreshTab(true)
      if (metaStaleRef.current) {
        metaStaleRef.current = false
        ctx.loadMeta(true)
      }
    }
    if (debounceTimerRef.current !== null) {
      window.clearTimeout(debounceTimerRef.current)
    }
    debounceTimerRef.current = window.setTimeout(run, 250)
    if (maxWaitTimerRef.current === null) {
      maxWaitTimerRef.current = window.setTimeout(run, 1000)
    }
  }, [])

  // Live SSE stream: real-time RPM/TPM + instant request updates + coalesced view refresh
  useEffect(() => {
    if (!isAuthed) return
    if (!liveEnabled) {
      setStreamState('paused')
      return
    }
    setStreamState('reconnecting')
    let hadDisconnect = false
    const es = new EventSource('/api/stream')

    es.onopen = () => {
      setStreamState('live')
      if (hadDisconnect) {
        hadDisconnect = false
        liveCtxRef.current.refreshTab(true)
        liveCtxRef.current.loadMeta(true)
      }
    }

    es.onerror = () => {
      hadDisconnect = true
      setStreamState('reconnecting')
    }

    es.addEventListener('live', (ev) => {
      try {
        const d = JSON.parse((ev as MessageEvent).data)
        setLiveStats({ rpm: d.rpm || 0, tpm: d.tpm || 0 })
      } catch {
        // ignore
      }
    })

    es.addEventListener('request', (ev) => {
      try {
        const item = JSON.parse((ev as MessageEvent).data) as RequestItem
        const ctx = liveCtxRef.current
        const filters = ctx.meta?.filters
        if (filters) {
          if (
            (item.model && !filters.models.includes(item.model)) ||
            (item.provider && !filters.providers.includes(item.provider)) ||
            (item.api_key_id && !filters.api_keys.some((k) => k.id === item.api_key_id))
          ) {
            metaStaleRef.current = true
          }
        }
        if (
          ctx.tab === 'requests' &&
          !ctx.selectedTarget &&
          !ctx.endMS &&
          ctx.reqOffset === 0 &&
          matchesRequestFilters(item, ctx)
        ) {
          setRequests((prev) => {
            if (!prev || prev.items.some((x) => x.id === item.id)) return prev
            const isErr = item.status >= 400
            return {
              ...prev,
              total: prev.total + 1,
              success_count: prev.success_count + (isErr ? 0 : 1),
              error_count: prev.error_count + (isErr ? 1 : 0),
              items: [item, ...prev.items].slice(0, prev.limit || 50),
            }
          })
        }
        scheduleLiveRefresh()
      } catch {
        // ignore
      }
    })

    return () => {
      es.close()
      if (debounceTimerRef.current !== null) {
        window.clearTimeout(debounceTimerRef.current)
        debounceTimerRef.current = null
      }
      if (maxWaitTimerRef.current !== null) {
        window.clearTimeout(maxWaitTimerRef.current)
        maxWaitTimerRef.current = null
      }
    }
  }, [isAuthed, liveEnabled, scheduleLiveRefresh])

  // Gentle periodic refresh (targets/health/routes/rolling windows) + tab-visibility catch-up
  useEffect(() => {
    if (!isAuthed || !liveEnabled) return
    const timer = window.setInterval(() => {
      if (document.visibilityState === 'hidden') return
      const ctx = liveCtxRef.current
      if (ctx.endMS) return
      if (ctx.tab === 'requests' && !ctx.selectedTarget && ctx.reqOffset > 0) return
      ctx.refreshTab(true)
    }, 15_000)

    const onVisibility = () => {
      if (document.visibilityState !== 'visible') return
      const ctx = liveCtxRef.current
      if (ctx.endMS) return
      if (ctx.tab === 'requests' && !ctx.selectedTarget && ctx.reqOffset > 0) return
      hiddenStaleRef.current = false
      ctx.refreshTab(true)
      if (metaStaleRef.current) {
        metaStaleRef.current = false
        ctx.loadMeta(true)
      }
    }
    document.addEventListener('visibilitychange', onVisibility)

    return () => {
      window.clearInterval(timer)
      document.removeEventListener('visibilitychange', onVisibility)
    }
  }, [isAuthed, liveEnabled])

  const handleToggleLive = () => {
    setLiveEnabled((prev) => {
      const next = !prev
      if (next) {
        liveCtxRef.current.refreshTab(true)
        liveCtxRef.current.loadMeta(true)
      }
      return next
    })
  }

  if (!meta) {
    return (
      <div className="page-wrap">
        <div className="empty-state">{errMsg || 'Loading telemetry console…'}</div>
      </div>
    )
  }

  if (meta.auth_required && !meta.authenticated) {
    return <LoginGate onSuccess={loadMeta} viewerLoginEnabled={meta.viewer_login_enabled} />
  }

  const curInfo = meta.currencies[currency] || { code: 'USD', symbol: '$', rate: 1 }
  const providers = meta.filters?.providers || []
  const models = meta.filters?.models || []
  const apiKeys = isViewer
    ? scopedKeyId
      ? [{ id: scopedKeyId, label: scopedKeyLabel }]
      : []
    : meta.filters?.api_keys || []

  const handleApiKeyFilter = (v: string) => {
    if (isViewer) return
    setApiKeyFilter(v)
  }

  const stepPeriod = (dir: -1 | 1) => {
    const days = range === '24h' ? 1 : range === '30d' ? 30 : range === '90d' ? 90 : 7
    const delta = days * 86_400_000 * dir
    const base = endMS || Date.now()
    const next = base + delta
    if (next >= Date.now() - 30_000) {
      setEndMS(undefined)
    } else {
      setEndMS(next)
    }
  }

  const handleNavigate = (next: NavTab) => {
    if (isViewer && next === 'targets') return
    setSelectedTarget('')
    setTab(next)
    pushRoute(next, '')
  }

  const openTargetDetail = (id: string) => {
    if (isViewer) return
    setTab('targets')
    setSelectedTarget(id)
    pushRoute('targets', id)
  }

  const renderHero = () => {
    if (selectedTarget) {
      return null
    }
    if (tab === 'overview') {
      const d = overview?.summary.requests_delta_pct || 0
      const hasTraffic = (overview?.summary.requests || 0) > 0
      const dirWord = !hasTraffic
        ? 'Waiting for'
        : Math.abs(d) < 0.05
        ? 'Traffic is steady'
        : d > 0
        ? 'Traffic is up'
        : 'Traffic is down'
      const subWord = !hasTraffic
        ? 'your first request.'
        : Math.abs(d) < 0.05
        ? `this ${range === '24h' ? 'day' : range === '7d' ? 'week' : 'period'}.`
        : `${Math.abs(d).toFixed(1)}% this ${range === '24h' ? 'day' : range === '7d' ? 'week' : 'period'}.`
      return (
        <h1 className="hero-title">
          {dirWord}
          <br />
          <span className="hero-sub">{subWord}</span>
        </h1>
      )
    }
    if (tab === 'requests') {
      const tot = (requests?.success_count || 0) + (requests?.error_count || 0)
      const errs = requests?.error_count || 0
      return (
        <h1 className="hero-title">
          {fmtInt(tot)} requests
          <br />
          <span className="hero-sub">{fmtInt(errs)} of them failed.</span>
        </h1>
      )
    }
    if (tab === 'analytics') {
      return (
        <h1 className="hero-title">
          Who used what,
          <br />
          <span className="hero-sub">how fast, at what cost.</span>
        </h1>
      )
    }
    const tot = targets?.total || 0
    const attn = targets?.need_attention || 0
    return (
      <h1 className="hero-title">
        {tot} {tot === 1 ? 'target' : 'targets'}
        <br />
        <span className="hero-sub">
          {attn > 0 ? `${attn} need you.` : 'all systems nominal.'}
        </span>
      </h1>
    )
  }

  const activePeriod =
    tab === 'overview'
      ? overview?.period
      : tab === 'requests'
      ? requests?.period
      : tab === 'analytics'
      ? analytics?.period
      : undefined

  return (
    <Shell
      P={P}
      theme={theme}
      onToggleTheme={() => setTheme((t) => (t === 'dark' ? 'light' : 'dark'))}
      tab={tab}
      onNavigate={handleNavigate}
      hero={renderHero()}
      period={selectedTarget ? undefined : activePeriod}
      range={range}
      onRangeChange={(r) => {
        setRange(r)
        setEndMS(undefined)
        setReqOffset(0)
      }}
      endMS={endMS}
      onStepPeriod={stepPeriod}
      dailyStrip={overview?.daily_strip || []}
      showPeriodStrip={!selectedTarget && tab !== 'targets'}
      showRangePicker={!selectedTarget && tab !== 'targets'}
      currency={currency}
      currencies={meta.currencies}
      onCurrencyChange={setCurrency}
      authRequired={meta.auth_required}
      onLogout={async () => {
        await api.logout()
        setManageOpen(false)
        setApiKeyFilter('')
        loadMeta()
      }}
      isViewer={isViewer}
      viewerLabel={scopedKeyLabel}
      onOpenManage={isViewer ? undefined : () => setManageOpen(true)}
      liveState={liveEnabled ? streamState : 'paused'}
      onToggleLive={handleToggleLive}
      exportParams={{
        provider: providerFilter,
        api_key: effectiveApiKeyFilter,
        model: tab === 'requests' ? modelFilter : undefined,
        status: tab === 'requests' ? statusFilter : undefined,
      }}
    >
      {errMsg && (
        <div className="alert-stack">
          <div className="alert-row">
            <span className="mono status-err">{errMsg}</span>
            <button className="link-action" onClick={() => refreshTab(false)}>
              RETRY
            </button>
          </div>
        </div>
      )}

      {selectedTarget && targetDetail ? (
        <TargetDetailPage
          P={P}
          data={targetDetail}
          currencySymbol={curInfo.symbol}
          currencyRate={curInfo.rate}
          onBack={() => {
            setSelectedTarget('')
            setTab('targets')
            pushRoute('targets', '')
          }}
          onUpdated={setTargetDetail}
        />
      ) : tab === 'overview' && overview ? (
        <OverviewPage
          P={P}
          data={overview}
          liveOverride={liveStats}
          range={range}
          onRangeChange={(r) => {
            setRange(r)
            setEndMS(undefined)
          }}
          currencySymbol={curInfo.symbol}
          currencyRate={curInfo.rate}
          providerFilter={providerFilter}
          apiKeyFilter={effectiveApiKeyFilter}
          providers={providers}
          apiKeys={apiKeys}
          onProviderFilter={setProviderFilter}
          onApiKeyFilter={handleApiKeyFilter}
          onOpenRequests={(st) => {
            if (st) setStatusFilter(st)
            setReqOffset(0)
            handleNavigate('requests')
          }}
          onOpenAnalytics={() => handleNavigate('analytics')}
          onOpenTargets={() => handleNavigate('targets')}
          onOpenTargetDetail={openTargetDetail}
        />
      ) : tab === 'requests' && requests ? (
        <RequestsPage
          P={P}
          data={requests}
          statusFilter={statusFilter}
          search={search}
          modelFilter={modelFilter}
          providerFilter={providerFilter}
          apiKeyFilter={effectiveApiKeyFilter}
          slowOnly={slowOnly}
          models={models}
          providers={providers}
          apiKeys={apiKeys}
          currencySymbol={curInfo.symbol}
          currencyRate={curInfo.rate}
          onStatusFilter={(v) => {
            setStatusFilter(v)
            setReqOffset(0)
          }}
          onSearch={(v) => {
            setSearch(v)
            setReqOffset(0)
          }}
          onModelFilter={(v) => {
            setModelFilter(v)
            setReqOffset(0)
          }}
          onProviderFilter={(v) => {
            setProviderFilter(v)
            setReqOffset(0)
          }}
          onApiKeyFilter={(v) => {
            if (isViewer) return
            setApiKeyFilter(v)
            setReqOffset(0)
          }}
          onToggleSlow={() => {
            setSlowOnly((s) => !s)
            setReqOffset(0)
          }}
          onResetFilters={() => {
            setStatusFilter('all')
            setSearch('')
            setModelFilter('')
            setProviderFilter('')
            setApiKeyFilter(isViewer ? scopedKeyId : '')
            setSlowOnly(false)
            setReqOffset(0)
          }}
          onPageChange={setReqOffset}
        />
      ) : tab === 'analytics' && analytics ? (
        <AnalyticsPage
          P={P}
          data={analytics}
          cache={cacheMetrics}
          groupBy={groupBy}
          onGroupByChange={setGroupBy}
          providerFilter={providerFilter}
          apiKeyFilter={effectiveApiKeyFilter}
          providers={providers}
          apiKeys={apiKeys}
          onProviderFilter={setProviderFilter}
          onApiKeyFilter={handleApiKeyFilter}
          currencySymbol={curInfo.symbol}
          currencyRate={curInfo.rate}
          onOpenErrorLogs={() => {
            setStatusFilter('errors')
            setReqOffset(0)
            handleNavigate('requests')
          }}
        />
      ) : tab === 'targets' && targets && !isViewer ? (
        <TargetsPage
          P={P}
          data={targets}
          currencySymbol={curInfo.symbol}
          currencyRate={curInfo.rate}
          onSelectTarget={openTargetDetail}
          onRefreshed={setTargets}
        />
      ) : (
        <div className="empty-state">Loading…</div>
      )}

      <ManageDrawer
        open={manageOpen && !isViewer}
        onClose={() => setManageOpen(false)}
        onPricingChanged={() => refreshTab(false)}
      />
    </Shell>
  )
}
