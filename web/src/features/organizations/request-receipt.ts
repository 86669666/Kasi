import { v4 as uuid, validate } from 'uuid'

// Only the opaque request ID survives reload. The prompt, SID and name
// never enter storage. An ambiguous request must not acquire a new ID.
export async function pendingRequest(
  identity: { actorId: number; sid: string },
  action: 'create' | 'task',
  orgId: string,
  text: string,
  signal: AbortSignal
) {
  const binding = JSON.stringify([
    identity.actorId,
    identity.sid,
    action,
    orgId,
    text,
  ])
  const digest = await crypto.subtle.digest(
    'SHA-256',
    new TextEncoder().encode(binding)
  )
  signal.throwIfAborted()
  const key = `organization.request.v1.${Array.from(
    new Uint8Array(digest),
    (b) => b.toString(16).padStart(2, '0')
  ).join('')}`
  const previous = sessionStorage.getItem(key)
  const id = previous ?? uuid()
  if (!validate(id)) throw new Error('Invalid request receipt')
  if (!previous) sessionStorage.setItem(key, id)
  return {
    id,
    retry: previous !== null,
    clear() {
      if (sessionStorage.getItem(key) === id) sessionStorage.removeItem(key)
    },
  }
}
