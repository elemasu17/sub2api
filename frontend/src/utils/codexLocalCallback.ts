export function localCallback(value: unknown): string | null {
  if (typeof value !== 'string') return null
  const match = /^http:\/\/127\.0\.0\.1:(\d{4,5})\/codex\/callback\?code=([A-Za-z0-9_-]{43})&state=([A-Za-z0-9_-]{43})$/.exec(value)
  if (!match || Number(match[1]) < 1024 || Number(match[1]) > 65535 || String(Number(match[1])) !== match[1]) return null
  return value
}
