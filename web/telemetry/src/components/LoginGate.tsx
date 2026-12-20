import React, { useState } from 'react'
import { api } from '../lib/api'

interface LoginGateProps {
  onSuccess: () => void
  viewerLoginEnabled?: boolean
}

export const LoginGate: React.FC<LoginGateProps> = ({ onSuccess, viewerLoginEnabled }) => {
  const [key, setKey] = useState('')
  const [err, setErr] = useState('')
  const [loading, setLoading] = useState(false)

  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    setErr('')
    setLoading(true)
    try {
      await api.login(key)
      onSuccess()
    } catch (ex) {
      setErr(ex instanceof Error ? ex.message : 'Authentication failed')
    } finally {
      setLoading(false)
    }
  }

  return (
    <div
      style={{
        minHeight: '100vh',
        display: 'grid',
        placeItems: 'center',
        padding: 24,
      }}
    >
      <form
        onSubmit={submit}
        className="card"
        style={{ width: '100%', maxWidth: 420, padding: 28, display: 'flex', flexDirection: 'column', gap: 16 }}
      >
        <div className="mono" style={{ fontSize: 11, letterSpacing: '0.08em', color: 'var(--sub)' }}>
          ROUTER TELEMETRY CONSOLE
        </div>
        <h1 className="hero-title" style={{ fontSize: 30 }}>
          Sign in to monitor.
        </h1>
        <p style={{ margin: 0, fontSize: 13, color: 'var(--sub)', lineHeight: 1.5 }}>
          {viewerLoginEnabled ? (
            <>
              Enter the telemetry admin key or a scoped client API key to view your usage.
              Records are strictly metadata-only.
            </>
          ) : (
            <>
              Enter the telemetry admin key configured under <code className="mono">[telemetry].admin_key</code>.
              Records are strictly metadata-only.
            </>
          )}
        </p>
        <div>
          <label className="field-label" htmlFor="admin-key">
            {viewerLoginEnabled ? 'Admin Key or Scoped API Key' : 'Admin Key'}
          </label>
          <input
            id="admin-key"
            type="password"
            className="field-input"
            value={key}
            onChange={(e) => setKey(e.target.value)}
            placeholder={
              viewerLoginEnabled
                ? 'Admin key or scoped client API key…'
                : 'Enter admin key…'
            }
            autoFocus
          />
        </div>
        {err && (
          <div className="mono" style={{ color: 'var(--accent)', fontSize: 11.5 }}>
            {err}
          </div>
        )}
        <button type="submit" className="btn-primary" disabled={loading || !key.trim()}>
          {loading ? 'VERIFYING…' : 'UNLOCK CONSOLE'}
        </button>
      </form>
    </div>
  )
}
