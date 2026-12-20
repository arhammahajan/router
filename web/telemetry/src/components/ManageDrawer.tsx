import React, { useCallback, useEffect, useMemo, useState } from 'react'
import {
  api,
  type PricingEntry,
  type PricingResponse,
  type SystemDBResponse,
} from '../lib/api'
import { fmtInt } from '../lib/dotmatrix'

interface ManageDrawerProps {
  open: boolean
  onClose: () => void
  onPricingChanged: () => void
}

type DrawerTab = 'pricing' | 'database'

function normalizeTsMs(ts: number): number {
  if (!ts || ts <= 0) return 0
  return ts < 1e12 ? ts * 1000 : ts
}

function fmtDateTime(ts: number): string {
  const ms = normalizeTsMs(ts)
  if (!ms) return '—'
  const d = new Date(ms)
  return d.toLocaleString('en-US', {
    month: 'short',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false,
  })
}

function fmtBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B'
  if (bytes < 1024) return `${Math.round(bytes)} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  if (bytes < 1024 * 1024 * 1024) return `${(bytes / (1024 * 1024)).toFixed(2)} MB`
  return `${(bytes / (1024 * 1024 * 1024)).toFixed(2)} GB`
}

function fmtRate(v: number): string {
  if (!Number.isFinite(v) || v === 0) return '$0.00'
  if (v >= 1) return `$${v.toFixed(2)}`
  const s = v.toFixed(4).replace(/0+$/, '').replace(/\.$/, '')
  return `$${s.includes('.') && s.split('.')[1].length === 1 ? s + '0' : s}`
}

export const ManageDrawer: React.FC<ManageDrawerProps> = ({
  open,
  onClose,
  onPricingChanged,
}) => {
  const [subTab, setSubTab] = useState<DrawerTab>('pricing')

  // Pricing state
  const [pricing, setPricing] = useState<PricingResponse | null>(null)
  const [pricingLoading, setPricingLoading] = useState(false)
  const [pricingErr, setPricingErr] = useState('')
  const [pricingMsg, setPricingMsg] = useState('')
  const [filterText, setFilterText] = useState('')
  const [syncing, setSyncing] = useState(false)
  const [repricing, setRepricing] = useState(false)
  const [saving, setSaving] = useState(false)
  const [deletingPattern, setDeletingPattern] = useState('')

  // Override form state
  const [pattern, setPattern] = useState('')
  const [inputPerM, setInputPerM] = useState('')
  const [outputPerM, setOutputPerM] = useState('')
  const [cacheReadPerM, setCacheReadPerM] = useState('')
  const [cacheWritePerM, setCacheWritePerM] = useState('')

  // Database state
  const [dbData, setDbData] = useState<SystemDBResponse | null>(null)
  const [dbLoading, setDbLoading] = useState(false)
  const [dbErr, setDbErr] = useState('')
  const [dbMsg, setDbMsg] = useState('')
  const [backingUp, setBackingUp] = useState(false)

  const loadPricing = useCallback(async () => {
    setPricingLoading(true)
    setPricingErr('')
    try {
      const res = await api.pricing()
      setPricing(res)
    } catch (ex) {
      setPricingErr(ex instanceof Error ? ex.message : 'Failed to load pricing')
    } finally {
      setPricingLoading(false)
    }
  }, [])

  const loadDB = useCallback(async () => {
    setDbLoading(true)
    setDbErr('')
    try {
      const res = await api.systemDB()
      setDbData(res)
    } catch (ex) {
      setDbErr(ex instanceof Error ? ex.message : 'Failed to load database info')
    } finally {
      setDbLoading(false)
    }
  }, [])

  useEffect(() => {
    if (!open) return
    if (subTab === 'pricing') {
      loadPricing()
    } else {
      loadDB()
    }
  }, [open, subTab, loadPricing, loadDB])

  useEffect(() => {
    if (!open) return
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose()
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [open, onClose])

  const filteredEntries = useMemo(() => {
    const entries = pricing?.entries || []
    const q = filterText.trim().toLowerCase()
    if (!q) return entries
    return entries.filter(
      (e) =>
        e.model_pattern.toLowerCase().includes(q) ||
        e.source.toLowerCase().includes(q)
    )
  }, [pricing, filterText])

  if (!open) return null

  const fillFormFromEntry = (entry: PricingEntry) => {
    setPattern(entry.model_pattern)
    setInputPerM(String(entry.rate.input_per_m))
    setOutputPerM(String(entry.rate.output_per_m))
    setCacheReadPerM(String(entry.rate.cache_read_per_m))
    setCacheWritePerM(String(entry.rate.cache_write_per_m))
    setPricingErr('')
  }

  const clearForm = () => {
    setPattern('')
    setInputPerM('')
    setOutputPerM('')
    setCacheReadPerM('')
    setCacheWritePerM('')
  }

  const handleSaveOverride = async (e: React.FormEvent) => {
    e.preventDefault()
    const trimmed = pattern.trim()
    if (!trimmed) return
    setSaving(true)
    setPricingErr('')
    setPricingMsg('')
    try {
      const rate = {
        input_per_m: parseFloat(inputPerM) || 0,
        output_per_m: parseFloat(outputPerM) || 0,
        cache_read_per_m: parseFloat(cacheReadPerM) || 0,
        cache_write_per_m: parseFloat(cacheWritePerM) || 0,
      }
      await api.putPricing(trimmed, rate)
      setPricingMsg(`Saved override for ${trimmed}`)
      await loadPricing()
      onPricingChanged()
    } catch (ex) {
      setPricingErr(ex instanceof Error ? ex.message : 'Failed to save override')
    } finally {
      setSaving(false)
    }
  }

  const handleDeleteOverride = async (modelPattern: string) => {
    setDeletingPattern(modelPattern)
    setPricingErr('')
    setPricingMsg('')
    try {
      await api.deletePricing(modelPattern)
      setPricingMsg(`Reset override for ${modelPattern}`)
      await loadPricing()
      onPricingChanged()
    } catch (ex) {
      setPricingErr(ex instanceof Error ? ex.message : 'Failed to reset override')
    } finally {
      setDeletingPattern('')
    }
  }

  const handleSyncOpenRouter = async () => {
    setSyncing(true)
    setPricingErr('')
    setPricingMsg('')
    try {
      const res = await api.syncPricing('openrouter')
      setPricingMsg(
        `Synced ${fmtInt(res.sync.synced_count)} model rates from OpenRouter`
      )
      await loadPricing()
      onPricingChanged()
    } catch (ex) {
      setPricingErr(ex instanceof Error ? ex.message : 'Sync failed')
    } finally {
      setSyncing(false)
    }
  }

  const handleRepriceHistory = async () => {
    setRepricing(true)
    setPricingErr('')
    setPricingMsg('')
    try {
      const res = await api.repriceHistory()
      setPricingMsg(`Repriced ${fmtInt(res.updated)} historical requests`)
      onPricingChanged()
    } catch (ex) {
      setPricingErr(ex instanceof Error ? ex.message : 'Reprice failed')
    } finally {
      setRepricing(false)
    }
  }

  const handleBackupNow = async () => {
    setBackingUp(true)
    setDbErr('')
    setDbMsg('')
    try {
      const res = await api.createBackup()
      setDbMsg(
        `Backup created: ${res.backup.name} (${fmtBytes(res.backup.size_bytes)})`
      )
      await loadDB()
    } catch (ex) {
      setDbErr(ex instanceof Error ? ex.message : 'Backup failed')
    } finally {
      setBackingUp(false)
    }
  }

  return (
    <div
      className="drawer-backdrop"
      role="dialog"
      aria-modal="true"
      aria-label="Telemetry Management"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose()
      }}
    >
      <div className="manage-drawer">
        <div className="manage-drawer-head">
          <div style={{ display: 'flex', alignItems: 'center', gap: 14, flexWrap: 'wrap' }}>
            <div>
              <div className="mono" style={{ fontSize: 10.5, letterSpacing: '0.08em', color: 'var(--sub)' }}>
                SYSTEM CONTROL
              </div>
              <div style={{ fontSize: 18, fontWeight: 600, letterSpacing: '-0.02em', marginTop: 2 }}>
                Manage Telemetry
              </div>
            </div>
            <div className="seg" role="tablist" aria-label="Manage sections">
              <button
                type="button"
                role="tab"
                className="segb"
                aria-pressed={subTab === 'pricing'}
                aria-selected={subTab === 'pricing'}
                onClick={() => setSubTab('pricing')}
              >
                PRICING
              </button>
              <button
                type="button"
                role="tab"
                className="segb"
                aria-pressed={subTab === 'database'}
                aria-selected={subTab === 'database'}
                onClick={() => setSubTab('database')}
              >
                DATABASE
              </button>
            </div>
          </div>
          <button
            type="button"
            className="btn-outline"
            onClick={onClose}
            style={{ height: 32, padding: '0 14px' }}
          >
            CLOSE ✕
          </button>
        </div>

        <div className="manage-drawer-body">
          {subTab === 'pricing' ? (
            <>
              {/* Top Action Bar */}
              <div className="card" style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
                <div className="manage-action-bar">
                  <button
                    type="button"
                    className="btn-primary"
                    disabled={syncing}
                    onClick={handleSyncOpenRouter}
                  >
                    {syncing ? 'SYNCING…' : 'SYNC OPENROUTER'}
                  </button>
                  <button
                    type="button"
                    className="btn-outline"
                    disabled={repricing}
                    onClick={handleRepriceHistory}
                  >
                    {repricing ? 'REPRICING…' : 'REPRICE HISTORY'}
                  </button>
                  <div
                    className="mono"
                    style={{
                      marginLeft: 'auto',
                      fontSize: 11,
                      letterSpacing: '0.05em',
                      color: 'var(--sub)',
                      textAlign: 'right',
                    }}
                  >
                    {pricing?.sync ? (
                      <>
                        <span>{fmtInt(pricing.sync.synced_count)} SYNCED</span>
                        {' · '}
                        <span>
                          {pricing.sync.last_sync_ts
                            ? `LAST SYNC ${fmtDateTime(pricing.sync.last_sync_ts)}`
                            : 'NOT SYNCED YET'}
                        </span>
                      </>
                    ) : (
                      <span>{pricingLoading ? 'LOADING…' : '—'}</span>
                    )}
                  </div>
                </div>

                {pricing?.sync?.last_error && (
                  <div className="mono status-err" style={{ fontSize: 11.5 }}>
                    SYNC ERROR: {pricing.sync.last_error}
                  </div>
                )}
                {pricingErr && (
                  <div className="mono status-err" style={{ fontSize: 11.5 }}>
                    {pricingErr}
                  </div>
                )}
                {pricingMsg && (
                  <div className="mono" style={{ fontSize: 11.5, color: 'var(--ink)' }}>
                    {pricingMsg}
                  </div>
                )}
              </div>

              {/* Add / Edit Override Form */}
              <form className="card" onSubmit={handleSaveOverride} style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
                <div className="card-head">
                  <span className="card-label">ADD / EDIT OVERRIDE</span>
                  <span className="card-meta">USD PER 1M TOKENS · CLICK ANY ROW TO PRE-FILL</span>
                </div>
                <div className="pricing-form-grid">
                  <div>
                    <label className="field-label" htmlFor="pricing-pattern">
                      MODEL PATTERN
                    </label>
                    <input
                      id="pricing-pattern"
                      type="text"
                      className="field-input"
                      placeholder="e.g. claude-sonnet-4*"
                      value={pattern}
                      onChange={(e) => setPattern(e.target.value)}
                    />
                  </div>
                  <div>
                    <label className="field-label" htmlFor="pricing-in">
                      IN
                    </label>
                    <input
                      id="pricing-in"
                      type="number"
                      step="any"
                      min="0"
                      className="field-input"
                      placeholder="0.00"
                      value={inputPerM}
                      onChange={(e) => setInputPerM(e.target.value)}
                    />
                  </div>
                  <div>
                    <label className="field-label" htmlFor="pricing-out">
                      OUT
                    </label>
                    <input
                      id="pricing-out"
                      type="number"
                      step="any"
                      min="0"
                      className="field-input"
                      placeholder="0.00"
                      value={outputPerM}
                      onChange={(e) => setOutputPerM(e.target.value)}
                    />
                  </div>
                  <div>
                    <label className="field-label" htmlFor="pricing-cr">
                      CACHE R
                    </label>
                    <input
                      id="pricing-cr"
                      type="number"
                      step="any"
                      min="0"
                      className="field-input"
                      placeholder="0.00"
                      value={cacheReadPerM}
                      onChange={(e) => setCacheReadPerM(e.target.value)}
                    />
                  </div>
                  <div>
                    <label className="field-label" htmlFor="pricing-cw">
                      CACHE W
                    </label>
                    <input
                      id="pricing-cw"
                      type="number"
                      step="any"
                      min="0"
                      className="field-input"
                      placeholder="0.00"
                      value={cacheWritePerM}
                      onChange={(e) => setCacheWritePerM(e.target.value)}
                    />
                  </div>
                </div>
                <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
                  <button
                    type="submit"
                    className="btn-primary"
                    disabled={saving || !pattern.trim()}
                  >
                    {saving ? 'SAVING…' : 'SAVE OVERRIDE'}
                  </button>
                  {(pattern || inputPerM || outputPerM || cacheReadPerM || cacheWritePerM) && (
                    <button
                      type="button"
                      className="link-action ghost"
                      onClick={clearForm}
                    >
                      CLEAR
                    </button>
                  )}
                </div>
              </form>

              {/* Filterable Rate Table */}
              <div className="card-lg">
                <div
                  style={{
                    display: 'flex',
                    alignItems: 'center',
                    justifyContent: 'space-between',
                    gap: 12,
                    padding: '14px 18px',
                    borderBottom: '1px solid var(--rule)',
                    flexWrap: 'wrap',
                  }}
                >
                  <input
                    type="text"
                    className="search-input"
                    placeholder="FILTER MODEL OR SOURCE…"
                    value={filterText}
                    onChange={(e) => setFilterText(e.target.value)}
                  />
                  <div className="mono" style={{ fontSize: 11, color: 'var(--sub)', letterSpacing: '0.06em' }}>
                    {fmtInt(filteredEntries.length)} OF {fmtInt(pricing?.entries?.length || 0)} RATES
                  </div>
                </div>

                {pricingLoading && !pricing ? (
                  <div className="empty-state">Loading pricing table…</div>
                ) : filteredEntries.length === 0 ? (
                  <div className="empty-state">No matching pricing entries.</div>
                ) : (
                  <div style={{ overflowX: 'auto' }}>
                    <table className="data-table">
                      <thead>
                        <tr>
                          <th>MODEL PATTERN</th>
                          <th>SOURCE</th>
                          <th className="num">IN</th>
                          <th className="num">OUT</th>
                          <th className="num">CACHE R</th>
                          <th className="num">CACHE W</th>
                          <th className="num">ACTION</th>
                        </tr>
                      </thead>
                      <tbody>
                        {filteredEntries.map((entry) => (
                          <tr
                            key={`${entry.source}:${entry.model_pattern}`}
                            className="clickable"
                            title="Click to load into override editor"
                            onClick={() => fillFormFromEntry(entry)}
                          >
                            <td className="mono" style={{ fontSize: 12 }}>
                              {entry.model_pattern}
                            </td>
                            <td>
                              <span className={`src-badge ${entry.source}`}>
                                {entry.source}
                              </span>
                            </td>
                            <td className="num mono" style={{ fontSize: 12 }}>
                              {fmtRate(entry.rate.input_per_m)}
                            </td>
                            <td className="num mono" style={{ fontSize: 12 }}>
                              {fmtRate(entry.rate.output_per_m)}
                            </td>
                            <td className="num mono" style={{ fontSize: 12 }}>
                              {fmtRate(entry.rate.cache_read_per_m)}
                            </td>
                            <td className="num mono" style={{ fontSize: 12 }}>
                              {fmtRate(entry.rate.cache_write_per_m)}
                            </td>
                            <td className="num">
                              {entry.source === 'override' ? (
                                <button
                                  type="button"
                                  className="link-action"
                                  style={{ color: 'var(--accent)' }}
                                  disabled={deletingPattern === entry.model_pattern}
                                  onClick={(e) => {
                                    e.stopPropagation()
                                    handleDeleteOverride(entry.model_pattern)
                                  }}
                                >
                                  {deletingPattern === entry.model_pattern ? '…' : 'RESET'}
                                </button>
                              ) : (
                                <span className="mono" style={{ fontSize: 11, color: 'var(--sub)' }}>
                                  —
                                </span>
                              )}
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                )}
              </div>
            </>
          ) : (
            <>
              {/* Database Metrics Grid */}
              {dbLoading && !dbData ? (
                <div className="empty-state">Loading database stats…</div>
              ) : dbData ? (
                <>
                  <div className="db-metrics-grid">
                    <div className="db-metric">
                      <span className="drawer-k">DB SIZE</span>
                      <span className="db-metric-val">{fmtBytes(dbData.stats.size_bytes)}</span>
                    </div>
                    <div className="db-metric">
                      <span className="drawer-k">WAL SIZE</span>
                      <span className="db-metric-val">{fmtBytes(dbData.stats.wal_size_bytes)}</span>
                    </div>
                    <div className="db-metric">
                      <span className="drawer-k">TOTAL REQUESTS</span>
                      <span className="db-metric-val">{fmtInt(dbData.stats.request_count)}</span>
                    </div>
                    <div className="db-metric">
                      <span className="drawer-k">TARGET SNAPSHOTS</span>
                      <span className="db-metric-val">{fmtInt(dbData.stats.snapshot_count)}</span>
                    </div>
                    <div className="db-metric">
                      <span className="drawer-k">RETENTION</span>
                      <span className="db-metric-val">
                        {dbData.stats.retention_days > 0
                          ? `${dbData.stats.retention_days} DAYS`
                          : 'UNLIMITED'}
                      </span>
                    </div>
                    <div className="db-metric">
                      <span className="drawer-k">BACKUP SCHEDULE</span>
                      <span className="db-metric-val" style={{ fontSize: 13 }}>
                        {dbData.backup.interval_hours > 0
                          ? `EVERY ${dbData.backup.interval_hours}H · KEEP ${dbData.backup.keep}`
                          : 'MANUAL ONLY'}
                      </span>
                    </div>
                  </div>

                  {/* DB Details Card */}
                  <div className="card" style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                    <div className="drawer-kv">
                      <span className="drawer-k">DATABASE PATH</span>
                      <span className="drawer-v mono" style={{ fontSize: 11.5 }}>
                        {dbData.stats.path || '—'}
                      </span>
                    </div>
                    <div className="drawer-kv">
                      <span className="drawer-k">BACKUP DIR</span>
                      <span className="drawer-v mono" style={{ fontSize: 11.5 }}>
                        {dbData.backup.dir || '—'}
                      </span>
                    </div>
                    <div className="drawer-kv">
                      <span className="drawer-k">PRICING OVERRIDES</span>
                      <span className="drawer-v mono" style={{ fontSize: 11.5 }}>
                        {fmtInt(dbData.stats.override_count)}
                      </span>
                    </div>
                    <div className="drawer-kv">
                      <span className="drawer-k">DATA RANGE</span>
                      <span className="drawer-v mono" style={{ fontSize: 11.5 }}>
                        {dbData.stats.oldest_ts
                          ? `${fmtDateTime(dbData.stats.oldest_ts)} → ${fmtDateTime(dbData.stats.newest_ts)}`
                          : 'NO RECORDS YET'}
                      </span>
                    </div>
                  </div>

                  {/* Backup Action Bar */}
                  <div className="card" style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
                    <div className="manage-action-bar">
                      <button
                        type="button"
                        className="btn-primary"
                        disabled={backingUp}
                        onClick={handleBackupNow}
                      >
                        {backingUp ? 'BACKING UP…' : 'BACKUP NOW'}
                      </button>
                      <button
                        type="button"
                        className="btn-outline"
                        disabled={dbLoading}
                        onClick={loadDB}
                      >
                        REFRESH
                      </button>
                      <div
                        className="mono"
                        style={{
                          marginLeft: 'auto',
                          fontSize: 11,
                          color: 'var(--sub)',
                          letterSpacing: '0.05em',
                        }}
                      >
                        {dbData.backup.last_backup_ts
                          ? `LAST BACKUP ${fmtDateTime(dbData.backup.last_backup_ts)}`
                          : 'NO BACKUPS RECORDED'}
                      </div>
                    </div>
                    {dbData.backup.last_error && (
                      <div className="mono status-err" style={{ fontSize: 11.5 }}>
                        BACKUP ERROR: {dbData.backup.last_error}
                      </div>
                    )}
                    {dbErr && (
                      <div className="mono status-err" style={{ fontSize: 11.5 }}>
                        {dbErr}
                      </div>
                    )}
                    {dbMsg && (
                      <div className="mono" style={{ fontSize: 11.5, color: 'var(--ink)' }}>
                        {dbMsg}
                      </div>
                    )}
                  </div>

                  {/* Backups Table */}
                  <div className="card-lg">
                    <div
                      style={{
                        display: 'flex',
                        alignItems: 'center',
                        justifyContent: 'space-between',
                        padding: '14px 18px',
                        borderBottom: '1px solid var(--rule)',
                      }}
                    >
                      <span className="mono" style={{ fontSize: 11, letterSpacing: '0.08em' }}>
                        BACKUPS
                      </span>
                      <span className="mono" style={{ fontSize: 11, color: 'var(--sub)' }}>
                        {fmtInt(dbData.backup.backups?.length || 0)} FILES
                      </span>
                    </div>

                    {!dbData.backup.backups || dbData.backup.backups.length === 0 ? (
                      <div className="empty-state">No backups found yet.</div>
                    ) : (
                      <div style={{ overflowX: 'auto' }}>
                        <table className="data-table">
                          <thead>
                            <tr>
                              <th>FILENAME</th>
                              <th className="num">SIZE</th>
                              <th>CREATED</th>
                              <th className="num">DOWNLOAD</th>
                            </tr>
                          </thead>
                          <tbody>
                            {dbData.backup.backups.map((b) => (
                              <tr key={b.name}>
                                <td className="mono" style={{ fontSize: 12 }}>
                                  {b.name}
                                </td>
                                <td className="num mono" style={{ fontSize: 12 }}>
                                  {fmtBytes(b.size_bytes)}
                                </td>
                                <td className="mono" style={{ fontSize: 12, color: 'var(--sub)' }}>
                                  {fmtDateTime(b.created_at)}
                                </td>
                                <td className="num">
                                  <a
                                    href={api.backupDownloadUrl(b.name)}
                                    download
                                    className="link-action"
                                  >
                                    DOWNLOAD ↓
                                  </a>
                                </td>
                              </tr>
                            ))}
                          </tbody>
                        </table>
                      </div>
                    )}
                  </div>
                </>
              ) : (
                <div className="empty-state status-err">{dbErr || 'Unable to load database status.'}</div>
              )}
            </>
          )}
        </div>
      </div>
    </div>
  )
}
