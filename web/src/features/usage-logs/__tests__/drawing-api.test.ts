import { expect, test, vi } from 'vitest'

import { api } from '@/lib/api'

import { getAllMidjourneyLogs, getUserMidjourneyLogs } from '../api'

test('only personal drawing history requests private image paths', async () => {
  const get = vi.spyOn(api, 'get').mockResolvedValue({ data: {} })
  try {
    await getUserMidjourneyLogs({ mj_id: 'a&b' })
    await getAllMidjourneyLogs({})
    const [personal, admin] = get.mock.calls.map(
      ([path]) => new URL(path, 'https://example.org')
    )
    expect(personal.pathname).toBe('/api/mj/self')
    expect(personal.searchParams.get('mj_id')).toBe('a&b')
    expect(personal.searchParams.get('image_view')).toBe('private')
    expect(admin.pathname).toBe('/api/mj')
    expect(admin.searchParams.has('image_view')).toBe(false)
  } finally {
    get.mockRestore()
  }
})
