/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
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
