// Consume only our fragment before the router and page telemetry see it.
// Registration never waits on the campaign collector.
export function receivePromotion() {
  if (location.pathname !== '/register' || !location.hash.startsWith('#promo=')) return
  const token = location.hash.slice(7)
  try {
    history.replaceState(history.state, '', location.pathname + location.search)
  } catch {
    return
  }
  if (!/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(token)) return
  let claimed = false
  const claim = () => {
    if (document.visibilityState !== 'visible') return
    document.removeEventListener('visibilitychange', claim)
    if (claimed || location.pathname !== '/register') return
    claimed = true
    void fetch('/api/v1/promotion/claim', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-Promotion-Claim': '1' },
      body: JSON.stringify({ token }),
      redirect: 'error',
      keepalive: true
    }).catch(() => {})
  }
  return () => {
    if (claimed || location.pathname !== '/register') return
    document.addEventListener('visibilitychange', claim)
    claim()
  }
}
