import React, { useState } from 'react'
import { api, type TargetSummary, type TargetsResponse } from '../lib/api'
import { Palette, fmtCompact, fmtMoney } from '../lib/dotmatrix'
import { ReadoutCard } from '../components/DotMatrix'

interface TargetsPageProps {
  P: Palette
  data: TargetsResponse
  currencySymbol: string
  currencyRate: number
  onSelectTarget: (id: string) => void
  onRefreshed: (next: TargetsResponse) => void
}

function fmtResetETA(resetAt?: number): string {
  if (!resetAt) return ''
  const diffMS = resetAt - Date.now()
  if (diffMS <= 0) return 'RESETS SOON'
  const hrs = Math.floor(diffMS / 3_600_000)
  if (hrs >= 24) {
    const d = Math.floor(hrs / 24)
    const remH = hrs % 24
    return `RESETS ${d}D ${remH}H`
  }
  if (hrs >= 1) return `RESETS ${hrs}H`
  const mins = Math.max(1, Math.round(diffMS / 60_000))
  return `RESETS ${mins}M`
}

function targetDisplay(t: TargetSummary, sym: string, rate: number): {
  text: string
  meta: string
  sub: string
  alert: boolean
  meters?: number[]
} {
  if (t.disabled) {
    return { text: '----', meta: 'DISABLED', sub: 'DISABLED', alert: false }
  }
  if (t.status === 'auth_required') {
    return { text: '401', meta: 'NO QUOTA', sub: 'AUTH REQUIRED', alert: true }
  }
  if (t.status === 'unavailable') {
    return { text: '503', meta: 'OFFLINE', sub: 'UNREACHABLE', alert: true }
  }
  if (t.remaining_pct !== undefined) {
    const pct = Math.max(0, Math.min(100, t.remaining_pct))
    const meters = [pct]
    if (t.secondary_pct !== undefined) meters.push(t.secondary_pct)
    const meta = [t.secondary_kind, t.window_kind].filter(Boolean).join(' / ').toUpperCase() || 'QUOTA'
    const sub = t.eta_hours !== undefined && pct <= t.alert_below_pct
      ? `RUNS OUT ~${Math.round(t.eta_hours)}H`
      : fmtResetETA(t.reset_at) || t.status_detail || `${t.window_kind.toUpperCase()} · ${t.status.toUpperCase()}`
    return {
      text: `${Math.round(pct)}%`,
      meta,
      sub,
      alert: pct <= t.alert_below_pct || t.status === 'warning',
      meters,
    }
  }
  // Provider/account without numeric quota/budget yet: render cycle health & adapter detail cleanly
  const text =
    t.status === 'warning'
      ? 'WARN'
      : t.cycle_requests > 0
      ? `${t.cycle_success_rate.toFixed(0)}%`
      : 'OK'
  const meta =
    t.window_kind
      ? t.window_kind.toUpperCase()
      : t.enabled_routes > 0 && t.target_id === t.provider
      ? `${t.enabled_routes} ROUTES`
      : t.status.toUpperCase()
  const sub =
    t.cycle_requests > 0
      ? `${fmtCompact(t.cycle_requests)} REQ · ${fmtMoney(t.cycle_value_usd, sym, rate, true)}`
      : t.status_detail || `${(t.budget_window || 'WEEKLY').toUpperCase()} · IDLE`
  return {
    text,
    meta,
    sub,
    alert: t.status === 'degraded' || t.status === 'warning',
    meters: t.cycle_requests > 0 ? [t.cycle_success_rate] : undefined,
  }
}

export const TargetsPage: React.FC<TargetsPageProps> = ({
  P,
  data,
  currencySymbol,
  currencyRate,
  onSelectTarget,
  onRefreshed,
}) => {
  const [provFilter, setProvFilter] = useState('')
  const [refreshing, setRefreshing] = useState(false)
  const provNames = Object.keys(data.by_provider).sort()
  const filtered = provFilter
    ? data.targets.filter((t) => t.provider === provFilter)
    : data.targets

  const handleRefreshAll = async () => {
    setRefreshing(true)
    try {
      const next = await api.refreshTargets()
      onRefreshed(next)
    } finally {
      setRefreshing(false)
    }
  }

  return (
    <>
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', flexWrap: 'wrap', gap: 12, marginBottom: 18 }}>
        <button className="link-action" onClick={handleRefreshAll} disabled={refreshing}>
          {refreshing ? 'REFRESHING…' : 'REFRESH SNAPSHOTS'}
        </button>
        <div className="seg" role="group" aria-label="Filter targets by provider">
          <button className="segb" aria-pressed={provFilter === ''} onClick={() => setProvFilter('')}>
            ALL <span className="n">{data.total}</span>
          </button>
          {provNames.map((p) => (
            <button
              key={p}
              className="segb"
              aria-pressed={provFilter === p}
              onClick={() => setProvFilter(p)}
            >
              {p.toUpperCase()} <span className="n">{data.by_provider[p]}</span>
            </button>
          ))}
        </div>
      </div>

      {filtered.length === 0 ? (
        <div className="card">
          <div className="empty-state">
            No providers or targets discovered yet. Configure any [providers.&lt;name&gt;] table in router.toml.
          </div>
        </div>
      ) : (
        <div className="targets-grid">
          {filtered.map((t, idx) => {
            const disp = targetDisplay(t, currencySymbol, currencyRate)
            const isHeroSpan = idx === 0 && disp.alert && filtered.length >= 3
            const provUpper = t.provider.toUpperCase()
            const tierUpper = (t.tier || '').toUpperCase()
            const cardLabel =
              tierUpper && tierUpper !== provUpper
                ? `${provUpper} · ${tierUpper}`
                : `${provUpper} · POOL`
            return (
              <ReadoutCard
                key={t.target_id}
                P={P}
                span={isHeroSpan ? 2 : 1}
                label={cardLabel}
                meta={disp.meta}
                text={disp.text}
                title={t.label}
                sub={disp.sub}
                alert={disp.alert}
                meters={disp.meters}
                onClick={() => onSelectTarget(t.target_id)}
              />
            )
          })}
        </div>
      )}
    </>
  )
}
