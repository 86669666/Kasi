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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, render, screen, waitFor } from '@testing-library/react'
import { expect, test, vi } from 'vitest'

import { About } from '@/features/about'
import * as aboutApi from '@/features/about/api'
import { Home } from '@/features/home'
import { useHomePageContent } from '@/features/home/hooks'

vi.mock('@/components/layout/components/public-header', () => ({
  PublicHeader: () => <header>Site navigation</header>,
}))
vi.mock('@/features/home/components', () => ({}))
vi.mock(
  '@/components/layout',
  async () => import('@/components/layout/components/public-layout')
)
vi.mock('@/features/home/hooks', () => ({ useHomePageContent: vi.fn() }))

test('the local V6 homepage owns navigation but external homepages keep the site header', () => {
  vi.mocked(useHomePageContent).mockReturnValue({
    content: '',
    isUrl: false,
    isLoaded: false,
  })
  const { rerender, container } = render(<Home />)
  expect(screen.queryByRole('banner')).not.toBeInTheDocument()
  const content = `${window.location.origin}/brand/kasi-v6.html`
  vi.mocked(useHomePageContent).mockReturnValue({
    content,
    isUrl: true,
    isLoaded: true,
  })
  rerender(<Home />)
  expect(screen.getByRole('contentinfo')).toHaveTextContent(
    'Frontend design and development by New API contributors.'
  )
  expect(container.querySelector('iframe')).toHaveAttribute('src', content)
  expect(screen.queryByRole('banner')).not.toBeInTheDocument()
  vi.mocked(useHomePageContent).mockReturnValue({
    content: 'https://example.org/brand/kasi-v6.html',
    isUrl: true,
    isLoaded: true,
  })
  rerender(<Home />)
  expect(screen.getByRole('banner')).toBeInTheDocument()
})

test.each([true, false])(
  'about page with its own V6 header: %s',
  async (standalone) => {
    const client = new QueryClient({
      defaultOptions: { queries: { staleTime: Infinity } },
    })
    const request = vi
      .spyOn(aboutApi, 'getAboutContent')
      .mockImplementation(() => new Promise(() => {}))
    render(
      <QueryClientProvider client={client}>
        <About />
      </QueryClientProvider>
    )
    expect(screen.queryByRole('banner')).not.toBeInTheDocument()
    expect(request).toHaveBeenCalled()
    await act(async () => {
      client.setQueryData(['about-content'], {
        data: standalone
          ? '<div data-kasi-v6="about"><header>About</header></div>'
          : '<p>About</p>',
      })
    })
    expect(screen.getByRole('link', { name: /Full source/ })).toHaveAttribute(
      'href',
      'https://github.com/86669666/Kasi'
    )
    await waitFor(() =>
      expect(Boolean(screen.queryByRole('banner'))).toBe(!standalone)
    )
  }
)
