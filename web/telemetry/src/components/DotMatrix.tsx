import React, { useMemo, useState } from 'react'
import {
  Palette,
  SERIES_KEYS,
  codeToColor,
  drawTextOnGrid,
  fmtCompact,
  fmtDuration,
  fmtInt,
  fmtLocalDateTime,
  fmtMoney,
  fmtShortDate,
} from '../lib/dotmatrix'
import type { DayBucket } from '../lib/api'

interface DotGridSVGProps {
  cols: number
  rows: number
  dots: string[]
  gap?: number
  radius?: number
  className?: string
  ariaLabel?: string
}

export const DotGridSVG: React.FC<DotGridSVGProps> = ({
  cols,
  rows,
  dots,
  gap = 6,
  radius = 2.1,
  className,
  ariaLabel,
}) => {
  const width = cols * gap
  const height = rows * gap
  return (
    <svg
      viewBox={`0 0 ${width} ${height}`}
      width="100%"
      className={className}
      role="img"
      aria-label={ariaLabel}
      style={{ display: 'block', height: 'auto' }}
    >
      {dots.map((fill, idx) => {
        const c = idx % cols
        const r = Math.floor(idx / cols)
        return (
          <circle
            key={idx}
            cx={c * gap + gap / 2}
            cy={r * gap + gap / 2}
            r={radius}
            fill={fill}
          />
        )
      })}
    </svg>
  )
}

interface ReadoutCardProps {
  P: Palette
  label: string
  meta?: string
  text: string
  title: string
  sub?: string
  alert?: boolean
  span?: 1 | 2
  bars?: number[]
  tones?: string
  meters?: number[]
  blinkDot?: boolean
  onClick?: () => void
  className?: string
}

export const ReadoutCard: React.FC<ReadoutCardProps> = ({
  P,
  label,
  meta,
  text,
  title,
  sub,
  alert = false,
  span = 1,
  bars,
  tones = '',
  meters,
  blinkDot = false,
  onClick,
  className = '',
}) => {
  const cols = span === 2 ? 82 : 40
  const rows = 14

  const dots = useMemo(() => {
    const grid = new Array<string>(cols * rows).fill('o')
    drawTextOnGrid(grid, cols, rows, text, 1, 1, alert ? 'a' : 'n')

    if (meters && meters.length > 0) {
      meters.forEach((pct, i) => {
        const clamped = Math.max(0, Math.min(100, pct))
        const y = 9 + i * 3
        const lit = Math.round((clamped / 100) * cols)
        for (let x = 0; x < cols; x++) {
          for (let k = 0; k < 2; k++) {
            if (y + k < rows) {
              grid[(y + k) * cols + x] = x < lit ? (alert && clamped < 25 ? 'a' : 'n') : 'o'
            }
          }
        }
      })
    } else if (bars && bars.length > 0) {
      const n = bars.length
      const mx = Math.max(...bars, 1)
      const step = cols / n
      const w = Math.max(1, Math.floor(step) - (step >= 3 ? 1 : 0))
      bars.forEach((v, i) => {
        const h = v <= 0 ? 0 : Math.max(1, Math.round((v / mx) * 5))
        const code = tones[i] || 'd'
        const x0 = Math.floor(i * step)
        for (let dx = 0; dx < w; dx++) {
          for (let k = 0; k < h; k++) {
            const x = x0 + dx
            const y = 13 - k
            if (x < cols) {
              grid[y * cols + x] = code === 'i' ? 'o' : code
            }
          }
        }
      })
    }
    return grid.map((code) => codeToColor(code, P))
  }, [P, cols, rows, text, alert, bars, tones, meters])

  return (
    <div
      className={`card ${onClick ? 'card-hover' : ''} ${span === 2 ? 'span-2' : ''} ${className}`}
      onClick={onClick}
      style={{ display: 'flex', flexDirection: 'column', gap: 12 }}
    >
      <div className="card-head">
        <span
          className={`card-label ${alert ? 'alert' : ''}`}
          title={label}
          style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}
        >
          {blinkDot && (
            <span
              className="blink"
              style={{
                width: 6,
                height: 6,
                borderRadius: '50%',
                background: P.accent,
                display: 'inline-block',
                flexShrink: 0,
              }}
            />
          )}
          <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{label}</span>
        </span>
        {meta && <span className="card-meta">{meta}</span>}
      </div>
      <DotGridSVG cols={cols} rows={rows} dots={dots} gap={6} radius={2.05} ariaLabel={`${label} ${text}`} />
      <div className="card-foot">
        <span className="card-foot-title" title={title}>{title}</span>
        {sub && <span className="card-foot-sub">{sub}</span>}
      </div>
    </div>
  )
}

interface PeriodStripProps {
  P: Palette
  rangeLabel: string
  days: DayBucket[]
  onStep: (dir: -1 | 1) => void
  canStepForward: boolean
}

export const PeriodStrip: React.FC<PeriodStripProps> = ({
  P,
  rangeLabel,
  days,
  onStep,
  canStepForward,
}) => {
  const cols = 138
  const rows = 9
  const dots = useMemo(() => {
    const grid = new Array<string>(cols * rows).fill('o')
    const startX = drawTextOnGrid(grid, cols, rows, rangeLabel.toUpperCase(), 1, 1, 'n') + 2
    const avail = cols - startX - 1
    const buckets = days.length > 0 ? days : [{ ts: 0, label: '', requests: 0, errors: 0, tokens: 0, cost_usd: 0 }]
    const maxReq = Math.max(...buckets.map((d) => d.requests), 1)
    const n = Math.min(buckets.length, 14)
    const gapCols = 2
    const blockW = Math.max(3, Math.floor((avail - gapCols * (n - 1)) / n))

    // Collapse into n visual blocks if 30d/90d
    for (let i = 0; i < n; i++) {
      const lo = Math.floor((i * buckets.length) / n)
      const hi = Math.max(lo + 1, Math.floor(((i + 1) * buckets.length) / n))
      let req = 0
      let err = 0
      for (let j = lo; j < hi; j++) {
        req += buckets[j].requests
        err += buckets[j].errors
      }
      const avg = req / (hi - lo)
      const ratio = avg / maxReq
      const litRows = req === 0 ? 1 : Math.max(2, Math.round(ratio * 7))
      const x0 = startX + i * (blockW + gapCols)
      const tone = err > 0 && err / Math.max(req, 1) > 0.15 ? 'a' : req === 0 ? 'd' : 'n'
      for (let dx = 0; dx < blockW; dx++) {
        for (let r = 0; r < litRows; r++) {
          const x = x0 + dx
          const y = 7 - r
          if (x < cols && y >= 1) grid[y * cols + x] = tone
        }
      }
    }
    return grid.map((c) => codeToColor(c, P))
  }, [P, rangeLabel, days])

  return (
    <div className="period-strip">
      <button className="dstep" onClick={() => onStep(-1)} title="Previous period" aria-label="Previous period">
        ‹
      </button>
      <div style={{ flex: 1, minWidth: 0 }}>
        <DotGridSVG cols={cols} rows={rows} dots={dots} gap={6.5} radius={2.2} ariaLabel={`Period strip ${rangeLabel}`} />
      </div>
      <button
        className="dstep"
        onClick={() => onStep(1)}
        disabled={!canStepForward}
        title="Next period"
        aria-label="Next period"
      >
        ›
      </button>
    </div>
  )
}

interface ComparisonPanelProps {
  P: Palette
  deltaPct: number
  curTotal: number
  prevTotal: number
  curLabel: string
  prevLabel: string
  curDays: DayBucket[]
  prevDays: DayBucket[]
  range: string
  onRangeChange: (r: string) => void
}

export const ComparisonPanel: React.FC<ComparisonPanelProps> = ({
  P,
  deltaPct,
  curTotal,
  prevTotal,
  curLabel,
  prevLabel,
  curDays,
  prevDays,
  range,
  onRangeChange,
}) => {
  const cols = 64
  const rows = 10
  const dots = useMemo(() => {
    const grid = new Array<string>(cols * rows).fill('o')
    const half = 31
    const sample = (arr: DayBucket[], count: number) => {
      if (!arr.length) return new Array<number>(count).fill(0)
      return Array.from({ length: count }, (_, i) => {
        const idx = Math.min(arr.length - 1, Math.floor((i * arr.length) / count))
        return arr[idx].requests
      })
    }
    const prevVals = sample(prevDays, half)
    const curVals = sample(curDays, half)
    const mx = Math.max(...prevVals, ...curVals, 1)

    prevVals.forEach((v, i) => {
      const h = v <= 0 ? 0 : Math.max(1, Math.round((v / mx) * rows))
      for (let k = 0; k < h; k++) grid[(rows - 1 - k) * cols + i] = 'd'
    })
    curVals.forEach((v, i) => {
      const h = v <= 0 ? 0 : Math.max(1, Math.round((v / mx) * rows))
      for (let k = 0; k < h; k++) grid[(rows - 1 - k) * cols + (half + 2 + i)] = 'n'
    })
    return grid.map((c) => codeToColor(c, P))
  }, [P, curDays, prevDays])

  const deltaStr =
    Math.abs(deltaPct) < 0.05 ? '0.0' : `${deltaPct > 0 ? '+' : ''}${deltaPct.toFixed(1)}`

  return (
    <div className="card-lg" style={{ display: 'flex', flexDirection: 'column', justifyContent: 'space-between' }}>
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'flex-start', padding: '18px 22px 10px' }}>
        <div>
          <div className="mono" style={{ fontSize: 11, letterSpacing: '0.08em', color: P.ink }}>
            REQUESTS
          </div>
          <div style={{ fontSize: 38, fontWeight: 300, letterSpacing: '-0.03em', marginTop: 4, lineHeight: 1.05 }}>
            {deltaStr}
            <span style={{ fontSize: 20, marginLeft: 3, color: P.sub }}>%</span>
          </div>
        </div>
        <div className="mono" style={{ display: 'flex', gap: 14, fontSize: 11, letterSpacing: '0.08em' }}>
          {[
            { id: '24h', label: 'DAILY' },
            { id: '7d', label: 'WEEKLY' },
            { id: '30d', label: 'MONTHLY' },
          ].map((opt) => (
            <button
              key={opt.id}
              className="mpick"
              aria-pressed={range === opt.id}
              onClick={() => onRangeChange(opt.id)}
            >
              {opt.label}
            </button>
          ))}
        </div>
      </div>

      <div style={{ borderTop: `1px solid ${P.rule}`, padding: '16px 22px 16px' }}>
        <DotGridSVG cols={cols} rows={rows} dots={dots} gap={7} radius={2.3} ariaLabel="Requests period comparison" />
        <div
          className="mono"
          style={{
            display: 'grid',
            gridTemplateColumns: '1fr 1fr',
            gap: 12,
            marginTop: 12,
            fontSize: 11,
            letterSpacing: '0.06em',
            textTransform: 'uppercase',
          }}
        >
          <span style={{ color: P.sub }}>
            {prevLabel} {fmtInt(prevTotal)}
          </span>
          <span style={{ color: P.ink }}>
            {curLabel} {fmtInt(curTotal)}
          </span>
        </div>
      </div>
    </div>
  )
}

interface StackedDotChartProps {
  P: Palette
  mode: 'tokens' | 'requests' | 'cost'
  series: { key: string; tokens: number; requests: number; cost_usd: number }[]
  buckets: {
    ts: number
    tokens: Record<string, number>
    requests: Record<string, number>
    cost_usd: Record<string, number>
  }[]
  totalLabel: string
  peakLabel: string
  currencySymbol: string
  currencyRate: number
}

export const StackedDotChart: React.FC<StackedDotChartProps> = ({
  P,
  mode,
  series,
  buckets,
  totalLabel,
  peakLabel,
  currencySymbol,
  currencyRate,
}) => {
  const [hoverIdx, setHoverIdx] = useState<number>(-1)
  const rows = 20
  const maxCols = 96

  // Downsample buckets to <= maxCols columns cleanly
  const colsData = useMemo(() => {
    if (!buckets.length) return []
    if (buckets.length <= maxCols) return buckets
    const step = buckets.length / maxCols
    return Array.from({ length: maxCols }, (_, i) => {
      const lo = Math.floor(i * step)
      const hi = Math.max(lo + 1, Math.floor((i + 1) * step))
      const merged = {
        ts: buckets[lo].ts,
        tokens: {} as Record<string, number>,
        requests: {} as Record<string, number>,
        cost_usd: {} as Record<string, number>,
      }
      for (let j = lo; j < hi; j++) {
        for (const [k, v] of Object.entries(buckets[j].tokens)) merged.tokens[k] = (merged.tokens[k] || 0) + v
        for (const [k, v] of Object.entries(buckets[j].requests)) merged.requests[k] = (merged.requests[k] || 0) + v
        for (const [k, v] of Object.entries(buckets[j].cost_usd)) merged.cost_usd[k] = (merged.cost_usd[k] || 0) + v
      }
      return merged
    })
  }, [buckets])

  const keys = series.map((s) => s.key)
  const colTotals = colsData.map((b) => {
    const map = mode === 'tokens' ? b.tokens : mode === 'requests' ? b.requests : b.cost_usd
    return Object.values(map).reduce((a, v) => a + v, 0)
  })
  const maxVal = Math.max(...colTotals, 1e-9)

  const hovered = hoverIdx >= 0 && hoverIdx < colsData.length ? colsData[hoverIdx] : null

  return (
    <div className="card">
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'baseline', marginBottom: 14 }}>
        <div>
          <div className="mono" style={{ fontSize: 11, letterSpacing: '0.08em', color: P.sub }}>
            {mode === 'tokens' ? 'TOKENS PER BUCKET' : mode === 'requests' ? 'REQUESTS PER BUCKET' : 'COST PER BUCKET'}
          </div>
          <div style={{ fontSize: 28, fontWeight: 400, letterSpacing: '-0.02em', marginTop: 2 }}>{totalLabel}</div>
        </div>
        <div className="mono" style={{ fontSize: 11, color: P.sub, letterSpacing: '0.06em' }}>
          {peakLabel}
        </div>
      </div>

      {colsData.length === 0 ? (
        <div className="empty-state">No usage recorded in this window yet.</div>
      ) : (
        <svg
          viewBox={`0 0 ${colsData.length * 8} ${rows * 8}`}
          width="100%"
          style={{ display: 'block', height: 'auto' }}
          onMouseLeave={() => setHoverIdx(-1)}
        >
          {colsData.map((b, ci) => {
            const map = mode === 'tokens' ? b.tokens : mode === 'requests' ? b.requests : b.cost_usd
            const tot = colTotals[ci]
            const litRows = tot <= 0 ? 0 : Math.max(1, Math.round((tot / maxVal) * rows))
            // Allocate stacked rows across series keys
            const rowColors = new Array<string>(rows).fill(P.off)
            if (litRows > 0) {
              let cursor = 0
              keys.forEach((k, si) => {
                const v = map[k] || 0
                if (v <= 0) return
                const h = Math.max(1, Math.round((v / tot) * litRows))
                const fill = P[SERIES_KEYS[si % SERIES_KEYS.length]]
                for (let r = 0; r < h && cursor < litRows; r++, cursor++) {
                  rowColors[rows - 1 - cursor] = fill
                }
              })
            }
            const isHover = ci === hoverIdx
            return (
              <g key={ci} onMouseEnter={() => setHoverIdx(ci)} style={{ cursor: 'crosshair' }}>
                <rect x={ci * 8} y={0} width={8} height={rows * 8} fill="transparent" />
                {rowColors.map((fill, ri) => (
                  <circle
                    key={ri}
                    cx={ci * 8 + 4}
                    cy={ri * 8 + 4}
                    r={isHover && fill !== P.off ? 2.9 : 2.35}
                    fill={fill}
                    opacity={hoverIdx >= 0 && !isHover && fill !== P.off ? 0.55 : 1}
                  />
                ))}
              </g>
            )
          })}
        </svg>
      )}

      {/* X axis dates */}
      {colsData.length > 0 && (
        <div
          className="mono"
          style={{
            display: 'flex',
            justifyContent: 'space-between',
            marginTop: 8,
            fontSize: 10.5,
            color: P.sub,
            letterSpacing: '0.06em',
          }}
        >
          {[0, 0.25, 0.5, 0.75, 1].map((frac) => {
            const idx = Math.min(colsData.length - 1, Math.floor(frac * (colsData.length - 1)))
            return <span key={frac}>{fmtShortDate(colsData[idx].ts)}</span>
          })}
        </div>
      )}

      {/* Legend + Hover breakdown */}
      <div
        className="mono"
        style={{
          display: 'flex',
          flexWrap: 'wrap',
          justifyContent: 'space-between',
          alignItems: 'center',
          gap: '8px 16px',
          marginTop: 14,
          paddingTop: 12,
          borderTop: `1px solid ${P.rule}`,
          fontSize: 11,
        }}
      >
        <div style={{ display: 'flex', flexWrap: 'wrap', gap: '6px 16px' }}>
          {series.map((s, si) => {
            const val =
              mode === 'tokens'
                ? fmtCompact(s.tokens)
                : mode === 'requests'
                ? fmtInt(s.requests)
                : fmtMoney(s.cost_usd, currencySymbol, currencyRate)
            return (
              <span key={s.key} style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
                <span
                  style={{
                    width: 6,
                    height: 6,
                    borderRadius: '50%',
                    background: P[SERIES_KEYS[si % SERIES_KEYS.length]],
                  }}
                />
                <span style={{ color: P.sub }}>{s.key}</span>
                <span style={{ color: P.ink }}>{val}</span>
              </span>
            )
          })}
        </div>
        <div style={{ color: P.sub }}>
          {hovered ? (
            <span>
              {fmtLocalDateTime(hovered.ts)} ·{' '}
              <strong style={{ color: P.ink }}>
                {mode === 'tokens'
                  ? fmtCompact(colTotals[hoverIdx]) + ' tok'
                  : mode === 'requests'
                  ? fmtInt(colTotals[hoverIdx]) + ' req'
                  : fmtMoney(colTotals[hoverIdx], currencySymbol, currencyRate)}
              </strong>
            </span>
          ) : (
            'Hover any column for its breakdown'
          )}
        </div>
      </div>
    </div>
  )
}

interface DotBarProps {
  P: Palette
  pct: number
  dots?: number
  color?: string
  leadPct?: number
  leadColor?: string
}

export const DotBar: React.FC<DotBarProps> = ({ P, pct, dots = 36, color, leadPct, leadColor }) => {
  const clamped = Math.max(0, Math.min(100, pct))
  const fill = color || P.on
  if (leadPct !== undefined) {
    const totalLit = clamped <= 0 ? 0 : Math.max(1, Math.round((clamped / 100) * dots))
    const leadClamped = Math.max(0, Math.min(clamped, leadPct))
    const leadLit = leadClamped <= 0 ? 0 : Math.min(totalLit, Math.max(1, Math.round((leadClamped / 100) * dots)))
    const lColor = leadColor || P.dim
    return (
      <svg viewBox={`0 0 ${dots * 6} 8`} width="100%" height={8} style={{ display: 'block', maxWidth: dots * 6 }}>
        {Array.from({ length: dots }, (_, i) => {
          let c = P.off
          if (i < leadLit) c = lColor
          else if (i < totalLit) c = fill
          return <circle key={i} cx={i * 6 + 3} cy={4} r={2} fill={c} />
        })}
      </svg>
    )
  }
  const lit = clamped <= 0 ? 0 : Math.max(1, Math.round((clamped / 100) * dots))
  return (
    <svg viewBox={`0 0 ${dots * 6} 8`} width="100%" height={8} style={{ display: 'block', maxWidth: dots * 6 }}>
      {Array.from({ length: dots }, (_, i) => (
        <circle key={i} cx={i * 6 + 3} cy={4} r={2} fill={i < lit ? fill : P.off} />
      ))}
    </svg>
  )
}

interface HealthMatrixProps {
  P: Palette
  overallRate: number
  rows: { label: string; cells: { ts: number; requests: number; errors: number; success_rate: number; state: string }[] }[]
}

export const HealthMatrix: React.FC<HealthMatrixProps> = ({ P, overallRate, rows }) => {
  const [tip, setTip] = useState<string>('')
  const cols = rows[0]?.cells.length || 48

  const cellColor = (state: string) => {
    if (state === 'ok') return P.dim
    if (state === 'warn') return P.on
    if (state === 'bad') return P.accent
    return P.off
  }

  return (
    <div className="card" style={{ display: 'flex', flexDirection: 'column', justifyContent: 'space-between' }}>
      <div>
        <div className="card-head">
          <span className="card-label">REQUEST HEALTH</span>
          <span className="card-meta">{rows.length} DAYS · 30-MIN WINDOWS</span>
        </div>
        <div style={{ fontSize: 28, fontWeight: 400, margin: '4px 0 14px' }}>
          {overallRate.toFixed(2)}%
        </div>
        <svg viewBox={`0 0 ${cols * 10} ${rows.length * 11}`} width="100%" style={{ display: 'block', height: 'auto' }}>
          {rows.map((row, ri) =>
            row.cells.map((c, ci) => (
              <circle
                key={`${ri}-${ci}`}
                cx={ci * 10 + 5}
                cy={ri * 11 + 5}
                r={3.5}
                fill={cellColor(c.state)}
                style={{ cursor: 'pointer' }}
                onMouseEnter={() =>
                  setTip(
                    c.requests === 0
                      ? `${row.label} ${new Date(c.ts).toISOString().slice(11, 16)} UTC · idle`
                      : `${row.label} ${new Date(c.ts).toISOString().slice(11, 16)} UTC · ${c.requests} req, ${c.errors} err (${c.success_rate.toFixed(1)}%)`
                  )
                }
                onMouseLeave={() => setTip('')}
              />
            ))
          )}
        </svg>
        <div className="mono" style={{ display: 'flex', justifyContent: 'space-between', fontSize: 10, color: P.sub, marginTop: 6 }}>
          <span>00</span>
          <span>06</span>
          <span>12</span>
          <span>18</span>
          <span>24</span>
        </div>
      </div>

      <div className="mono" style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginTop: 12, paddingTop: 10, borderTop: `1px solid ${P.rule}`, fontSize: 10.5, color: P.sub }}>
        <div style={{ display: 'flex', gap: 12 }}>
          <span><span style={{ color: P.dim }}>●</span> OK</span>
          <span><span style={{ color: P.on }}>●</span> 95–99%</span>
          <span><span style={{ color: P.accent }}>●</span> &lt;95%</span>
          <span><span style={{ color: P.off }}>●</span> IDLE</span>
        </div>
        <span>{tip || (rows.length ? `Rows: ${rows[0].label} → ${rows[rows.length - 1].label}` : '')}</span>
      </div>
    </div>
  )
}

interface RequestsHistogramProps {
  P: Palette
  buckets: { ts: number; success: number; errors: number }[]
  total: number
  successCount: number
  errorCount: number
}

export const RequestsHistogram: React.FC<RequestsHistogramProps> = ({
  P,
  buckets,
  total,
  successCount,
  errorCount,
}) => {
  const [hover, setHover] = useState<number>(-1)
  const rows = 14
  const maxVal = Math.max(...buckets.map((b) => b.success + b.errors), 1)
  const hBucket = hover >= 0 && hover < buckets.length ? buckets[hover] : null

  return (
    <div className="card" style={{ marginBottom: 16 }}>
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'baseline', marginBottom: 12 }}>
        <div>
          <div className="mono" style={{ fontSize: 11, color: P.sub, letterSpacing: '0.08em' }}>
            REQUESTS PER BUCKET
          </div>
          <div style={{ fontSize: 28, fontWeight: 400, marginTop: 2 }}>{fmtInt(total)}</div>
        </div>
        <div className="mono" style={{ fontSize: 11, color: P.sub, letterSpacing: '0.06em' }}>
          MATCHING FILTERS · ERRORS IN ACCENT
        </div>
      </div>

      <svg
        viewBox={`0 0 ${Math.max(buckets.length, 1) * 8} ${rows * 8}`}
        width="100%"
        style={{ display: 'block', height: 'auto' }}
        onMouseLeave={() => setHover(-1)}
      >
        {buckets.map((b, ci) => {
          const sum = b.success + b.errors
          const totRows = sum <= 0 ? 0 : Math.max(1, Math.round((sum / maxVal) * rows))
          const errRows = b.errors > 0 ? Math.max(1, Math.round((b.errors / sum) * totRows)) : 0
          const okRows = Math.max(0, totRows - errRows)
          return (
            <g key={ci} onMouseEnter={() => setHover(ci)} style={{ cursor: 'crosshair' }}>
              <rect x={ci * 8} y={0} width={8} height={rows * 8} fill="transparent" />
              {Array.from({ length: rows }, (_, ri) => {
                const fromBottom = rows - 1 - ri
                let fill = P.off
                if (fromBottom < okRows) fill = P.dim
                else if (fromBottom < totRows) fill = P.accent
                return (
                  <circle
                    key={ri}
                    cx={ci * 8 + 4}
                    cy={ri * 8 + 4}
                    r={ci === hover && fill !== P.off ? 2.9 : 2.3}
                    fill={fill}
                  />
                )
              })}
            </g>
          )
        })}
      </svg>

      {buckets.length > 0 && (
        <div
          className="mono"
          style={{
            display: 'flex',
            justifyContent: 'space-between',
            marginTop: 8,
            fontSize: 10,
            color: P.sub,
            letterSpacing: '0.06em',
          }}
        >
          {[0, 0.25, 0.5, 0.75, 1].map((frac) => {
            const idx = Math.min(buckets.length - 1, Math.floor(frac * (buckets.length - 1)))
            return <span key={frac}>{fmtShortDate(buckets[idx].ts)}</span>
          })}
        </div>
      )}

      <div className="mono" style={{ display: 'flex', justifyContent: 'space-between', marginTop: 12, paddingTop: 10, borderTop: `1px solid ${P.rule}`, fontSize: 11, color: P.sub }}>
        <div style={{ display: 'flex', gap: 16 }}>
          <span><span style={{ color: P.dim }}>●</span> SUCCESS <strong style={{ color: P.ink }}>{fmtInt(successCount)}</strong></span>
          <span><span style={{ color: P.accent }}>●</span> ERROR <strong style={{ color: P.ink }}>{fmtInt(errorCount)}</strong></span>
        </div>
        <span>
          {hBucket
            ? `${fmtLocalDateTime(hBucket.ts)} · ${hBucket.success} ok, ${hBucket.errors} err`
            : 'Hover a bucket'}
        </span>
      </div>
    </div>
  )
}

interface DotScatterPlotProps {
  P: Palette
  points: { model: string; ttft_ms: number; duration_ms: number }[]
  models: string[]
  p95TTFT: number
  p95Total: number
}

export const DotScatterPlot: React.FC<DotScatterPlotProps> = ({
  P,
  points,
  models,
  p95TTFT,
  p95Total,
}) => {
  const cols = 48
  const rows = 20
  const minLog = Math.log10(100) // 100ms
  const maxLog = Math.log10(180_000) // 3m
  const toNorm = (ms: number) => {
    const clamped = Math.max(100, Math.min(180_000, ms))
    return (Math.log10(clamped) - minLog) / (maxLog - minLog)
  }

  const grid = useMemo(() => {
    const g = new Array<string>(cols * rows).fill(P.off)
    const p95X = Math.round(toNorm(p95TTFT || 100) * (cols - 1))
    const p95Y = rows - 1 - Math.round(toNorm(p95Total || 100) * (rows - 1))

    // Dotted p95 guides
    if (p95TTFT > 0) {
      for (let r = 0; r < rows; r += 2) g[r * cols + p95X] = P.guide
    }
    if (p95Total > 0) {
      for (let c = 0; c < cols; c += 2) g[p95Y * cols + c] = P.guide
    }

    points.forEach((pt) => {
      const c = Math.max(0, Math.min(cols - 1, Math.round(toNorm(pt.ttft_ms) * (cols - 1))))
      const r = rows - 1 - Math.max(0, Math.min(rows - 1, Math.round(toNorm(pt.duration_ms) * (rows - 1))))
      const mi = Math.max(0, models.indexOf(pt.model))
      g[r * cols + c] = P[SERIES_KEYS[mi % SERIES_KEYS.length]]
    })
    return g
  }, [P, points, models, p95TTFT, p95Total])

  return (
    <div className="card">
      <div className="card-head">
        <span className="card-label">TTFT VS TOTAL TIME</span>
        <span className="card-meta">{points.length} SAMPLES · LOG SCALES</span>
      </div>
      <div style={{ fontSize: 26, fontWeight: 400, margin: '4px 0 12px' }}>
        p95 {fmtDuration(p95TTFT)} / {fmtDuration(p95Total)}
      </div>
      <DotGridSVG cols={cols} rows={rows} dots={grid} gap={7} radius={2.2} ariaLabel="TTFT vs total latency scatter" />
      <div className="mono" style={{ display: 'flex', justifyContent: 'space-between', fontSize: 10, color: P.sub, marginTop: 6 }}>
        <span>0.1s</span>
        <span>1s</span>
        <span>5s</span>
        <span>30s</span>
        <span>3m</span>
      </div>
      <div className="mono" style={{ display: 'flex', flexWrap: 'wrap', gap: '6px 14px', marginTop: 12, paddingTop: 10, borderTop: `1px solid ${P.rule}`, fontSize: 10.5, color: P.sub }}>
        {models.slice(0, 4).map((m, i) => (
          <span key={m}>
            <span style={{ color: P[SERIES_KEYS[i % SERIES_KEYS.length]] }}>●</span> {m}
          </span>
        ))}
        <span style={{ marginLeft: 'auto' }}>Dotted guides: p95 TTFT / total</span>
      </div>
    </div>
  )
}

interface TrafficHeatmapProps {
  P: Palette
  peakLabel: string
  maxCount: number
  days: string[]
  grid: number[][]
}

export const TrafficHeatmap: React.FC<TrafficHeatmapProps> = ({
  P,
  peakLabel,
  maxCount,
  days,
  grid,
}) => {
  const [tip, setTip] = useState('')
  const heatColor = (v: number) => {
    if (v <= 0 || maxCount <= 0) return P.off
    const r = v / maxCount
    if (r > 0.8) return P.s2
    if (r > 0.6) return P.s1
    if (r > 0.4) return P.s3
    if (r > 0.2) return P.s4
    return P.s5
  }
  return (
    <div className="card" style={{ display: 'flex', flexDirection: 'column', justifyContent: 'space-between' }}>
      <div>
        <div className="card-head">
          <span className="card-label">WHEN TRAFFIC HAPPENS</span>
          <span className="card-meta">REQUESTS · WEEKDAY × HOUR</span>
        </div>
        <div style={{ fontSize: 26, fontWeight: 400, margin: '4px 0 14px' }}>{peakLabel}</div>
        <svg viewBox={`0 0 ${24 * 14} ${7 * 14}`} width="100%" style={{ display: 'block', height: 'auto' }}>
          {grid.map((row, d) =>
            row.map((val, h) => (
              <circle
                key={`${d}-${h}`}
                cx={h * 14 + 7}
                cy={d * 14 + 7}
                r={5.2}
                fill={heatColor(val)}
                style={{ cursor: 'pointer' }}
                onMouseEnter={() => setTip(`${days[d]} ${String(h).padStart(2, '0')}:00 UTC · ${fmtInt(val)} req`)}
                onMouseLeave={() => setTip('')}
              />
            ))
          )}
        </svg>
        <div className="mono" style={{ display: 'flex', justifyContent: 'space-between', fontSize: 10, color: P.sub, marginTop: 6 }}>
          <span>00</span>
          <span>06</span>
          <span>12</span>
          <span>18</span>
          <span>24</span>
        </div>
      </div>
      <div className="mono" style={{ display: 'flex', justifyContent: 'space-between', marginTop: 12, paddingTop: 10, borderTop: `1px solid ${P.rule}`, fontSize: 10.5, color: P.sub }}>
        <span>● QUIET → ● BUSY</span>
        <span>{tip || 'Rows: Sun → Sat'}</span>
      </div>
    </div>
  )
}

interface BurndownChartProps {
  P: Palette
  points: { ts: number; remaining_pct: number; projected: boolean }[]
  remainingPct?: number
  windowLabel: string
}

export const BurndownChart: React.FC<BurndownChartProps> = ({
  P,
  points,
  remainingPct,
  windowLabel,
}) => {
  const cols = 64
  const rows = 16
  const dots = useMemo(() => {
    const grid = new Array<string>(cols * rows).fill(P.off)
    if (!points.length) return grid
    for (let c = 0; c < cols; c++) {
      const idx = Math.min(points.length - 1, Math.floor((c / Math.max(cols - 1, 1)) * (points.length - 1)))
      const pt = points[idx]
      const fillRows = Math.round((Math.max(0, Math.min(100, pt.remaining_pct)) / 100) * rows)
      const topRow = Math.max(0, rows - fillRows)
      for (let r = topRow; r < rows; r++) {
        if (pt.projected) {
          if (r === topRow) grid[r * cols + c] = P.accent
        } else {
          grid[r * cols + c] = r === topRow ? P.on : P.dim
        }
      }
    }
    return grid
  }, [P, points])

  return (
    <div className="card">
      <div className="card-head">
        <span className="card-label">REMAINING QUOTA / BUDGET</span>
        <span className="card-meta">{windowLabel}</span>
      </div>
      <div style={{ fontSize: 28, fontWeight: 400, margin: '4px 0 12px' }}>
        {remainingPct !== undefined ? `${Math.round(remainingPct)}%` : 'Unmetered'}
      </div>
      <DotGridSVG cols={cols} rows={rows} dots={dots} gap={7} radius={2.2} ariaLabel="Quota burn-down chart" />
      <div className="mono" style={{ display: 'flex', justifyContent: 'space-between', marginTop: 12, paddingTop: 10, borderTop: `1px solid ${P.rule}`, fontSize: 10.5, color: P.sub }}>
        <div style={{ display: 'flex', gap: 14 }}>
          <span><span style={{ color: P.on }}>●</span> REMAINING</span>
          <span><span style={{ color: P.accent }}>●</span> PROJECTED</span>
        </div>
        <span>{points.length ? `${points.length} samples` : 'Configure a budget or quota adapter to track burn-down'}</span>
      </div>
    </div>
  )
}

interface PerPercentChartProps {
  P: Palette
  slices: { pct_point: number; value_usd: number; tokens: number; requests: number }[]
  mode: 'value' | 'tokens' | 'requests'
  medianVal: number
  currencySymbol: string
  currencyRate: number
}

export const PerPercentChart: React.FC<PerPercentChartProps> = ({
  P,
  slices,
  mode,
  medianVal,
  currencySymbol,
  currencyRate,
}) => {
  const [hover, setHover] = useState(-1)
  const rows = 16
  const vals = slices.map((s) => (mode === 'value' ? s.value_usd : mode === 'tokens' ? s.tokens : s.requests))
  const maxVal = Math.max(...vals, 1e-9)
  const medRow = mode === 'value' && medianVal > 0 ? rows - 1 - Math.round((medianVal / maxVal) * (rows - 1)) : -1

  return (
    <div className="card">
      <div className="card-head">
        <span className="card-label">
          {mode === 'value' ? 'API VALUE PER 1%' : mode === 'tokens' ? 'TOKENS PER 1%' : 'REQUESTS PER 1%'}
        </span>
        <span className="card-meta">ONE COLUMN PER PERCENTAGE SLICE</span>
      </div>
      <div style={{ fontSize: 26, fontWeight: 400, margin: '4px 0 12px' }}>
        {mode === 'value' && medianVal > 0
          ? `median ${fmtMoney(medianVal, currencySymbol, currencyRate)}`
          : `${slices.length} slices`}
      </div>
      {slices.length === 0 ? (
        <div className="empty-state">No cycle slices yet.</div>
      ) : (
        <svg
          viewBox={`0 0 ${slices.length * 9} ${rows * 8}`}
          width="100%"
          style={{ display: 'block', height: 'auto' }}
          onMouseLeave={() => setHover(-1)}
        >
          {slices.map((s, ci) => {
            const v = vals[ci]
            const h = v <= 0 ? 0 : Math.max(1, Math.round((v / maxVal) * rows))
            const isPeak = v >= maxVal * 0.85
            return (
              <g key={s.pct_point} onMouseEnter={() => setHover(ci)} style={{ cursor: 'crosshair' }}>
                <rect x={ci * 9} y={0} width={9} height={rows * 8} fill="transparent" />
                {Array.from({ length: rows }, (_, ri) => {
                  const fromBottom = rows - 1 - ri
                  let fill = P.off
                  if (fromBottom < h) fill = isPeak ? P.accent : P.on
                  else if (ri === medRow && ci % 2 === 0) fill = P.guide
                  return <circle key={ri} cx={ci * 9 + 4.5} cy={ri * 8 + 4} r={2.4} fill={fill} />
                })}
              </g>
            )
          })}
        </svg>
      )}
      <div className="mono" style={{ display: 'flex', justifyContent: 'space-between', marginTop: 10, fontSize: 10.5, color: P.sub }}>
        <span>100% → {slices.length ? `${slices[slices.length - 1].pct_point}%` : '0%'}</span>
        <span>
          {hover >= 0 && slices[hover]
            ? `${slices[hover].pct_point}% slice · ${fmtMoney(slices[hover].value_usd, currencySymbol, currencyRate)} · ${fmtCompact(slices[hover].tokens)} tok · ${slices[hover].requests} req`
            : 'Hover a column'}
        </span>
      </div>
    </div>
  )
}
