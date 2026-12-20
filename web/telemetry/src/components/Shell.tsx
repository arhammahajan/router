import React from 'react'
import { api, type CurrencyInfo, type DayBucket, type PeriodInfo } from '../lib/api'
import { Palette, fmtDateRange } from '../lib/dotmatrix'
import { PeriodStrip } from './DotMatrix'

export type NavTab = 'overview' | 'requests' | 'targets' | 'analytics'
export type LiveState = 'live' | 'reconnecting' | 'paused'

interface ShellProps {
  P: Palette
  theme: 'dark' | 'light'
  onToggleTheme: () => void
  tab: NavTab
  onNavigate: (tab: NavTab) => void
  hero: React.ReactNode
  period?: PeriodInfo
  range: string
  onRangeChange: (r: string) => void
  endMS?: number
  onStepPeriod?: (dir: -1 | 1) => void
  dailyStrip?: DayBucket[]
  showPeriodStrip?: boolean
  showRangePicker?: boolean
  currency: string
  currencies: Record<string, CurrencyInfo>
  onCurrencyChange: (code: string) => void
  authRequired: boolean
  onLogout: () => void
  isViewer?: boolean
  viewerLabel?: string
  onOpenManage?: () => void
  liveState?: LiveState
  onToggleLive?: () => void
  exportParams?: Record<string, string | number | undefined>
  children: React.ReactNode
}

export const Shell: React.FC<ShellProps> = ({
  P,
  theme,
  onToggleTheme,
  tab,
  onNavigate,
  hero,
  period,
  range,
  onRangeChange,
  endMS,
  onStepPeriod,
  dailyStrip = [],
  showPeriodStrip = true,
  showRangePicker = true,
  currency,
  currencies,
  onCurrencyChange,
  authRequired,
  onLogout,
  isViewer = false,
  viewerLabel,
  onOpenManage,
  liveState = 'live',
  onToggleLive,
  exportParams,
  children,
}) => {
  const csvHref = api.exportCSVUrl({ range, end: endMS, ...exportParams })
  const liveLabel = liveState === 'paused' ? 'PAUSED' : liveState === 'reconnecting' ? 'SYNC' : 'LIVE'
  const liveTitle =
    liveState === 'paused'
      ? 'Auto-refresh paused — click to resume live updates'
      : liveState === 'reconnecting'
      ? 'Reconnecting live stream — click to pause'
      : 'Live auto-updates active — click to pause'

  return (
    <div className="page-wrap">
      <div className="header-top">
        <div style={{ minWidth: 0, flex: 1 }}>{hero}</div>

        <div className="header-right">
          <nav className="mnav" aria-label="Primary navigation">
            <button aria-current={tab === 'overview' ? 'page' : undefined} onClick={() => onNavigate('overview')}>
              OVERVIEW
            </button>
            <button aria-current={tab === 'requests' ? 'page' : undefined} onClick={() => onNavigate('requests')}>
              REQUESTS
            </button>
            {!isViewer && (
              <button aria-current={tab === 'targets' ? 'page' : undefined} onClick={() => onNavigate('targets')}>
                TARGETS
              </button>
            )}
            <button aria-current={tab === 'analytics' ? 'page' : undefined} onClick={() => onNavigate('analytics')}>
              ANALYTICS
            </button>
            <span className="sep" />
            {onToggleLive && (
              <button
                className={`live-toggle ${liveState}`}
                onClick={onToggleLive}
                title={liveTitle}
                aria-pressed={liveState !== 'paused'}
              >
                <span className={`live-dot ${liveState === 'live' ? 'blink' : ''}`} />
                {liveLabel}
              </button>
            )}
            {isViewer && viewerLabel && (
              <span className="viewer-badge" title={`Scoped viewer: ${viewerLabel}`}>
                VIEWER · {viewerLabel}
              </span>
            )}
            {!isViewer && onOpenManage && (
              <button onClick={onOpenManage} title="Manage pricing & database">
                MANAGE
              </button>
            )}
            <a href={csvHref} download>
              EXPORT CSV ↓
            </a>
            <button onClick={onToggleTheme} title="Toggle dark/light theme">
              {theme === 'dark' ? 'LIGHT' : 'DARK'}
            </button>
            {Object.keys(currencies).length > 1 && (
              <select
                className="filter-select"
                value={currency}
                onChange={(e) => onCurrencyChange(e.target.value)}
                aria-label="Currency"
                style={{ fontSize: 11, opacity: 0.7 }}
              >
                {Object.keys(currencies)
                  .sort()
                  .map((code) => (
                    <option key={code} value={code}>
                      {code}
                    </option>
                  ))}
              </select>
            )}
            {authRequired && (
              <button onClick={onLogout} title="Sign out">
                LOCK
              </button>
            )}
          </nav>

          {showRangePicker && (
            <div className="range-bar">
              {(['24h', '7d', '30d', '90d'] as const).map((r) => (
                <button
                  key={r}
                  className="mpick"
                  aria-pressed={range === r}
                  onClick={() => onRangeChange(r)}
                >
                  {r.toUpperCase()}
                </button>
              ))}
            </div>
          )}

          {period && (
            <div className="date-display">
              <div className="date-main">{fmtDateRange(period.start_ms, period.end_ms)}</div>
              <div className="date-vs">
                vs {fmtDateRange(period.prev_start_ms, period.prev_end_ms)}
              </div>
            </div>
          )}
        </div>
      </div>

      {showPeriodStrip && onStepPeriod && (
        <PeriodStrip
          P={P}
          rangeLabel={range.toUpperCase()}
          days={dailyStrip}
          onStep={onStepPeriod}
          canStepForward={Boolean(endMS && endMS < Date.now() - 60_000)}
        />
      )}

      {children}
    </div>
  )
}
