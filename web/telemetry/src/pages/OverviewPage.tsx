import React, { useState } from 'react'
import type { OverviewResponse } from '../lib/api'
import {
  Palette,
  SERIES_KEYS,
  fmtCompact,
  fmtDateRange,
  fmtDelta,
  fmtDuration,
  fmtDurationCompact,
  fmtInt,
  fmtMoney,
  fmtTimeHMS,
} from '../lib/dotmatrix'
import {
  ComparisonPanel,
  DotBar,
  HealthMatrix,
  ReadoutCard,
  StackedDotChart,
} from '../components/DotMatrix'

interface OverviewPageProps {
  P: Palette
  data: OverviewResponse
  liveOverride?: { rpm: number; tpm: number }
  range: string
  onRangeChange: (r: string) => void
  currencySymbol: string
  currencyRate: number
  providerFilter: string
  apiKeyFilter: string
  providers: string[]
  apiKeys: { id: string; label: string }[]
  onProviderFilter: (v: string) => void
  onApiKeyFilter: (v: string) => void
  onOpenRequests: (status?: string) => void
  onOpenAnalytics: () => void
  onOpenTargets: () => void
  onOpenTargetDetail: (id: string) => void
}

export const OverviewPage: React.FC<OverviewPageProps> = ({
  P,
  data,
  liveOverride,
  range,
  onRangeChange,
  currencySymbol,
  currencyRate,
  providerFilter,
  apiKeyFilter,
  providers,
  apiKeys,
  onProviderFilter,
  onApiKeyFilter,
  onOpenRequests,
  onOpenAnalytics,
  onOpenTargets,
  onOpenTargetDetail,
}) => {
  const [chartMode, setChartMode] = useState<'tokens' | 'requests' | 'cost'>('tokens')
  const s = data.summary
  const liveRPM = liveOverride ? liveOverride.rpm : s.live_rpm
  const liveTPM = liveOverride ? liveOverride.tpm : s.live_tpm

  const dayBars = data.daily_strip.map((d) => d.requests)
  const tokenBars = data.daily_strip.map((d) => d.tokens)
  const costBars = data.daily_strip.map((d) => d.cost_usd)
  const errTones = data.daily_strip
    .map((d) => (d.errors > 0 && d.errors / Math.max(d.requests, 1) > 0.05 ? 'a' : 'd'))
    .join('')

  const totalLabel =
    chartMode === 'tokens'
      ? fmtCompact(data.usage_series.total_tokens)
      : chartMode === 'requests'
      ? fmtInt(data.usage_series.total_requests)
      : fmtMoney(data.usage_series.total_cost_usd, currencySymbol, currencyRate)

  const peakLabel =
    chartMode === 'tokens'
      ? `PEAK ${fmtCompact(data.usage_series.peak_tokens)} / BUCKET`
      : chartMode === 'requests'
      ? `PEAK ${fmtInt(data.usage_series.peak_requests)} / BUCKET`
      : `PEAK ${fmtMoney(data.usage_series.peak_cost_usd, currencySymbol, currencyRate)} / BUCKET`

  const topTok = Math.max(data.top_models[0]?.tokens || 1, 1)
  const topProvReq = Math.max(data.providers_share[0]?.requests || 1, 1)

  const mix = data.token_mix
  const mixTotal = Math.max(mix.total, 1)
  const mixRows = [
    { label: 'CACHE READ', val: mix.cache_read, color: P.s1 },
    { label: 'UNCACHED', val: mix.uncached, color: P.s2 },
    { label: 'OUTPUT', val: mix.output, color: P.s3 },
    { label: 'REASONING', val: mix.reasoning, color: P.s4 },
    { label: 'CACHE WRITE', val: mix.cache_write, color: P.s5 },
  ]

  return (
    <>
      {/* Filter strip */}
      <div className="tb">
        <select
          className="filter-select"
          value={apiKeyFilter}
          onChange={(e) => onApiKeyFilter(e.target.value)}
          aria-label="Filter by API key"
        >
          <option value="">ALL KEYS ▾</option>
          {apiKeys.map((k) => (
            <option key={k.id} value={k.id}>
              KEY: {k.label}
            </option>
          ))}
        </select>
        <select
          className="filter-select"
          value={providerFilter}
          onChange={(e) => onProviderFilter(e.target.value)}
          aria-label="Filter by provider"
        >
          <option value="">ALL PROVIDERS ▾</option>
          {providers.map((p) => (
            <option key={p} value={p}>
              PROVIDER: {p}
            </option>
          ))}
        </select>
      </div>

      {/* Actionable alerts */}
      {data.alerts.length > 0 && (
        <div className="alert-stack">
          {data.alerts.slice(0, 3).map((al, i) => (
            <div className="alert-row" key={i}>
              <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
                <span className="alert-dot" />
                <div>
                  <div className="alert-title">{al.title}</div>
                  {al.detail && <div className="alert-detail">{al.detail}</div>}
                </div>
              </div>
              {al.target_id && (
                <button className="link-action" onClick={() => onOpenTargetDetail(al.target_id!)}>
                  {al.action || 'VIEW TARGET'}
                </button>
              )}
            </div>
          ))}
        </div>
      )}

      {/* Top KPI row: Requests comparison panel (2fr) + Success (1fr) + Tokens (1fr) */}
      <div className="kpi-grid-top">
        <ComparisonPanel
          P={P}
          deltaPct={s.requests_delta_pct}
          curTotal={s.requests}
          prevTotal={s.prev_requests}
          curLabel={fmtDateRange(data.period.start_ms, data.period.end_ms)}
          prevLabel={fmtDateRange(data.period.prev_start_ms, data.period.prev_end_ms)}
          curDays={data.daily_strip}
          prevDays={data.prev_daily_strip}
          range={range}
          onRangeChange={onRangeChange}
        />

        <ReadoutCard
          P={P}
          label="SUCCESS"
          meta={range.toUpperCase()}
          text={`${s.success_rate.toFixed(1)}%`}
          title="Success rate"
          sub={`${fmtInt(s.failed)} FAILED`}
          alert={s.success_rate < 95 && s.requests > 0}
          bars={dayBars}
          tones={errTones}
          onClick={() => onOpenRequests('errors')}
        />

        <ReadoutCard
          P={P}
          label="TOKENS"
          meta={fmtDelta(s.tokens_delta_pct)}
          text={fmtCompact(s.tokens)}
          title="Tokens processed"
          sub={`${fmtCompact(s.tokens_per_day)} / DAY`}
          bars={tokenBars}
          onClick={onOpenAnalytics}
        />
      </div>

      {/* Second KPI row: Spend, Cache, Latency, Live */}
      <div className="kpi-grid-4">
        <ReadoutCard
          P={P}
          label="SPEND"
          meta={fmtDelta(s.cost_delta_pct)}
          text={fmtMoney(s.cost_usd, currencySymbol, currencyRate, true)}
          title="At API list prices"
          sub={`${fmtMoney(s.cost_per_day, currencySymbol, currencyRate, true)} / DAY`}
          bars={costBars}
          onClick={onOpenAnalytics}
        />

        <ReadoutCard
          P={P}
          label="CACHE"
          meta={`${s.cache_delta_pt >= 0 ? '+' : ''}${s.cache_delta_pt.toFixed(1)} PT`}
          text={`${s.cache_hit_rate.toFixed(1)}%`}
          title="Input served from cache"
          sub={`${fmtCompact(s.cached_tokens)} TOKENS`}
          meters={[s.cache_hit_rate]}
          onClick={onOpenAnalytics}
        />

        <ReadoutCard
          P={P}
          label="LATENCY"
          meta="P95"
          text={fmtDurationCompact(s.latency_p95_ms)}
          title="End-to-end, p95"
          sub={`TTFT P95 ${fmtDuration(s.ttft_p95_ms)}`}
          bars={dayBars}
          onClick={onOpenAnalytics}
        />

        <ReadoutCard
          P={P}
          label="LIVE"
          meta="RPM"
          text={liveRPM < 10 ? liveRPM.toFixed(2) : Math.round(liveRPM).toString()}
          title="Requests per minute"
          sub={`TPM ${fmtCompact(liveTPM)}`}
          blinkDot
          bars={dayBars.slice(-10)}
          onClick={() => onOpenRequests('all')}
        />
      </div>

      {/* {01} Usage by model */}
      <div className="sec-head">
        <h2 className="sec-title">
          <span className="num">{'{01}'}</span>
          Usage <span className="muted">by model, over time</span>
        </h2>
        <div className="seg" role="group" aria-label="Usage chart metric">
          {(['tokens', 'requests', 'cost'] as const).map((m) => (
            <button key={m} className="segb" aria-pressed={chartMode === m} onClick={() => setChartMode(m)}>
              {m.toUpperCase()}
            </button>
          ))}
        </div>
      </div>

      <StackedDotChart
        P={P}
        mode={chartMode}
        series={data.usage_series.series}
        buckets={data.usage_series.buckets}
        totalLabel={totalLabel}
        peakLabel={peakLabel}
        currencySymbol={currencySymbol}
        currencyRate={currencyRate}
      />

      {/* {02} Health and where tokens went */}
      <div className="sec-head">
        <h2 className="sec-title">
          <span className="num">{'{02}'}</span>
          Health <span className="muted">and where tokens went</span>
        </h2>
      </div>

      <div className="grid-2">
        <HealthMatrix
          P={P}
          overallRate={data.health_matrix.overall_rate}
          rows={data.health_matrix.rows}
        />

        <div className="card" style={{ display: 'flex', flexDirection: 'column', justifyContent: 'space-between' }}>
          <div>
            <div className="card-head">
              <span className="card-label">TOKEN MIX</span>
              <span className="card-meta">5-PART NORMALIZED BREAKDOWN</span>
            </div>
            <div style={{ fontSize: 28, fontWeight: 400, margin: '4px 0 18px' }}>
              {fmtCompact(mix.total)}
            </div>
            <div style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
              {mixRows.map((row) => {
                const pct = (row.val / mixTotal) * 100
                return (
                  <div
                    key={row.label}
                    className="mono"
                    style={{
                      display: 'grid',
                      gridTemplateColumns: '96px 1fr 72px 54px',
                      alignItems: 'center',
                      gap: 12,
                      fontSize: 11.5,
                    }}
                  >
                    <span style={{ color: P.sub }}>{row.label}</span>
                    <DotBar P={P} pct={pct} dots={34} color={row.color} />
                    <span style={{ textAlign: 'right', color: P.ink }}>{fmtCompact(row.val)}</span>
                    <span style={{ textAlign: 'right', color: P.sub }}>{pct.toFixed(1)}%</span>
                  </div>
                )
              })}
            </div>
          </div>
        </div>
      </div>

      {/* {03} Models ranked by tokens */}
      <div className="sec-head">
        <h2 className="sec-title">
          <span className="num">{'{03}'}</span>
          Models <span className="muted">ranked by tokens</span>
        </h2>
        <button className="link-action" onClick={onOpenAnalytics}>
          OPEN ANALYTICS →
        </button>
      </div>

      <div className="card" style={{ marginBottom: 14, overflowX: 'auto' }}>
        {data.top_models.length === 0 ? (
          <div className="empty-state">No model traffic recorded in this period.</div>
        ) : (
          <table className="data-table">
            <thead>
              <tr>
                <th style={{ width: 34 }}>#</th>
                <th>MODEL</th>
                <th>PROVIDER</th>
                <th className="num">REQ</th>
                <th className="num">TOKENS</th>
                <th>SHARE OF TOP MODEL</th>
                <th className="num">CACHE</th>
                <th className="num">SPEED</th>
                <th className="num">COST</th>
              </tr>
            </thead>
            <tbody>
              {data.top_models.map((m, idx) => (
                <tr key={m.model}>
                  <td className="mono" style={{ color: P.sub }}>
                    {String(idx + 1).padStart(2, '0')}
                  </td>
                  <td className="mono" style={{ fontWeight: 500 }}>
                    <span
                      style={{
                        display: 'inline-block',
                        width: 6,
                        height: 6,
                        borderRadius: '50%',
                        background: P[SERIES_KEYS[idx % SERIES_KEYS.length]],
                        marginRight: 8,
                        verticalAlign: 'middle',
                      }}
                    />
                    {m.model}
                  </td>
                  <td className="mono" style={{ color: P.sub, fontSize: 11.5, textTransform: 'uppercase' }}>
                    {m.provider}
                  </td>
                  <td className="mono num">{fmtInt(m.requests)}</td>
                  <td className="mono num">{fmtCompact(m.tokens)}</td>
                  <td style={{ minWidth: 160 }}>
                    <DotBar
                      P={P}
                      pct={(m.tokens / topTok) * 100}
                      dots={32}
                      color={P[SERIES_KEYS[idx % SERIES_KEYS.length]]}
                    />
                  </td>
                  <td className="mono num">{m.cache_pct.toFixed(1)}%</td>
                  <td className="mono num" style={{ color: P.sub }}>
                    {m.speed_tps > 0 ? `${m.speed_tps.toFixed(1)} t/s` : '—'}
                  </td>
                  <td className="mono num">{fmtMoney(m.cost_usd, currencySymbol, currencyRate)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>

      {/* Bottom 2-col: Providers share + Recent failures */}
      <div className="grid-2">
        <div className="card">
          <div className="card-head" style={{ marginBottom: 16 }}>
            <span className="card-label">PROVIDERS · SHARE OF REQUESTS</span>
            <button className="link-action" onClick={onOpenTargets}>
              TARGETS →
            </button>
          </div>
          {data.providers_share.length === 0 ? (
            <div className="empty-state">No providers configured.</div>
          ) : (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
              {data.providers_share.map((p) => (
                <div
                  key={p.provider}
                  onClick={() => onOpenTargetDetail(p.provider)}
                  style={{
                    display: 'grid',
                    gridTemplateColumns: '140px 1fr 82px',
                    alignItems: 'center',
                    gap: 12,
                    cursor: 'pointer',
                  }}
                >
                  <div>
                    <div style={{ fontSize: 13.5, fontWeight: 500 }}>{p.provider}</div>
                    <div
                      className="mono"
                      style={{
                        fontSize: 10,
                        color: p.attention_count > 0 || p.status === 'unavailable' || p.status === 'auth_required' ? P.accent : P.sub,
                        textTransform: 'uppercase',
                        marginTop: 2,
                      }}
                    >
                      {p.status_detail}
                    </div>
                  </div>
                  <DotBar P={P} pct={p.requests > 0 ? (p.requests / topProvReq) * 100 : 0} dots={28} />
                  <div className="mono" style={{ textAlign: 'right' }}>
                    <div style={{ fontSize: 12.5 }}>{fmtInt(p.requests)}</div>
                    <div style={{ fontSize: 10, color: P.sub }}>
                      {p.requests > 0 ? `${p.success_rate.toFixed(1)}% OK` : '—'}
                    </div>
                  </div>
                </div>
              ))}
            </div>
          )}
        </div>

        <div className="card">
          <div className="card-head" style={{ marginBottom: 16 }}>
            <span className="card-label">RECENT FAILURES · {fmtInt(s.failed)} IN RANGE</span>
            <button className="link-action" onClick={() => onOpenRequests('errors')}>
              LOGS →
            </button>
          </div>
          {data.recent_failures.length === 0 ? (
            <div className="empty-state">Zero failures in this period.</div>
          ) : (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
              {data.recent_failures.slice(0, 6).map((f) => (
                <div
                  key={f.id}
                  style={{
                    display: 'grid',
                    gridTemplateColumns: '44px 1fr 78px',
                    alignItems: 'baseline',
                    gap: 10,
                  }}
                >
                  <span className="mono status-err" style={{ fontSize: 14 }}>
                    {f.status}
                  </span>
                  <div style={{ minWidth: 0 }}>
                    <div className="mono" style={{ fontSize: 12.5, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                      {f.model}
                    </div>
                    <div style={{ fontSize: 11.5, color: P.sub, marginTop: 2 }}>
                      {f.error_detail || f.error_class} · {f.provider}
                    </div>
                  </div>
                  <span className="mono" style={{ fontSize: 11, color: P.sub, textAlign: 'right' }}>
                    {fmtTimeHMS(f.ts)}
                  </span>
                </div>
              ))}
            </div>
          )}
        </div>
      </div>
    </>
  )
}
