import React, { useCallback, useEffect, useState } from 'react'
import {
  api,
  type AnalyticsResponse,
  type MetaResponse,
  type OverviewResponse,
  type RequestsResponse,
  type TargetDetailResponse,
  type TargetsResponse,
} from './lib/api'
import { fmtInt, getPalette } from './lib/dotmatrix'
import { Shell, type NavTab } from './components/Shell'
import { LoginGate } from './components/LoginGate'
import { ManageDrawer } from './components/ManageDrawer'
import { OverviewPage } from './pages/OverviewPage'
import { RequestsPage } from './pages/RequestsPage'
import { AnalyticsPage } from './pages/AnalyticsPage'
import { TargetsPage } from './pages/TargetsPage'
import { TargetDetailPage } from './pages/TargetDetailPage'

export const App: React.FC = () => {
  const [theme, setTheme] = useState<'dark' | 'light'>(() =>
    (localStorage.getItem('router_tel_theme') as 'dark' | 'light') || 'dark'
  )
  const [meta, setMeta] = useState<MetaResponse | null>(null)
  const [currency, setCurrency] = useState('USD')
  const [tab, setTab] = useState<NavTab>('overview')
  const [selectedTarget, setSelectedTarget] = useState<string>('')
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
  const [targets, setTargets] = useState<TargetsResponse | null>(null)
  const [targetDetail, setTargetDetail] = useState<TargetDetailResponse | null>(null)
  const [liveStats, setLiveStats] = useState<{ rpm: number; tpm: number } | undefined>(undefined)
  const [errMsg, setErrMsg] = useState('')

  const P = getPalette(theme)

  useEffect(() => {
    document.documentElement.setAttribute('data-theme', theme)
    localStorage.setItem('router_tel_theme', theme)
  }, [theme])

  const loadMeta = useCallback(async () => {
    try {
      const m = await api.meta()
      setMeta(m)
      setCurrency((cur) => (m.currencies[cur] ? cur : m.currency || 'USD'))
      if (m.role === 'viewer') {
        setApiKeyFilter(m.scoped_api_key_id || '')
        setSelectedTarget('')
        setManageOpen(false)
        setTab((cur) => (cur === 'targets' ? 'overview' : cur))
      }
    } catch (ex) {
      setErrMsg(ex instanceof Error ? ex.message : 'Failed to connect to telemetry server')
    }
  }, [])

  useEffect(() => {
    loadMeta()
  }, [loadMeta])

  // Live SSE connection when authenticated
  useEffect(() => {
    if (!meta || (meta.auth_required && !meta.authenticated)) return
    const es = new EventSource('/api/stream')
    es.addEventListener('live', (ev) => {
      try {
        const d = JSON.parse((ev as MessageEvent).data)
        setLiveStats({ rpm: d.rpm || 0, tpm: d.tpm || 0 })
      } catch {
        // ignore
      }
    })
    return () => es.close()
  }, [meta])

  const isViewer = meta?.role === 'viewer'
  const scopedKeyId = meta?.scoped_api_key_id || ''
  const scopedKeyLabel = meta?.scoped_api_key_label || scopedKeyId
  const effectiveApiKeyFilter = isViewer ? scopedKeyId : apiKeyFilter

  // Fetch active tab data
  const refreshTab = useCallback(async () => {
    if (!meta || (meta.auth_required && !meta.authenticated)) return
    setErrMsg('')
    try {
      if (selectedTarget && !isViewer) {
        const d = await api.targetDetail(selectedTarget)
        setTargetDetail(d)
        return
      }
      if (tab === 'overview') {
        setOverview(await api.overview({ range, end: endMS, provider: providerFilter, api_key: effectiveApiKeyFilter }))
      } else if (tab === 'requests') {
        setRequests(
          await api.requests({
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
        )
      } else if (tab === 'analytics') {
        setAnalytics(
          await api.analytics({
            range,
            end: endMS,
            group_by: groupBy,
            provider: providerFilter,
            api_key: effectiveApiKeyFilter,
          })
        )
      } else if (tab === 'targets' && !isViewer) {
        setTargets(await api.targets())
      }
    } catch (ex) {
      setErrMsg(ex instanceof Error ? ex.message : 'Request failed')
    }
  }, [
    meta,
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
  ])

  useEffect(() => {
    refreshTab()
  }, [refreshTab])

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
  }

  const openTargetDetail = (id: string) => {
    if (isViewer) return
    setTab('targets')
    setSelectedTarget(id)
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
            <button className="link-action" onClick={refreshTab}>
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
        onPricingChanged={refreshTab}
      />
    </Shell>
  )
}
