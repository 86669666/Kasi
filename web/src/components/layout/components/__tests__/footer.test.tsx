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
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { render, screen } from '@testing-library/react'
import { afterEach, expect, it } from 'vitest'

import { STATUS_QUERY_KEY } from '@/lib/status-query'
import { useSystemConfigStore } from '@/stores/system-config-store'

import { Footer } from '../footer'

const client = new QueryClient({
  defaultOptions: { queries: { enabled: false } },
})

afterEach(() => {
  client.clear()
  useSystemConfigStore.setState(useSystemConfigStore.getInitialState(), true)
})

async function renderFooter(footerHtml?: string) {
  useSystemConfigStore
    .getState()
    .setConfig({ systemName: 'Example', footerHtml })
  client.setQueryData(STATUS_QUERY_KEY, {
    user_agreement_enabled: true,
    privacy_policy_enabled: true,
  })
  const router = createRouter({
    routeTree: createRootRoute({ component: () => <Footer /> }),
    history: createMemoryHistory({ initialEntries: ['/'] }),
  })
  await router.load()
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  )
  return screen.findByRole('contentinfo')
}

function expectFooterLinks() {
  expect(screen.getByRole('contentinfo')).toHaveTextContent(
    'Frontend design and development by New API contributors.'
  )
  expect(screen.getByRole('link', { name: /Full source/ })).toHaveAttribute(
    'href',
    'https://github.com/86669666/Kasi'
  )
  expect(screen.getByRole('link', { name: 'User Agreement' })).toHaveAttribute(
    'href',
    '/user-agreement'
  )
  expect(screen.getByRole('link', { name: 'Privacy Policy' })).toHaveAttribute(
    'href',
    '/privacy-policy'
  )
  expect(screen.getByRole('link', { name: 'New API' })).toHaveAttribute(
    'href',
    'https://github.com/QuantumNous/new-api'
  )
}

it('sanitizes custom markup while keeping formatting and safe new-window links', async () => {
  const footer = await renderFooter(
    '<strong onclick="">Support</strong> <a href="/help" target="_blank" rel="nofollow">Help</a>' +
      '<script type="application/json">{}</script>'
  )
  const host = footer.querySelector('.custom-footer')
  const content = host?.shadowRoot ?? host
  const label = content?.querySelector('strong')
  expect(label).toHaveTextContent('Support')
  expect(label).not.toHaveAttribute('onclick')
  expect(content?.querySelector('script')).toBeNull()
  const link = content?.querySelector('a')
  expect(link).toHaveTextContent('Help')
  expect(link).toHaveAttribute('href', '/help')
  expect(link).toHaveAttribute('target', '_blank')
  for (const token of ['nofollow', 'noopener', 'noreferrer']) {
    expect(link?.relList).toContain(token)
  }
  expectFooterLinks()
})

it('shows the default brand and copyright without custom HTML', async () => {
  const footer = await renderFooter()
  expect(footer.querySelector('.custom-footer')).toBeNull()
  expect(
    screen.getByRole('img', { name: 'Example' }).closest('a')
  ).toHaveAttribute('href', '/')
  expect(footer).toHaveTextContent(`© ${new Date().getFullYear()} Example.`)
  expectFooterLinks()
})
