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
import { QueryClientProvider, QueryClient } from '@tanstack/react-query'
import { render, screen, cleanup } from '@testing-library/react'
import { expect, it, vi, afterEach } from 'vitest'

import { SidebarProvider, SidebarMenu } from '@/components/ui/sidebar'

import { ChatPresetsItem } from '../chat-presets-item'

vi.mock('@tanstack/react-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@tanstack/react-router')>()),
  useLocation: () => '/test',
  useNavigate: () => vi.fn(),
}))
afterEach(cleanup)
it('links to the only direct preset without a key or a frame', async () => {
  const client = new QueryClient()
  client.setQueryData(['status'], {
    direct_chat_origin: 'https://chat.example.org/',
    chats: [{ 对话: 'direct:https://chat.example.org/' }],
  })
  render(
    <QueryClientProvider client={client}>
      <SidebarProvider>
        <SidebarMenu>
          <ChatPresetsItem item={{ title: '对话', type: 'chat-presets' }} />
        </SidebarMenu>
      </SidebarProvider>
    </QueryClientProvider>
  )
  const link = await screen.findByRole('link', { name: '对话' })
  expect(link.getAttribute('href')).toBe('https://chat.example.org/')
  expect(link.getAttribute('rel')).toContain('noreferrer')
  expect(document.querySelector('iframe')).toBeNull()
  expect(
    client
      .getQueryCache()
      .getAll()
      .map((q) => q.queryKey)
  ).toEqual([['status']])
})
