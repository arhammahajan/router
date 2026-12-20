import React, { useEffect, useState } from 'react'
import { api, type TargetDetailResponse } from '../lib/api'
import {
  Palette,
  fmtCompact,
  fmtDuration,
  fmtInt,
  fmtMoney,
  fmtShortDate,
  fmtTimeHMS,
} from '../lib/dotmatrix'
import {
  BurndownChart,
  DotBar,
  PerPercentChart,
  ReadoutCard,
} from '../components/DotMatrix'

interface TargetDetailPageProps {
  P: Palette
  data: TargetDetailResponse
  currencySymbol: string
  currencyRate: number
  onBack: () => void
  onUpdated: (next: TargetDetailResponse) => void
}

export const TargetDetailPage: React.FC<TargetDetailPageProps> = ({
  P,
  data,
  currencySymbol,
  currencyRate,
  onBack,
  onUpdated,
}) => {
  const [subTab, setSubTab] = useState<'quota' | 'requests' | 'errors' | 'settings'>('quota')
  const [perPctMode, setPerPctMode] = useState<'value' | 'tokens' | 'requests'>('value')
  const [saving, setSaving] = useState(false)
  const [refreshing, setRefreshing] = useState(false)
  const [notice, setNotice] = useState('')

  const t = data.target
  const [priority, setPriority] = useState(t.priority)
  const [disabled, setDisabled] = useState(t.disabled)
  const [alertPct, setAlertPct] = useState(t.alert_below_pct)
  const [customLabel, setCustomLabel] = useState(t.label)
  const [budgetWin, setBudgetWin] = useState(t.budget_window || 'weekly')
  const [budgetLimit, setBudgetLimit] = useState(t.budget_limit_usd || 0)

  const lastTargetIDRef = React.useRef(t.target_id)
  useEffect(() => {
    const switchedTarget = lastTargetIDRef.current !== t.target_id
    lastTargetIDRef.current = t.target_id
    if (subTab === 'settings' && !switchedTarget) return
    setPriority(t.priority)
    setDisabled(t.disabled)
    setAlertPct(t.alert_below_pct)
    setCustomLabel(t.label)
    setBudgetWin(t.budget_window || 'weekly')
    setBudgetLimit(t.budget_limit_usd || 0)
  }, [subTab, t.target_id, t.priority, t.disabled, t.alert_below_pct, t.label, t.budget_window, t.budget_limit_usd])

  const handleRefresh = async () => {
    setRefreshing(true)
    try {
      const next = await api.refreshTarget(t.target_id)
      onUpdated(next)
    } finally {
      setRefreshing(false)
    }
  }

  const handleSaveSettings = async (overrideDisabled?: boolean) => {
    setSaving(true)
    setNotice('')
    try {
      const next = await api.updateTargetSettings(t.target_id, {
        priority: Number(priority) || 1,
        disabled: overrideDisabled !== undefined ? overrideDisabled : disabled,
        alert_below_pct: Number(alertPct) || 20,
        custom_label: customLabel.trim(),
        budget_window: budgetWin,
        budget_limit_usd: Number(budgetLimit) || 0,
      })
      onUpdated(next)
      setNotice('Saved target settings.')
    } catch (ex) {
      setNotice(ex instanceof Error ? ex.message : 'Save failed')
    } finally {
      setSaving(false)
    }
  }

  const headline =
    t.remaining_pct !== undefined
      ? `${Math.round(t.remaining_pct)}% left this ${t.window_kind || 'cycle'}.`
      : t.status === 'auth_required'
      ? 'Authentication required.'
      : t.status === 'unavailable'
      ? 'Currently unreachable.'
      : `${fmtInt(t.cycle_requests)} requests this cycle.`

  const windowSpanLabel = `${fmtShortDate(data.current_window.start_ts)} → ${fmtShortDate(data.current_window.end_ts)}`
  const isMetered = t.remaining_pct !== undefined || (t.budget_limit_usd || 0) > 0
  const metaParts = [
    t.provider,
    t.provider_kind && t.provider_kind.toLowerCase() !== t.provider.toLowerCase() ? t.provider_kind : '',
    `PRIORITY P${t.priority}`,
    t.enabled_routes > 0 ? `${t.enabled_routes} ROUTES` : '',
  ].filter(Boolean)

  return (
    <>
      <div style={{ marginBottom: 14 }}>
        <button className="link-action ghost" onClick={onBack}>
          ← ALL TARGETS
        </button>
      </div>

      {/* Hero + Sub-tab controls */}
      <div style={{ display: 'flex', flexWrap: 'wrap', justifyContent: 'space-between', alignItems: 'flex-end', gap: 16, marginBottom: 18 }}>
        <div>
          <h1 className="hero-title">
            {t.label}
            <br />
            <span className="hero-sub">{headline}</span>
          </h1>
          <div className="mono" style={{ fontSize: 11, color: P.sub, letterSpacing: '0.07em', marginTop: 10, textTransform: 'uppercase' }}>
            {metaParts.join(' · ')}
          </div>
        </div>

        <div style={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-end', gap: 10 }}>
          <div className="seg" role="group" aria-label="Target sections">
            <button className="segb" aria-pressed={subTab === 'quota'} onClick={() => setSubTab('quota')}>
              QUOTA
            </button>
            <button className="segb" aria-pressed={subTab === 'requests'} onClick={() => setSubTab('requests')}>
              REQUESTS <span className="n">{fmtCompact(t.cycle_requests)}</span>
            </button>
            <button className="segb" aria-pressed={subTab === 'errors'} onClick={() => setSubTab('errors')}>
              ERRORS <span className="n">{fmtCompact(t.cycle_failed)}</span>
            </button>
            <button className="segb" aria-pressed={subTab === 'settings'} onClick={() => setSubTab('settings')}>
              SETTINGS
            </button>
          </div>
          <div style={{ display: 'flex', gap: 16 }}>
            <button className="link-action" onClick={handleRefresh} disabled={refreshing}>
              {refreshing ? 'REFRESHING…' : 'REFRESH SNAPSHOT'}
            </button>
            <button className="link-action" onClick={() => setSubTab('settings')}>
              EDIT
            </button>
            <button className="link-action" onClick={() => handleSaveSettings(!t.disabled)}>
              {t.disabled ? 'ENABLE' : 'DISABLE'}
            </button>
          </div>
        </div>
      </div>

      {/* Alert Banner when needed */}
      {(t.status === 'warning' || t.status === 'auth_required' || t.status === 'unavailable') && (
        <div className="alert-stack">
          <div className="alert-row">
            <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
              <span className="alert-dot" />
              <div>
                <div className="alert-title">{t.status_detail || 'Attention required'}</div>
                <div className="alert-detail">
                  Adjust priority or configure a cycle budget under Settings to track burn-down across any provider.
                </div>
              </div>
            </div>
            <button className="link-action" onClick={() => setSubTab('settings')}>
              SET ALERT / BUDGET
            </button>
          </div>
        </div>
      )}

      {/* 4 KPI Readout cards */}
      <div className="kpi-grid-4" style={{ marginBottom: 14 }}>
        <ReadoutCard
          P={P}
          label={(t.window_kind || 'CYCLE').toUpperCase()}
          meta={t.budget_limit_usd ? fmtMoney(t.budget_limit_usd, currencySymbol, currencyRate, true) : 'LIVE'}
          text={t.remaining_pct !== undefined ? `${Math.round(t.remaining_pct)}%` : 'OK'}
          title={t.remaining_pct !== undefined ? 'Remaining' : 'Unmetered'}
          sub={t.eta_hours ? `RUNS OUT ~${Math.round(t.eta_hours)}H` : t.status.toUpperCase()}
          alert={t.remaining_pct !== undefined && t.remaining_pct <= t.alert_below_pct}
          meters={t.remaining_pct !== undefined ? [t.remaining_pct] : undefined}
        />

        <ReadoutCard
          P={P}
          label="REQUESTS"
          meta="CYCLE"
          text={fmtCompact(t.cycle_requests)}
          title="This cycle"
          sub={`${fmtCompact(t.all_time_requests)} ALL TIME`}
          bars={data.sub_windows.map((s) => s.used_pct).reverse()}
        />

        <ReadoutCard
          P={P}
          label="VALUE"
          meta="CYCLE"
          text={fmtMoney(t.cycle_value_usd, currencySymbol, currencyRate, true)}
          title="At API list prices"
          sub={`≈ ${fmtMoney(data.forecast.value_usd, currencySymbol, currencyRate, true)} FULL`}
          meters={t.budget_limit_usd ? [Math.min(100, (t.cycle_value_usd / t.budget_limit_usd) * 100)] : undefined}
        />

        <ReadoutCard
          P={P}
          label="SUCCESS"
          meta="CYCLE"
          text={`${t.cycle_success_rate.toFixed(1)}%`}
          title={`${fmtInt(t.cycle_failed)} failed`}
          sub={t.cycle_failed > 0 ? 'CHECK ERRORS TAB' : 'CLEAN'}
          alert={t.cycle_success_rate < 95 && t.cycle_requests > 0}
          meters={[t.cycle_success_rate]}
        />
      </div>

      {subTab === 'quota' && (
        <>
          <div className="sec-head">
            <h2 className="sec-title">
              <span className="num">{'{01}'}</span>
              Window <span className="muted">burn-down</span>
            </h2>
          </div>

          <div className="grid-2-wide" style={{ marginBottom: 14 }}>
            <BurndownChart
              P={P}
              points={data.burndown}
              remainingPct={t.remaining_pct}
              windowLabel={windowSpanLabel}
            />

            <div className="card" style={{ display: 'flex', flexDirection: 'column', justifyContent: 'space-between' }}>
              <div>
                <div className="card-head">
                  <span className="card-label">5-HOUR BURST WINDOWS</span>
                  <span className="card-meta">LAST 6 BLOCKS</span>
                </div>
                <div style={{ fontSize: 26, fontWeight: 400, margin: '4px 0 14px' }}>
                  {data.sub_windows[0] ? `${Math.round(100 - data.sub_windows[0].used_pct)}% headroom` : '100%'}
                </div>
                <div style={{ display: 'flex', flexDirection: 'column', gap: 11 }}>
                  {data.sub_windows.map((sw, i) => (
                    <div
                      key={i}
                      className="mono"
                      style={{
                        display: 'grid',
                        gridTemplateColumns: '52px 1fr 40px',
                        alignItems: 'center',
                        gap: 10,
                        fontSize: 11,
                      }}
                    >
                      <span style={{ color: P.sub }}>{sw.label}</span>
                      <DotBar P={P} pct={sw.used_pct} dots={22} color={sw.hit_cap ? P.accent : P.on} />
                      <span style={{ textAlign: 'right', color: sw.hit_cap ? P.accent : P.ink }}>
                        {Math.round(sw.used_pct)}%
                      </span>
                    </div>
                  ))}
                </div>
              </div>
            </div>
          </div>

          {/* Previous / Current / Forecast cards */}
          <div className="grid-3">
            <div className="card mono" style={{ fontSize: 11.5 }}>
              <div className="drawer-title">PREVIOUS WINDOW</div>
              <div className="drawer-kv"><span className="drawer-k">REQUESTS</span><span className="drawer-v">{fmtInt(data.previous_window.requests)}</span></div>
              <div className="drawer-kv"><span className="drawer-k">TOKENS</span><span className="drawer-v">{fmtCompact(data.previous_window.tokens)}</span></div>
              <div className="drawer-kv"><span className="drawer-k">VALUE</span><span className="drawer-v">{fmtMoney(data.previous_window.value_usd, currencySymbol, currencyRate)}</span></div>
              <div className="drawer-kv"><span className="drawer-k">UNUSED AT RESET</span><span className="drawer-v">{isMetered ? `${data.previous_window.unused_pct.toFixed(1)}%` : '—'}</span></div>
            </div>
            <div className="card mono" style={{ fontSize: 11.5 }}>
              <div className="drawer-title">CURRENT WINDOW</div>
              <div className="drawer-kv"><span className="drawer-k">REQUESTS</span><span className="drawer-v">{fmtInt(data.current_window.requests)}</span></div>
              <div className="drawer-kv"><span className="drawer-k">TOKENS</span><span className="drawer-v">{fmtCompact(data.current_window.tokens)}</span></div>
              <div className="drawer-kv"><span className="drawer-k">VALUE</span><span className="drawer-v">{fmtMoney(data.current_window.value_usd, currencySymbol, currencyRate)}</span></div>
              <div className="drawer-kv"><span className="drawer-k">USED</span><span className="drawer-v">{isMetered ? `${data.current_window.used_pct.toFixed(1)}%` : 'UNMETERED'}</span></div>
            </div>
            <div className="card mono" style={{ fontSize: 11.5 }}>
              <div className="drawer-title">FORECAST TO RESET</div>
              <div className="drawer-kv"><span className="drawer-k">REQUESTS</span><span className="drawer-v">≈ {fmtInt(data.forecast.requests)}</span></div>
              <div className="drawer-kv"><span className="drawer-k">TOKENS</span><span className="drawer-v">≈ {fmtCompact(data.forecast.tokens)}</span></div>
              <div className="drawer-kv"><span className="drawer-k">VALUE</span><span className="drawer-v">≈ {fmtMoney(data.forecast.value_usd, currencySymbol, currencyRate)}</span></div>
              <div className="drawer-kv">
                <span className="drawer-k">STATUS</span>
                <span className={`drawer-v ${data.forecast.runs_out_early ? 'status-err' : ''}`}>
                  {data.forecast.runs_out_early && data.forecast.early_hours
                    ? `~${Math.round(data.forecast.early_hours)}H EARLY`
                    : 'ON TRACK'}
                </span>
              </div>
            </div>
          </div>

          {/* {02} What each 1% bought */}
          <div className="sec-head">
            <h2 className="sec-title">
              <span className="num">{'{02}'}</span>
              What each 1% bought <span className="muted">this cycle</span>
            </h2>
            <div className="seg">
              {(['value', 'tokens', 'requests'] as const).map((m) => (
                <button key={m} className="segb" aria-pressed={perPctMode === m} onClick={() => setPerPctMode(m)}>
                  {m.toUpperCase()}
                </button>
              ))}
            </div>
          </div>

          <PerPercentChart
            P={P}
            slices={data.per_percent}
            mode={perPctMode}
            medianVal={data.median_value_per_pct}
            currencySymbol={currencySymbol}
            currencyRate={currencyRate}
          />

          {/* {03} Cycles and what went unused */}
          <div className="sec-head">
            <h2 className="sec-title">
              <span className="num">{'{03}'}</span>
              Cycles <span className="muted">and what went unused</span>
            </h2>
          </div>

          <div className="card" style={{ overflowX: 'auto' }}>
            <table className="data-table">
              <thead>
                <tr>
                  <th>CYCLE</th>
                  <th>STATUS</th>
                  <th className="num">VALUE / 1%</th>
                  <th className="num">USED</th>
                  <th className="num">FULL EST.</th>
                  <th>UNUSED AT RESET</th>
                </tr>
              </thead>
              <tbody>
                {data.cycles.map((c, idx) => (
                  <tr key={idx}>
                    <td className="mono">
                      {fmtShortDate(c.start_ts)} → {fmtShortDate(c.end_ts)}
                    </td>
                    <td className={`mono ${c.status === 'IN PROGRESS' ? 'status-err' : ''}`} style={{ fontSize: 11 }}>
                      {c.status}
                    </td>
                    <td className="mono num">
                      {c.value_per_pct > 0 ? fmtMoney(c.value_per_pct, currencySymbol, currencyRate) : '—'}
                    </td>
                    <td className="mono num">
                      <div>{fmtMoney(c.used_usd, currencySymbol, currencyRate)}</div>
                      <div style={{ fontSize: 10, color: P.sub }}>{fmtCompact(c.used_tokens)} TOK</div>
                    </td>
                    <td className="mono num">{fmtMoney(c.full_est_usd, currencySymbol, currencyRate)}</td>
                    <td style={{ minWidth: 180 }}>
                      {isMetered ? (
                        <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
                          <DotBar P={P} pct={c.unused_pct} dots={20} color={P.dim} />
                          <span className="mono" style={{ fontSize: 11, color: P.sub, whiteSpace: 'nowrap' }}>
                            {c.unused_pct.toFixed(1)}% · {fmtMoney(c.unused_usd, currencySymbol, currencyRate, true)}
                          </span>
                        </div>
                      ) : (
                        <span className="mono" style={{ fontSize: 11, color: P.sub }}>UNMETERED</span>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </>
      )}

      {subTab === 'requests' && (
        <div className="card" style={{ overflowX: 'auto' }}>
          {data.recent_requests.length === 0 ? (
            <div className="empty-state">No requests recorded for this target in the current cycle.</div>
          ) : (
            <table className="data-table">
              <thead>
                <tr>
                  <th>TIME</th>
                  <th>CODE</th>
                  <th>MODEL</th>
                  <th>ROUTE</th>
                  <th className="num">LATENCY</th>
                  <th className="num">TOKENS</th>
                  <th className="num">COST</th>
                </tr>
              </thead>
              <tbody>
                {data.recent_requests.map((r) => (
                  <tr key={r.id}>
                    <td className="mono">{fmtTimeHMS(r.ts)}</td>
                    <td className={`mono ${r.status >= 400 ? 'status-err' : 'status-ok'}`}>{r.status}</td>
                    <td className="mono">{r.model}</td>
                    <td className="mono" style={{ color: P.sub }}>{r.ingress} → {r.upstream}</td>
                    <td className="mono num">{fmtDuration(r.duration_ms)}</td>
                    <td className="mono num">{fmtCompact(r.total_tokens)}</td>
                    <td className="mono num">{fmtMoney(r.cost_usd, currencySymbol, currencyRate)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      )}

      {subTab === 'errors' && (
        <div className="card" style={{ overflowX: 'auto' }}>
          {data.recent_errors.length === 0 ? (
            <div className="empty-state">No failures recorded for this target in the current cycle.</div>
          ) : (
            <table className="data-table">
              <thead>
                <tr>
                  <th>TIME</th>
                  <th>CODE</th>
                  <th>MODEL</th>
                  <th>CAUSE</th>
                  <th className="num">LATENCY</th>
                </tr>
              </thead>
              <tbody>
                {data.recent_errors.map((e) => (
                  <tr key={e.id}>
                    <td className="mono">{fmtTimeHMS(e.ts)}</td>
                    <td className="mono status-err">{e.status}</td>
                    <td className="mono">{e.model}</td>
                    <td className="mono">{e.error_detail || e.error_class}</td>
                    <td className="mono num">{fmtDuration(e.duration_ms)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      )}

      {subTab === 'settings' && (
        <div className="card">
          <div className="card-head" style={{ marginBottom: 16 }}>
            <span className="card-label">TARGET SETTINGS · STORED IN TELEMETRY SQLITE</span>
            <span className="card-meta">{t.target_id}</span>
          </div>
          <div className="form-grid">
            <div>
              <label className="field-label">Display Label</label>
              <input className="field-input" value={customLabel} onChange={(e) => setCustomLabel(e.target.value)} />
            </div>
            <div>
              <label className="field-label">Priority (1 = highest)</label>
              <input
                type="number"
                min={1}
                className="field-input"
                value={priority}
                onChange={(e) => setPriority(Number(e.target.value))}
              />
            </div>
            <div>
              <label className="field-label">Budget Window</label>
              <select className="field-input" value={budgetWin} onChange={(e) => setBudgetWin(e.target.value)}>
                <option value="daily">Daily</option>
                <option value="weekly">Weekly</option>
                <option value="monthly">Monthly</option>
              </select>
            </div>
            <div>
              <label className="field-label">Budget Limit (USD, 0 = unmetered)</label>
              <input
                type="number"
                min={0}
                step="0.5"
                className="field-input"
                value={budgetLimit}
                onChange={(e) => setBudgetLimit(Number(e.target.value))}
              />
            </div>
            <div>
              <label className="field-label">Alert When Remaining ≤ (%)</label>
              <input
                type="number"
                min={0}
                max={100}
                className="field-input"
                value={alertPct}
                onChange={(e) => setAlertPct(Number(e.target.value))}
              />
            </div>
            <div style={{ display: 'flex', alignItems: 'center', gap: 10, paddingTop: 22 }}>
              <input
                id="target-disabled"
                type="checkbox"
                checked={disabled}
                onChange={(e) => setDisabled(e.target.checked)}
              />
              <label htmlFor="target-disabled" className="mono" style={{ fontSize: 12 }}>
                Mark target disabled in telemetry dashboard
              </label>
            </div>
          </div>

          <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', marginTop: 20 }}>
            <span className="mono" style={{ fontSize: 11.5, color: P.sub }}>
              {notice}
            </span>
            <button className="btn-primary" onClick={() => handleSaveSettings()} disabled={saving}>
              {saving ? 'SAVING…' : 'SAVE SETTINGS'}
            </button>
          </div>
        </div>
      )}
    </>
  )
}
