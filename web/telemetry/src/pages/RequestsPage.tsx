import React, { useState } from 'react'
import type { RequestItem, RequestsResponse } from '../lib/api'
import {
  Palette,
  fmtCompact,
  fmtDuration,
  fmtInt,
  fmtMoney,
  fmtShortDate,
  fmtTimeHMS,
  localTZLabel,
} from '../lib/dotmatrix'
import { DotBar, RequestsHistogram } from '../components/DotMatrix'

interface RequestsPageProps {
  P: Palette
  data: RequestsResponse
  statusFilter: string
  search: string
  modelFilter: string
  providerFilter: string
  apiKeyFilter: string
  slowOnly: boolean
  models: string[]
  providers: string[]
  apiKeys: { id: string; label: string }[]
  currencySymbol: string
  currencyRate: number
  onStatusFilter: (v: string) => void
  onSearch: (v: string) => void
  onModelFilter: (v: string) => void
  onProviderFilter: (v: string) => void
  onApiKeyFilter: (v: string) => void
  onToggleSlow: () => void
  onResetFilters: () => void
  onPageChange: (offset: number) => void
}

export const RequestsPage: React.FC<RequestsPageProps> = ({
  P,
  data,
  statusFilter,
  search,
  modelFilter,
  providerFilter,
  apiKeyFilter,
  slowOnly,
  models,
  providers,
  apiKeys,
  currencySymbol,
  currencyRate,
  onStatusFilter,
  onSearch,
  onModelFilter,
  onProviderFilter,
  onApiKeyFilter,
  onToggleSlow,
  onResetFilters,
  onPageChange,
}) => {
  const [expandedID, setExpandedID] = useState<string>('')
  const [copiedID, setCopiedID] = useState<string>('')

  const copyMetadataJSON = (item: RequestItem) => {
    navigator.clipboard?.writeText(JSON.stringify(item, null, 2))
    setCopiedID(item.id)
    setTimeout(() => setCopiedID(''), 1500)
  }

  const from = data.total === 0 ? 0 : data.offset + 1
  const to = Math.min(data.offset + data.limit, data.total)
  const tzLabel = localTZLabel()
  const maxDurMS = Math.max(...data.items.map((i) => i.duration_ms || 0), 1000)

  return (
    <>
      {/* Filter Toolbar */}
      <div className="tb" style={{ gap: '10px 14px' }}>
        <div className="seg" role="group" aria-label="Status filter">
          <button
            className="segb"
            aria-pressed={statusFilter === 'all' || statusFilter === ''}
            onClick={() => onStatusFilter('all')}
          >
            ALL <span className="n">{fmtInt(data.success_count + data.error_count)}</span>
          </button>
          <button
            className="segb"
            aria-pressed={statusFilter === 'success'}
            onClick={() => onStatusFilter('success')}
          >
            SUCCESS <span className="n">{fmtInt(data.success_count)}</span>
          </button>
          <button
            className="segb"
            aria-pressed={statusFilter === 'errors'}
            onClick={() => onStatusFilter('errors')}
          >
            ERRORS <span className="n">{fmtInt(data.error_count)}</span>
          </button>
        </div>

        <input
          className="search-input"
          type="search"
          value={search}
          onChange={(e) => onSearch(e.target.value)}
          placeholder="SEARCH ID, MODEL, ERROR"
          aria-label="Search requests"
        />

        <select className="filter-select" value={modelFilter} onChange={(e) => onModelFilter(e.target.value)}>
          <option value="">+ MODEL</option>
          {models.map((m) => (
            <option key={m} value={m}>
              MODEL: {m}
            </option>
          ))}
        </select>

        <select className="filter-select" value={providerFilter} onChange={(e) => onProviderFilter(e.target.value)}>
          <option value="">+ PROVIDER</option>
          {providers.map((p) => (
            <option key={p} value={p}>
              PROVIDER: {p}
            </option>
          ))}
        </select>

        <select className="filter-select" value={apiKeyFilter} onChange={(e) => onApiKeyFilter(e.target.value)}>
          <option value="">+ API KEY</option>
          {apiKeys.map((k) => (
            <option key={k.id} value={k.id}>
              KEY: {k.label}
            </option>
          ))}
        </select>

        <button
          className={`link-action ${slowOnly ? '' : 'ghost'}`}
          onClick={onToggleSlow}
        >
          {slowOnly ? '✓ LATENCY > 30S' : '+ LATENCY > 30S'}
        </button>

        {(statusFilter !== 'all' || search || modelFilter || providerFilter || apiKeyFilter || slowOnly) && (
          <button className="link-action ghost" onClick={onResetFilters}>
            × RESET
          </button>
        )}
      </div>

      {/* Histogram */}
      <RequestsHistogram
        P={P}
        buckets={data.histogram}
        total={data.total}
        successCount={data.success_count}
        errorCount={data.error_count}
      />

      {/* Request Log Table */}
      <div className="card" style={{ padding: '16px 0 8px', overflowX: 'auto' }}>
        <div
          className="card-head"
          style={{ padding: '0 20px 12px', borderBottom: `1px solid ${P.rule}` }}
        >
          <span className="card-label">REQUEST LOG · METADATA ONLY · CLICK A ROW FOR DETAIL</span>
          <span className="card-meta">NEWEST FIRST · {tzLabel}</span>
        </div>

        {data.items.length === 0 ? (
          <div className="empty-state">No requests match the current filters.</div>
        ) : (
          <table className="data-table compact">
            <thead>
              <tr>
                <th style={{ paddingLeft: 18 }}>TIME</th>
                <th>CODE</th>
                <th>MODEL</th>
                <th>PROVIDER</th>
                <th>ROUTE</th>
                <th>LATENCY · TTFT+GEN</th>
                <th className="num">SPEED</th>
                <th className="num">TOKENS</th>
                <th className="num">CACHE</th>
                <th className="num" style={{ paddingRight: 18 }}>COST</th>
              </tr>
            </thead>
            <tbody>
              {data.items.map((item) => {
                const isErr = item.status >= 400
                const isOpen = expandedID === item.id
                const durPct = item.duration_ms > 0 ? Math.max(12, Math.min(100, (item.duration_ms / maxDurMS) * 100)) : 0
                const ttftPct = item.ttft_ms > 0 && item.duration_ms > 0 ? Math.min(durPct, (item.ttft_ms / maxDurMS) * 100) : 0
                return (
                  <React.Fragment key={item.id}>
                    <tr
                      className="clickable"
                      onClick={() => setExpandedID(isOpen ? '' : item.id)}
                      style={isOpen ? { background: P.hover } : undefined}
                    >
                      <td className="mono" style={{ paddingLeft: 18, whiteSpace: 'nowrap' }}>
                        <div>{fmtTimeHMS(item.ts)}</div>
                        <div style={{ fontSize: 10, color: P.sub }}>{fmtShortDate(item.ts)}</div>
                      </td>
                      <td className={`mono ${isErr ? 'status-err' : 'status-ok'}`} style={{ fontSize: 13.5, whiteSpace: 'nowrap' }}>
                        {item.status}
                      </td>
                      <td style={{ maxWidth: 165 }}>
                        <div
                          className="mono"
                          title={item.model || item.requested_model}
                          style={{ fontWeight: 500, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                        >
                          {item.model || item.requested_model || '—'}
                        </div>
                        <div
                          className="mono"
                          style={{
                            fontSize: 10,
                            color: isErr ? P.accent : P.sub,
                            textTransform: 'uppercase',
                            marginTop: 2,
                            overflow: 'hidden',
                            textOverflow: 'ellipsis',
                            whiteSpace: 'nowrap',
                          }}
                        >
                          {isErr
                            ? item.error_detail || item.error_class
                            : [item.effort, item.service_tier, item.stream ? 'stream' : 'sync'].filter(Boolean).join(' · ')}
                        </div>
                      </td>
                      <td className="mono" style={{ fontSize: 11.5, maxWidth: 110 }}>
                        <div style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{item.provider || 'router'}</div>
                        {item.account_id && item.account_id !== item.provider && (
                          <div style={{ fontSize: 10, color: P.sub, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                            {item.account_id}
                          </div>
                        )}
                      </td>
                      <td className="mono" style={{ fontSize: 11, color: P.sub, whiteSpace: 'nowrap' }}>
                        <div style={{ color: P.ink, textTransform: 'uppercase' }}>
                          {!item.upstream || item.ingress === item.upstream ? item.ingress : `${item.ingress} → ${item.upstream}`}
                        </div>
                        <div style={{ fontSize: 10 }}>{item.endpoint || '—'}</div>
                      </td>
                      <td className="mono" style={{ minWidth: 112, whiteSpace: 'nowrap' }}>
                        <div style={{ fontSize: 11.5 }}>
                          {fmtDuration(item.duration_ms)}{' '}
                          {item.ttft_ms > 0 && (
                            <span style={{ fontSize: 10, color: P.sub }}>TTFT {fmtDuration(item.ttft_ms)}</span>
                          )}
                        </div>
                        <div style={{ marginTop: 4 }}>
                          <DotBar
                            P={P}
                            pct={isErr ? Math.max(18, durPct) : durPct}
                            leadPct={isErr ? undefined : ttftPct}
                            leadColor={P.dim}
                            dots={14}
                            color={isErr ? P.accent : P.on}
                          />
                        </div>
                      </td>
                      <td className="mono num" style={{ color: P.sub }}>
                        {item.output_tps > 0 ? `${item.output_tps.toFixed(1)} t/s` : '—'}
                      </td>
                      <td className="mono num">
                        <div>{item.total_tokens > 0 ? fmtCompact(item.total_tokens) : '—'}</div>
                        {item.total_tokens > 0 && (
                          <div style={{ fontSize: 10, color: P.sub }}>
                            ↑{fmtCompact(item.input_tokens)} ↓{fmtCompact(item.output_tokens + item.reasoning_tokens)}
                          </div>
                        )}
                      </td>
                      <td className="mono num">
                        {item.input_tokens > 0 ? `${item.cache_pct.toFixed(1)}%` : '—'}
                      </td>
                      <td className="mono num" style={{ paddingRight: 18 }}>
                        {fmtMoney(item.cost_usd, currencySymbol, currencyRate)}
                      </td>
                    </tr>

                    {isOpen && (
                      <tr>
                        <td colSpan={10} style={{ padding: 0 }}>
                          <div className="req-drawer">
                            <div>
                              <div className="drawer-title">{'{A} REQUEST METADATA'}</div>
                              <div className="drawer-kv"><span className="drawer-k">ID</span><span className="drawer-v">{item.id}</span></div>
                              <div className="drawer-kv"><span className="drawer-k">ENDPOINT</span><span className="drawer-v">{item.endpoint || item.ingress}</span></div>
                              <div className="drawer-kv"><span className="drawer-k">DIALECT</span><span className="drawer-v">{item.upstream ? `${item.ingress} → ${item.upstream}` : item.ingress}</span></div>
                              <div className="drawer-kv"><span className="drawer-k">API KEY</span><span className="drawer-v">{item.api_key_label || 'anonymous'} ({item.api_key_id || 'none'})</span></div>
                              <div className="drawer-kv"><span className="drawer-k">CLIENT</span><span className="drawer-v">{item.client_name || '—'}</span></div>
                              <div className="drawer-kv">
                                <span className="drawer-k">PROVIDER</span>
                                <span className="drawer-v">
                                  {item.provider_kind && item.provider_kind !== item.provider
                                    ? `${item.provider} (${item.provider_kind})`
                                    : item.provider || 'router (not sent upstream)'}
                                </span>
                              </div>
                              {item.requested_model && (
                                <div className="drawer-kv"><span className="drawer-k">ALIAS FROM</span><span className="drawer-v">{item.requested_model}</span></div>
                              )}
                            </div>

                            <div>
                              <div className="drawer-title">{'{B} TIMING · ' + fmtDuration(item.duration_ms) + ' TOTAL'}</div>
                              <div className="drawer-kv"><span className="drawer-k">ROUTING</span><span className="drawer-v">{fmtDuration(item.routing_ms)}</span></div>
                              <div className="drawer-kv"><span className="drawer-k">CONNECT / TLS</span><span className="drawer-v">{fmtDuration(item.connect_ms)}</span></div>
                              <div className="drawer-kv"><span className="drawer-k">FIRST TOKEN</span><span className="drawer-v">{item.ttft_ms > 0 ? fmtDuration(item.ttft_ms) : '—'}</span></div>
                              <div className="drawer-kv"><span className="drawer-k">GENERATION</span><span className="drawer-v">{fmtDuration(item.generation_ms)}</span></div>
                              <div className="drawer-kv"><span className="drawer-k">RETRIES</span><span className="drawer-v">{item.retries || 0}</span></div>
                            </div>

                            <div>
                              <div className="drawer-title">
                                {'{C} TOKENS · ' + fmtMoney(item.cost_usd, currencySymbol, currencyRate)}
                              </div>
                              <div className="drawer-kv"><span className="drawer-k">INPUT TOTAL</span><span className="drawer-v">{fmtInt(item.input_tokens)}</span></div>
                              <div className="drawer-kv"><span className="drawer-k">CACHE READ</span><span className="drawer-v">{fmtInt(item.cache_read_tokens)}</span></div>
                              <div className="drawer-kv"><span className="drawer-k">UNCACHED</span><span className="drawer-v">{fmtInt(item.uncached_tokens)}</span></div>
                              <div className="drawer-kv"><span className="drawer-k">CACHE WRITE</span><span className="drawer-v">{fmtInt(item.cache_write_tokens)}</span></div>
                              <div className="drawer-kv"><span className="drawer-k">OUTPUT</span><span className="drawer-v">{fmtInt(item.output_tokens)}</span></div>
                              <div className="drawer-kv"><span className="drawer-k">REASONING</span><span className="drawer-v">{fmtInt(item.reasoning_tokens)}</span></div>
                              <div style={{ marginTop: 12, display: 'flex', justifyContent: 'flex-end' }}>
                                <button className="link-action" onClick={() => copyMetadataJSON(item)}>
                                  {copiedID === item.id ? 'COPIED METADATA JSON' : 'COPY METADATA JSON'}
                                </button>
                              </div>
                            </div>
                          </div>
                        </td>
                      </tr>
                    )}
                  </React.Fragment>
                )
              })}
            </tbody>
          </table>
        )}

        {/* Pagination */}
        <div
          className="mono"
          style={{
            display: 'flex',
            justifyContent: 'space-between',
            alignItems: 'center',
            padding: '14px 20px 6px',
            borderTop: `1px solid ${P.rule}`,
            fontSize: 11,
            color: P.sub,
          }}
        >
          <span>
            {from}–{to} OF {fmtInt(data.total)}
          </span>
          <div style={{ display: 'flex', gap: 18 }}>
            <button
              className="link-action ghost"
              disabled={data.offset <= 0}
              onClick={() => onPageChange(Math.max(0, data.offset - data.limit))}
            >
              ← NEWER
            </button>
            <button
              className="link-action ghost"
              disabled={data.offset + data.limit >= data.total}
              onClick={() => onPageChange(data.offset + data.limit)}
            >
              OLDER →
            </button>
          </div>
        </div>
      </div>
    </>
  )
}
