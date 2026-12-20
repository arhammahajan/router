import React from 'react'
import type { AnalyticsResponse } from '../lib/api'
import {
  Palette,
  SERIES_KEYS,
  fmtCompact,
  fmtDuration,
  fmtInt,
  fmtMoney,
  fmtShortDate,
} from '../lib/dotmatrix'
import { DotBar, DotGridSVG, DotScatterPlot, TrafficHeatmap } from '../components/DotMatrix'

interface AnalyticsPageProps {
  P: Palette
  data: AnalyticsResponse
  groupBy: string
  onGroupByChange: (g: string) => void
  providerFilter: string
  apiKeyFilter: string
  providers: string[]
  apiKeys: { id: string; label: string }[]
  onProviderFilter: (v: string) => void
  onApiKeyFilter: (v: string) => void
  currencySymbol: string
  currencyRate: number
  onOpenErrorLogs: () => void
}

export const AnalyticsPage: React.FC<AnalyticsPageProps> = ({
  P,
  data,
  groupBy,
  onGroupByChange,
  providerFilter,
  apiKeyFilter,
  providers,
  apiKeys,
  onProviderFilter,
  onApiKeyFilter,
  currencySymbol,
  currencyRate,
  onOpenErrorLogs,
}) => {
  // 100-dot share strip across breakdown rows
  const shareDots: string[] = []
  data.breakdown.forEach((row, idx) => {
    const count = Math.round(row.share_pct)
    const color = P[SERIES_KEYS[idx % SERIES_KEYS.length]]
    for (let i = 0; i < count && shareDots.length < 100; i++) shareDots.push(color)
  })
  while (shareDots.length < 100) shareDots.push(P.off)

  const maxSpeed = Math.max(...data.speed_by_model.map((s) => Math.max(s.median_tps, s.prev_median_tps)), 100)
  const overallMedianTPS =
    data.speed_by_model.length > 0
      ? data.speed_by_model.reduce((a, b) => a + b.median_tps, 0) / data.speed_by_model.length
      : 0

  // Cache hit rate dot chart (rows = 12)
  const cacheRows = 12
  const cacheCols = Math.max(data.cache_series.points.length, 1)
  const cacheDots = new Array<string>(cacheCols * cacheRows).fill(P.off)
  data.cache_series.points.forEach((pt, ci) => {
    if (pt.requests <= 0) return
    const norm = Math.max(0, Math.min(1, pt.cache_pct / 100))
    const r = Math.max(0, Math.min(cacheRows - 1, cacheRows - 1 - Math.round(norm * (cacheRows - 1))))
    cacheDots[r * cacheCols + ci] = P.on
    for (let fill = r + 1; fill < cacheRows; fill++) {
      cacheDots[fill * cacheCols + ci] = P.dim
    }
  })

  const topErrCount = Math.max(data.errors_by_cause[0]?.count || 1, 1)
  const totalErrs = data.errors_by_cause.reduce((a, e) => a + e.count, 0)

  return (
    <>
      <div className="tb">
        <select className="filter-select" value={apiKeyFilter} onChange={(e) => onApiKeyFilter(e.target.value)} aria-label="Filter by API key">
          <option value="">ALL KEYS</option>
          {apiKeys.map((k) => (
            <option key={k.id} value={k.id}>
              KEY: {k.label}
            </option>
          ))}
        </select>
        <select className="filter-select" value={providerFilter} onChange={(e) => onProviderFilter(e.target.value)} aria-label="Filter by provider">
          <option value="">ALL PROVIDERS</option>
          {providers.map((p) => (
            <option key={p} value={p}>
              PROVIDER: {p}
            </option>
          ))}
        </select>
      </div>

      {/* {01} Breakdown */}
      <div className="sec-head">
        <h2 className="sec-title">
          <span className="num">{'{01}'}</span>
          Breakdown <span className="muted">by {groupBy.replace('_', ' ')}</span>
        </h2>
        <div className="seg" role="group" aria-label="Breakdown dimension">
          {[
            { id: 'model', label: 'MODEL' },
            { id: 'provider', label: 'PROVIDER' },
            { id: 'account', label: 'ACCOUNT' },
            { id: 'api_key', label: 'API KEY' },
          ].map((opt) => (
            <button
              key={opt.id}
              className="segb"
              aria-pressed={groupBy === opt.id}
              onClick={() => onGroupByChange(opt.id)}
            >
              {opt.label}
            </button>
          ))}
        </div>
      </div>

      <div className="card" style={{ overflowX: 'auto' }}>
        <div className="card-head" style={{ marginBottom: 10 }}>
          <span className="card-label">SHARE OF TOKENS</span>
          <span className="card-meta">100 DOTS = 100%</span>
        </div>
        <div style={{ marginBottom: 18 }}>
          <DotGridSVG cols={100} rows={1} dots={shareDots} gap={7} radius={2.4} ariaLabel="Token share strip" />
        </div>

        {data.breakdown.length === 0 ? (
          <div className="empty-state">No data in this window.</div>
        ) : (
          <table className="data-table">
            <thead>
              <tr>
                <th style={{ width: 32 }}>#</th>
                <th>{groupBy.replace('_', ' ').toUpperCase()}</th>
                <th>TOKENS</th>
                <th className="num">TOTAL</th>
                <th className="num">REQ</th>
                <th className="num">COST</th>
                <th className="num">CACHE</th>
                <th className="num">P50</th>
                <th className="num">SPEED</th>
                <th className="num">ERR</th>
              </tr>
            </thead>
            <tbody>
              {data.breakdown.map((row, idx) => {
                const col = P[SERIES_KEYS[idx % SERIES_KEYS.length]]
                return (
                  <tr key={row.key}>
                    <td className="mono" style={{ color: P.sub }}>
                      {String(idx + 1).padStart(2, '0')}
                    </td>
                    <td>
                      <div className="mono" style={{ fontWeight: 500 }}>
                        <span className="model-cell" title={row.key}>
                          <span className="model-cell-dot" style={{ background: col }} />
                          <span className="model-cell-name">{row.key}</span>
                        </span>
                      </div>
                      <div className="mono" style={{ fontSize: 10, color: P.sub, marginTop: 2, paddingLeft: 14 }}>
                        {row.sublabel} · {row.share_pct.toFixed(1)}%
                      </div>
                    </td>
                    <td style={{ minWidth: 150 }}>
                      <DotBar P={P} pct={row.share_pct} dots={30} color={col} />
                    </td>
                    <td className="mono num">{fmtCompact(row.tokens)}</td>
                    <td className="mono num">{fmtInt(row.requests)}</td>
                    <td className="mono num">{fmtMoney(row.cost_usd, currencySymbol, currencyRate)}</td>
                    <td className="mono num">{row.cache_pct.toFixed(1)}%</td>
                    <td className="mono num" style={{ color: P.sub }}>{fmtDuration(row.p50_ms)}</td>
                    <td className="mono num" style={{ color: P.sub }}>
                      {row.speed_tps > 0 ? `${row.speed_tps.toFixed(1)} t/s` : '—'}
                    </td>
                    <td className={`mono num ${row.errors > 0 ? 'status-err' : ''}`}>{fmtInt(row.errors)}</td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        )}
      </div>

      {/* {02} Latency and speed */}
      <div className="sec-head">
        <h2 className="sec-title">
          <span className="num">{'{02}'}</span>
          Latency <span className="muted">and speed</span>
        </h2>
      </div>

      <div className="grid-2">
        <DotScatterPlot
          P={P}
          points={data.scatter.points}
          models={data.scatter.models}
          p95TTFT={data.scatter.p95_ttft_ms}
          p95Total={data.scatter.p95_duration_ms}
        />

        <div className="card" style={{ display: 'flex', flexDirection: 'column', justifyContent: 'space-between' }}>
          <div>
            <div className="card-head">
              <span className="card-label">OUTPUT SPEED · MEDIAN T/S</span>
              <span className="card-meta">PREV ○ → CURRENT ●</span>
            </div>
            <div style={{ fontSize: 26, fontWeight: 400, margin: '4px 0 18px' }}>
              {overallMedianTPS > 0 ? `${overallMedianTPS.toFixed(1)} t/s` : '—'}
            </div>
            {data.speed_by_model.length === 0 ? (
              <div className="empty-state">No speed samples yet.</div>
            ) : (
              <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
                {data.speed_by_model.map((m) => {
                  const curX = Math.min(98, (m.median_tps / maxSpeed) * 100)
                  const prevX = Math.min(98, (m.prev_median_tps / maxSpeed) * 100)
                  return (
                    <div
                      key={m.model}
                      className="mono"
                      style={{
                        display: 'grid',
                        gridTemplateColumns: '140px 1fr 90px',
                        alignItems: 'center',
                        gap: 12,
                        fontSize: 11.5,
                      }}
                    >
                      <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                        {m.model}
                      </span>
                      <div style={{ position: 'relative', height: 14 }}>
                        <div
                          style={{
                            position: 'absolute',
                            top: 6,
                            left: 0,
                            right: 0,
                            height: 1,
                            borderTop: `1px dotted ${P.guide}`,
                          }}
                        />
                        {m.prev_median_tps > 0 && (
                          <div
                            style={{
                              position: 'absolute',
                              top: 3,
                              left: `${prevX}%`,
                              width: 7,
                              height: 7,
                              borderRadius: '50%',
                              border: `1.5px solid ${P.dim}`,
                              background: P.card,
                              transform: 'translateX(-50%)',
                            }}
                          />
                        )}
                        <div
                          style={{
                            position: 'absolute',
                            top: 3,
                            left: `${curX}%`,
                            width: 7,
                            height: 7,
                            borderRadius: '50%',
                            background: P.on,
                            transform: 'translateX(-50%)',
                          }}
                        />
                      </div>
                      <div style={{ textAlign: 'right' }}>
                        <div>{m.median_tps.toFixed(1)} t/s</div>
                        {m.prev_median_tps > 0 && (
                          <div style={{ fontSize: 10, color: P.sub }}>
                            {m.delta_tps >= 0 ? '+' : ''}
                            {m.delta_tps.toFixed(1)} VS PREV
                          </div>
                        )}
                      </div>
                    </div>
                  )
                })}
              </div>
            )}
          </div>
          <div className="mono" style={{ display: 'flex', justifyContent: 'space-between', fontSize: 10, color: P.sub, marginTop: 14, paddingLeft: 152, paddingRight: 102 }}>
            <span>0</span>
            <span>{Math.round(maxSpeed / 2)}</span>
            <span>{Math.round(maxSpeed)} T/S</span>
          </div>
        </div>
      </div>

      {/* {03} Cache, timing, errors */}
      <div className="sec-head">
        <h2 className="sec-title">
          <span className="num">{'{03}'}</span>
          Cache, <span className="muted">timing, errors</span>
        </h2>
      </div>

      <div className="grid-2" style={{ marginBottom: 14 }}>
        <div className="card" style={{ display: 'flex', flexDirection: 'column', justifyContent: 'space-between' }}>
          <div>
            <div className="card-head">
              <span className="card-label">CACHE HIT RATE</span>
              <span className="card-meta">{data.cache_series.bucket_hrs}-HOUR BUCKETS · 0–100%</span>
            </div>
            <div style={{ fontSize: 26, fontWeight: 400, margin: '4px 0 14px' }}>
              {data.cache_series.avg_pct.toFixed(1)}% avg
            </div>
            <DotGridSVG cols={cacheCols} rows={cacheRows} dots={cacheDots} gap={7} radius={2.2} ariaLabel="Cache hit rate over time" />
            {data.cache_series.points.length > 0 && (
              <div className="mono" style={{ display: 'flex', justifyContent: 'space-between', fontSize: 10, color: P.sub, marginTop: 6 }}>
                {[0, 0.25, 0.5, 0.75, 1].map((frac) => {
                  const idx = Math.min(data.cache_series.points.length - 1, Math.floor(frac * (data.cache_series.points.length - 1)))
                  return <span key={frac}>{fmtShortDate(data.cache_series.points[idx].ts)}</span>
                })}
              </div>
            )}
          </div>
          <div className="mono" style={{ display: 'flex', justifyContent: 'space-between', marginTop: 12, paddingTop: 10, borderTop: `1px solid ${P.rule}`, fontSize: 10.5, color: P.sub }}>
            <span>● CACHE HIT RATE</span>
            <span>
              {data.cache_series.low_ts > 0
                ? `Low point ${fmtShortDate(data.cache_series.low_ts)} · ${data.cache_series.low_pct.toFixed(1)}%`
                : 'No samples'}
            </span>
          </div>
        </div>

        <TrafficHeatmap
          P={P}
          peakLabel={data.traffic_heatmap.peak_label}
          maxCount={data.traffic_heatmap.max_count}
          days={data.traffic_heatmap.days}
          grid={data.traffic_heatmap.grid}
        />
      </div>

      {/* Errors by cause */}
      <div className="card">
        <div className="card-head" style={{ marginBottom: 16 }}>
          <span className="card-label">ERRORS BY CAUSE · {fmtInt(totalErrs)} TOTAL</span>
          <button className="link-action" onClick={onOpenErrorLogs}>
            OPEN IN LOGS →
          </button>
        </div>
        {data.errors_by_cause.length === 0 ? (
          <div className="empty-state">No errors in this period.</div>
        ) : (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
            {data.errors_by_cause.map((e, i) => (
              <div
                key={`${e.status}-${e.error_class}-${i}`}
                style={{
                  display: 'grid',
                  gridTemplateColumns: '48px 240px 1fr 56px',
                  alignItems: 'center',
                  gap: 14,
                }}
              >
                <span className="mono status-err" style={{ fontSize: 16 }}>
                  {e.status}
                </span>
                <div>
                  <div style={{ fontSize: 13.5, fontWeight: 500 }}>{e.detail}</div>
                  <div className="mono" style={{ fontSize: 10, color: P.sub, textTransform: 'uppercase', marginTop: 2 }}>
                    {e.top_context}
                  </div>
                </div>
                <DotBar P={P} pct={(e.count / topErrCount) * 100} dots={42} color={e.status === 429 ? P.on : P.accent} />
                <span className="mono" style={{ textAlign: 'right', fontSize: 13 }}>
                  {fmtInt(e.count)}
                </span>
              </div>
            ))}
          </div>
        )}
      </div>
    </>
  )
}
