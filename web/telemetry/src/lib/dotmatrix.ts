export interface Palette {
  ground: string
  card: string
  border: string
  off: string
  dim: string
  on: string
  ink: string
  sub: string
  accent: string
  rule: string
  s1: string
  s2: string
  s3: string
  s4: string
  s5: string
  guide: string
  hover: string
}

export function getPalette(theme: 'dark' | 'light'): Palette {
  if (theme === 'light') {
    return {
      ground: '#ececec',
      card: '#f7f7f7',
      border: '#e0e0e0',
      off: '#e1e1e1',
      dim: '#b4b4b4',
      on: '#3a3a3a',
      ink: '#1a1a1a',
      sub: '#7d7d7d',
      accent: '#e05a32',
      rule: '#e2e2e2',
      s1: '#2b2b2b',
      s2: '#5f5f5f',
      s3: '#8c8c8c',
      s4: '#b0b0b0',
      s5: '#cbcbcb',
      guide: '#cfcfcf',
      hover: '#ececec',
    }
  }
  return {
    ground: '#1b1a18',
    card: '#242320',
    border: '#302e2a',
    off: '#312f2b',
    dim: '#6a655d',
    on: '#e8d9bb',
    ink: '#ecdfc3',
    sub: '#9a9286',
    accent: '#f0714b',
    rule: '#33302c',
    s1: '#e8d9bb',
    s2: '#e3a882',
    s3: '#9fb59a',
    s4: '#8fa5c2',
    s5: '#b29bb6',
    guide: '#4a4640',
    hover: '#2c2a27',
  }
}

export const SERIES_KEYS = ['s1', 's2', 's3', 's4', 's5'] as const

// Exact 5x7 dot-matrix bitmap glyphs from the AI Proxy Dashboard design system.
export const GLYPHS: Record<string, string[]> = {
  '0': ['01110', '10001', '10011', '10101', '11001', '10001', '01110'],
  '1': ['00100', '01100', '00100', '00100', '00100', '00100', '01110'],
  '2': ['01110', '10001', '00001', '00010', '00100', '01000', '11111'],
  '3': ['11110', '00001', '00001', '01110', '00001', '00001', '11110'],
  '4': ['00010', '00110', '01010', '10010', '11111', '00010', '00010'],
  '5': ['11111', '10000', '11110', '00001', '00001', '10001', '01110'],
  '6': ['00110', '01000', '10000', '11110', '10001', '10001', '01110'],
  '7': ['11111', '00001', '00010', '00100', '01000', '01000', '01000'],
  '8': ['01110', '10001', '10001', '01110', '10001', '10001', '01110'],
  '9': ['01110', '10001', '10001', '01111', '00001', '00010', '01100'],
  '%': ['11001', '11010', '00010', '00100', '01000', '01011', '10011'],
  '$': ['00100', '01111', '10100', '01110', '00101', '11110', '00100'],
  '€': ['00110', '01001', '11110', '01000', '11110', '01001', '00110'],
  '£': ['00110', '01001', '01000', '11110', '01000', '01000', '11111'],
  '₹': ['11111', '00010', '11111', '00100', '01000', '00100', '00011'],
  '¥': ['10001', '01010', '11111', '00100', '11111', '00100', '00100'],
  'K': ['10001', '10010', '10100', '11000', '10100', '10010', '10001'],
  'M': ['10001', '11011', '10101', '10101', '10001', '10001', '10001'],
  'B': ['11110', '10001', '10001', '11110', '10001', '10001', '11110'],
  'D': ['11110', '10001', '10001', '10001', '10001', '10001', '11110'],
  'H': ['10001', '10001', '10001', '11111', '10001', '10001', '10001'],
  'O': ['01110', '10001', '10001', '10001', '10001', '10001', '01110'],
  'K_': ['10001', '10010', '10100', '11000', '10100', '10010', '10001'],
  's': ['00000', '00000', '01111', '10000', '01110', '00001', '11110'],
  'm': ['00000', '00000', '11010', '10101', '10101', '10101', '10101'],
  '+': ['00000', '00100', '00100', '11111', '00100', '00100', '00000'],
  '-': ['00000', '00000', '00000', '11111', '00000', '00000', '00000'],
  '/': ['00001', '00010', '00010', '00100', '01000', '01000', '10000'],
  '!': ['1', '1', '1', '1', '1', '0', '1'],
  '.': ['0', '0', '0', '0', '0', '0', '1'],
  ',': ['00', '00', '00', '00', '00', '01', '10'],
  ' ': ['00', '00', '00', '00', '00', '00', '00'],
}

export function drawTextOnGrid(
  grid: string[],
  cols: number,
  rows: number,
  text: string,
  x0: number,
  y0: number,
  code: string
): number {
  let x = x0
  for (const ch of String(text)) {
    const g = GLYPHS[ch] || GLYPHS[ch.toUpperCase()] || GLYPHS[' ']
    for (let r = 0; r < 7; r++) {
      for (let c = 0; c < g[r].length; c++) {
        const xx = x + c
        const yy = y0 + r
        if (g[r][c] === '1' && xx >= 0 && xx < cols && yy >= 0 && yy < rows) {
          grid[yy * cols + xx] = code
        }
      }
    }
    x += g[0].length + 1
  }
  return x
}

export function codeToColor(code: string, P: Palette): string {
  switch (code) {
    case 'o': return P.off
    case 'd': return P.dim
    case 'n': return P.on
    case 'a': return P.accent
    case 'g': return P.guide
    case '1': return P.s1
    case '2': return P.s2
    case '3': return P.s3
    case '4': return P.s4
    case '5': return P.s5
    default: return P.off
  }
}

export function fmtCompact(n: number): string {
  if (!Number.isFinite(n)) return '0'
  const abs = Math.abs(n)
  if (abs >= 1e9) return (n / 1e9).toFixed(2).replace(/\.00$/, '') + 'B'
  if (abs >= 1e6) return (n / 1e6).toFixed(abs >= 1e7 ? 1 : 2).replace(/\.00$/, '') + 'M'
  if (abs >= 1e3) return (n / 1e3).toFixed(abs >= 1e4 ? 1 : 2).replace(/\.00$/, '') + 'K'
  return Math.round(n).toString()
}

export function fmtInt(n: number): string {
  return Math.round(n || 0).toLocaleString('en-US')
}

export function fmtMoney(usd: number, symbol = '$', rate = 1, compact = false): string {
  const val = (usd || 0) * (rate || 1)
  if (compact) {
    if (val >= 1000) return `${symbol}${Math.round(val)}`
    if (val >= 100) return `${symbol}${val.toFixed(0)}`
    if (val >= 10) return `${symbol}${val.toFixed(1)}`
    return `${symbol}${val.toFixed(2)}`
  }
  if (val >= 100) return `${symbol}${val.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`
  if (val >= 1) return `${symbol}${val.toFixed(2)}`
  return `${symbol}${val.toFixed(3)}`
}

export function fmtDuration(ms: number): string {
  if (!ms || ms <= 0) return '0ms'
  if (ms < 1000) return `${Math.round(ms)}ms`
  if (ms < 60_000) return `${(ms / 1000).toFixed(ms >= 10_000 ? 0 : 1)}s`
  const m = Math.floor(ms / 60_000)
  const s = Math.round((ms % 60_000) / 1000)
  return `${m}m ${s}s`
}

export function fmtDurationCompact(ms: number): string {
  if (!ms || ms <= 0) return '0ms'
  if (ms < 1000) return `${Math.round(ms)}ms`
  if (ms < 100_000) return `${Math.round(ms / 1000)}s`
  return `${Math.round(ms / 60_000)}m`
}

export function fmtDateRange(startMS: number, endMS: number): string {
  const s = new Date(startMS)
  const e = new Date(Math.max(startMS, endMS - 1000))
  const fmt = (d: Date) =>
    d.toLocaleDateString('en-US', { month: 'short', day: 'numeric', timeZone: 'UTC' })
  if (s.toDateString() === e.toDateString()) return fmt(e)
  if (s.getUTCMonth() === e.getUTCMonth()) {
    return `${s.toLocaleDateString('en-US', { month: 'short', timeZone: 'UTC' })} ${s.getUTCDate()}–${e.getUTCDate()}`
  }
  return `${fmt(s)}–${fmt(e)}`
}

export function fmtTimeHMS(ts: number): string {
  return new Date(ts).toLocaleTimeString('en-US', { hour12: false })
}

export function fmtShortDate(ts: number): string {
  return new Date(ts).toLocaleDateString('en-US', { month: 'short', day: '2-digit' }).toUpperCase()
}

export function fmtLocalDateTime(ts: number): string {
  const d = new Date(ts)
  return `${d.toLocaleDateString('en-US', { month: 'short', day: '2-digit' })} ${d.toLocaleTimeString('en-US', { hour: '2-digit', minute: '2-digit', hour12: false })}`
}

export function localTZLabel(): string {
  try {
    const parts = new Intl.DateTimeFormat('en-US', { timeZoneName: 'short' }).formatToParts(new Date())
    const tz = parts.find((p) => p.type === 'timeZoneName')?.value
    if (tz) return tz.toUpperCase()
  } catch {
    // ignore
  }
  return 'LOCAL'
}

export function fmtDelta(pct: number): string {
  if (!Number.isFinite(pct) || Math.abs(pct) < 0.05) return '0%'
  return `${pct > 0 ? '+' : ''}${pct.toFixed(1)}%`
}
