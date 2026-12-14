import { QueryClient } from '@tanstack/react-query'
import { afterEach, expect, it, vi } from 'vitest'

import { Route } from '@/routes/_authenticated/playground'
import { useAuthStore } from '@/stores/auth-store'

afterEach(() => {
  useAuthStore.getState().auth.reset()
  vi.unstubAllGlobals()
})

it.each([false, null, 'true', undefined, new Error('offline')])(
  'ignores an old true snapshot when current status is %s',
  async (value) => {
    vi.stubGlobal('localStorage', {
      getItem: () => JSON.stringify({ playground_enabled: true }),
      removeItem: () => {},
      setItem: () => {},
    })
    const client = new QueryClient()
    client.setQueryData(['status'], { playground_enabled: true })
    const fetch = vi.spyOn(client, 'fetchQuery')
    if (value instanceof Error) fetch.mockRejectedValueOnce(value)
    else fetch.mockResolvedValueOnce({ playground_enabled: value })
    const guard = Route.options.beforeLoad
    if (!guard) throw new Error('guard missing')
    await expect(
      guard({ context: { queryClient: client } } as Parameters<typeof guard>[0])
    ).rejects.toMatchObject({ options: { to: '/dashboard' } })
  }
)
