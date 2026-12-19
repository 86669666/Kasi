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
import {
  focusManager,
  QueryClient,
  QueryClientProvider,
} from '@tanstack/react-query'
import { act, cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import {
  AxiosError,
  type AxiosResponse,
  type InternalAxiosRequestConfig,
} from 'axios'
import { createInstance, type i18n } from 'i18next'
import { I18nextProvider } from 'react-i18next'
import { afterEach, beforeEach, expect, test } from 'vitest'

import { PlatformOrganizationDirectorySection } from '@/features/system-settings/operations/platform-organization-directory'
import { OrganizationTaskScope } from '@/features/usage-logs/components/organization-task-scope'
import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { OrganizationBillingCard } from '../billing-card'
import { MyOrganizationsCard } from '../my-organizations-card'

const originalAdapter = api.defaults.adapter
let client: QueryClient
let language: i18n
let calls: InternalAxiosRequestConfig[]
let handler: (config: InternalAxiosRequestConfig) => Promise<AxiosResponse>

function login(id: number, sid = `session-${id}`, role = 1) {
  useAuthStore.getState().auth.setBundle({
    user: { id, username: `user-${id}`, role },
    access_token: `fixture-${id}`,
    token_type: 'Bearer',
    access_expires_at: 1900000000,
    session: {
      sid,
      current: true,
      login_method: 'password',
      ip: '',
      user_agent: '',
      created_at: 1,
      last_active_at: 1,
      expires_at: 1900000000,
    },
  })
}

function response(
  config: InternalAxiosRequestConfig,
  data: unknown,
  status = 200
): AxiosResponse {
  const result = {
    data,
    status,
    statusText: String(status),
    headers: {},
    config,
  }
  if (status >= 400) {
    throw new AxiosError(
      'fixture rejected',
      undefined,
      config,
      undefined,
      result
    )
  }
  return result
}

function page(names: string[], next: string | null = null) {
  return {
    success: true,
    data: {
      items: names.map((name, index) => ({
        org_id: String(index + 1),
        name,
        my_role: ['owner', 'admin', 'member'][index % 3],
      })),
      limit: 20,
      next_after_id: next,
    },
  }
}

function show(component = <MyOrganizationsCard />) {
  render(
    <I18nextProvider i18n={language}>
      <QueryClientProvider client={client}>{component}</QueryClientProvider>
    </I18nextProvider>
  )
}

beforeEach(async () => {
  language = createInstance()
  await language.init({
    lng: 'en',
    fallbackLng: 'en',
    resources: { en: { translation: {} } },
    interpolation: { escapeValue: false },
  })
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  login(1)
  calls = []
  handler = async (config) => response(config, page(['Org A']))
  api.defaults.adapter = async (config) => {
    calls.push(config)
    return handler(config)
  }
})

afterEach(() => {
  cleanup()
  client.clear()
  api.defaults.adapter = originalAdapter
  useAuthStore.getState().auth.reset()
})

test('lists only server memberships, roles and keyset pages without a global organization selector', async () => {
  const names = [
    'Owner org',
    'Admin org',
    'Member org',
    ...Array.from({ length: 17 }, (_, i) => `Other ${i}`),
  ]
  handler = async (config) =>
    response(
      config,
      config.params.after_id === '0' ? page(names, '20') : page(['Last org'])
    )
  show()
  expect(await screen.findByText('Owner org')).toBeVisible()
  for (const role of [
    'Organization owner',
    'Organization administrator',
    'Organization member',
  ]) {
    expect(screen.getAllByText(role).length).toBeGreaterThan(0)
  }
  expect(screen.getByRole('button', { name: 'Previous' })).toBeDisabled()
  await userEvent.click(screen.getByRole('button', { name: 'Next' }))
  expect(await screen.findByText('Last org')).toBeVisible()
  expect(screen.queryByText('Owner org')).not.toBeInTheDocument()
  expect(screen.getByRole('button', { name: 'Next' })).toBeDisabled()
  await userEvent.click(screen.getByRole('button', { name: 'Previous' }))
  expect(await screen.findByText('Owner org')).toBeVisible()
  expect(calls.map((call) => call.params.after_id)).toEqual(['0', '20', '0'])
  for (const call of calls) {
    expect(call.url).toBe('/api/organizations')
    expect(call.params.limit).toBe(20)
    expect(call.params.org_id).toBeUndefined()
    expect(call.headers.has('X-Organization-Id')).toBe(false)
    expect(call.method).toBe('get')
    expect(call.data).toBeUndefined()
  }
})

test('a root with no memberships sees an empty member directory instead of a global directory', async () => {
  login(1, 'root-session', 100)
  handler = async (config) => response(config, page([]))
  show()
  expect(await screen.findByText('No accessible organizations')).toBeVisible()
  expect(screen.getByRole('button', { name: 'Next' })).toBeDisabled()
  expect(
    screen.getByRole('button', { name: 'Create organization' })
  ).toBeEnabled()
  expect(
    screen.queryByRole('button', { name: /spend|switch/i })
  ).not.toBeInTheDocument()
})

test.each(['403', 'business', 'malformed', 'cursor'] as const)(
  'a %s response is unavailable and never interpreted as membership',
  async (kind) => {
    handler = async (config) => {
      if (kind === '403') {
        return response(
          config,
          { success: false, code: 'ORG_FORBIDDEN', message: 'fixture' },
          403
        )
      }
      if (kind === 'business') {
        return response(config, { success: false, message: 'fixture' })
      }
      if (kind === 'cursor') return response(config, page(['Org A'], '0'))
      return response(config, {
        success: true,
        data: {
          items: [{ org_id: '1', name: 'forbidden', my_role: 'root' }],
          limit: 20,
          next_after_id: null,
        },
      })
    }
    show()
    expect(
      await screen.findByText('Unable to load organizations')
    ).toBeVisible()
    expect(
      screen.queryByText('No accessible organizations')
    ).not.toBeInTheDocument()
    expect(screen.queryByText('forbidden')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Retry' })).toBeEnabled()
  }
)

test('an old HTTP response cannot populate another actor or a later return to the original actor', async () => {
  let release: (() => void) | undefined
  let first = true
  handler = async (config) => {
    const actor = useAuthStore.getState().auth.user?.id
    if (first) {
      first = false
      await new Promise<void>((resolve) => {
        release = resolve
      })
      return response(config, page(['Old actor A']))
    }
    return response(config, page([actor === 2 ? 'Actor B' : 'Fresh actor A']))
  }
  show()
  await waitFor(() => expect(release).toBeDefined())
  act(() => login(2))
  expect(await screen.findByText('Actor B')).toBeVisible()
  act(() => login(1))
  expect(await screen.findByText('Fresh actor A')).toBeVisible()
  await act(async () => {
    release?.()
  })
  expect(screen.queryByText('Old actor A')).not.toBeInTheDocument()
  expect(screen.queryByText('Actor B')).not.toBeInTheDocument()
  expect(
    JSON.stringify(client.getQueriesData({ queryKey: ['organizations'] }))
  ).not.toContain('Old actor A')
})

test('logout removes visible memberships and the new session restarts at the first cursor', async () => {
  handler = async (config) =>
    response(
      config,
      config.params.after_id === '0'
        ? page(['First org'], '20')
        : page(['Later org'])
    )
  show()
  await screen.findByText('First org')
  await userEvent.click(screen.getByRole('button', { name: 'Next' }))
  await screen.findByText('Later org')
  act(() => useAuthStore.getState().auth.reset())
  expect(screen.queryByText('Later org')).not.toBeInTheDocument()
  expect(screen.queryByText('My organizations')).not.toBeInTheDocument()
  act(() => login(1, 'new-session'))
  expect(await screen.findByText('First org')).toBeVisible()
  expect(calls.at(-1)?.params.after_id).toBe('0')
})

test('a denied refresh hides previously visible memberships while pending and after failure', async () => {
  show()
  await screen.findByText('Org A')
  let release: (() => void) | undefined
  handler = async (config) => {
    await new Promise<void>((resolve) => {
      release = resolve
    })
    return response(
      config,
      { success: false, code: 'ORG_FORBIDDEN', message: 'fixture' },
      403
    )
  }
  await userEvent.click(screen.getByRole('button', { name: 'Refresh' }))
  await waitFor(() => expect(release).toBeDefined())
  expect(screen.queryByText('Org A')).not.toBeInTheDocument()
  await act(async () => {
    release?.()
  })
  expect(await screen.findByText('Unable to load organizations')).toBeVisible()
  expect(screen.queryByText('Org A')).not.toBeInTheDocument()
})

test('no dashboard session makes no directory request', () => {
  useAuthStore.getState().auth.reset()
  show()
  expect(calls).toHaveLength(0)
  expect(screen.queryByText('My organizations')).not.toBeInTheDocument()
})

test('keyboard refresh and locale changes preserve the organization name', async () => {
  handler = async (config) => response(config, page(['🌍'.repeat(64)]))
  language.addResourceBundle('zh', 'translation', {
    'My organizations': '我的组织',
  })
  show()
  expect(await screen.findByText('🌍'.repeat(64))).toBeVisible()
  const refresh = screen.getByRole('button', { name: 'Refresh' })
  refresh.focus()
  await userEvent.keyboard('{Enter}')
  await waitFor(() => expect(calls.length).toBe(2))
  await act(async () => {
    await language.changeLanguage('zh')
  })
  expect(screen.getAllByText('我的组织').length).toBeGreaterThan(0)
  expect(screen.getByText('🌍'.repeat(64))).toBeVisible()
})

test('audit: refocusing hides stale memberships and publishes a refreshed empty directory', async () => {
  show()
  await screen.findByText('Org A')
  let release: (() => void) | undefined
  handler = async (config) => {
    await new Promise<void>((resolve) => {
      release = resolve
    })
    return response(config, page([]))
  }
  act(() => focusManager.setFocused(false))
  act(() => focusManager.setFocused(true))
  await waitFor(() => expect(release).toBeDefined())
  expect(screen.queryByText('Org A')).not.toBeInTheDocument()
  await act(async () => release?.())
  expect(await screen.findByText('No accessible organizations')).toBeVisible()
  focusManager.setFocused(undefined)
})

test('audit: network failure remains unavailable and keyboard retry can recover', async () => {
  handler = async (config) => {
    throw new AxiosError('network unavailable', 'ERR_NETWORK', config)
  }
  show()
  expect(await screen.findByText('Unable to load organizations')).toBeVisible()
  expect(
    screen.queryByText('No accessible organizations')
  ).not.toBeInTheDocument()
  handler = async (config) => response(config, page(['Recovered organization']))
  screen.getByRole('button', { name: 'Retry' }).focus()
  await userEvent.keyboard('{Enter}')
  expect(await screen.findByText('Recovered organization')).toBeVisible()
})

test('audit: a same-actor new session cannot receive a delayed old-session directory', async () => {
  let release: (() => void) | undefined
  let first = true
  handler = async (config) => {
    if (first) {
      first = false
      await new Promise<void>((resolve) => {
        release = resolve
      })
      return response(config, page(['Old session membership']))
    }
    return response(config, page(['New session membership']))
  }
  show()
  await waitFor(() => expect(release).toBeDefined())
  act(() => login(1, 'replacement-session'))
  expect(await screen.findByText('New session membership')).toBeVisible()
  await act(async () => release?.())
  expect(screen.queryByText('Old session membership')).not.toBeInTheDocument()
  expect(
    JSON.stringify(client.getQueriesData({ queryKey: ['organizations'] }))
  ).not.toContain('Old session membership')
})

test('audit: long Chinese and unspaced English names retain wrapping and row reflow contracts', async () => {
  const chinese = '组织'.repeat(32)
  const english = 'W'.repeat(64)
  handler = async (config) => response(config, page([chinese, english]))
  show()
  for (const name of [chinese, english]) {
    const text = await screen.findByText(name)
    expect(text).toBeVisible()
    expect(text).toHaveClass('min-w-0', 'break-all')
    expect(text.closest('li')).toHaveClass('min-w-0', 'flex-wrap')
  }
})

test('a new platform name search starts at the first page; leaving Root clears the directory', async () => {
  login(6, 'root-session', ROLE.SUPER_ADMIN)
  handler = async (config) => {
    const after = config.params.after_id
    const name =
      config.params.name ?? (after === '0' ? 'First studio' : 'Last studio')
    return response(config, {
      success: true,
      data: {
        items: [
          {
            organization_id: after === '0' ? '10' : '20',
            owner_user_id: '9007199254740993',
            name,
            created_at: 1,
            active_members: 2,
            self_disabled: false,
            platform_disabled: after !== '0',
            dissolved: false,
          },
        ],
        next_after_id: after === '0' && !config.params.name ? '10' : null,
      },
    })
  }
  show(<PlatformOrganizationDirectorySection />)
  expect(await screen.findByText('First studio')).toBeVisible()
  await userEvent.click(screen.getByRole('button', { name: 'Next' }))
  expect(await screen.findByText('Last studio')).toBeVisible()
  expect(screen.getByText('Disabled by platform')).toBeVisible()
  const owner = screen.getByLabelText('Owner user ID')
  await userEvent.type(owner, 'abc')
  expect(screen.getByRole('button', { name: 'Search' })).toBeDisabled()
  expect(screen.getByText('Enter a valid user ID')).toBeVisible()
  expect(screen.getByText('Last studio')).toBeVisible()
  await userEvent.clear(owner)
  await userEvent.type(owner, '9007199254740993')
  const exact = '\uFEFFAmber'
  await userEvent.type(screen.getByLabelText('Exact organization name'), exact)
  await userEvent.click(screen.getByRole('button', { name: 'Search' }))
  expect(await screen.findByRole('cell', { name: 'Amber' })).toBeVisible()
  expect(calls.at(-1)?.params).toMatchObject({
    name: exact,
    owner_user_id: '9007199254740993',
    include_owner: true,
    after_id: '0',
  })
  expect(screen.queryByText('Last studio')).not.toBeInTheDocument()
  act(() => login(1))
  expect(screen.queryByRole('table')).not.toBeInTheDocument()
})

test('creation retries an unconfirmed name with the same key and refreshes the directory', async () => {
  const keys: string[] = []
  handler = async (c) => {
    if (c.method === 'post') {
      expect(c.url).toBe('/api/organizations')
      expect(JSON.parse(c.data)).toEqual({ name: 'North' })
      keys.push(String(c.headers.get('Idempotency-Key')))
      if (keys.length === 1) throw new Error('lost')
      return response(c, {
        success: true,
        data: {
          action: 'create',
          organization_id: '1',
          object_kind: 'organization',
          object_id: '1',
          revision: '1',
          event_id: '3',
          status: null,
          generation: null,
        },
      })
    }
    return response(c, page(keys.length === 2 ? ['North'] : []))
  }
  show()
  const user = userEvent.setup()
  await user.click(
    await screen.findByRole('button', { name: 'Create organization' })
  )
  await user.type(
    screen.getByRole('textbox', { name: 'Organization name' }),
    'North'
  )
  await user.click(screen.getByRole('button', { name: 'Create' }))
  await screen.findByRole('alert')
  await user.click(screen.getByRole('button', { name: 'Create' }))
  expect(await screen.findByText('North')).toBeVisible()
  expect(keys[0]).toMatch(/^[a-f0-9-]{36}$/)
  expect(keys[1]).toBe(keys[0])
})

test('shared subscription shows the organization funding split and expired access without granting member controls', async () => {
  const user = userEvent.setup()
  const policy = {
    id: '2',
    monthly: '1000000',
    single: '500000',
    daily: '0',
    input_rate: '1',
    output_rate: '1',
    model: 'mock',
    channel_id: '0',
  }
  handler = async (config) =>
    response(config, {
      success: true,
      data: {
        role: 'member',
        revision: '1',
        policy,
        budget: policy,
        entries: null,
        subscription_active: false,
        subscription: {
          id: '7',
          total: '1000000',
          used: '500000',
          held: '0',
          ends_at: 1700000000,
          wallet_overflow: false,
        },
        charges: [
          {
            id: '9',
            model: 'mock',
            state: 'refunded',
            input: 238,
            output: 0,
            refunded_at: 1797717422,
            settled_at: 1797717222,
            user_id: '1',
            actual: '1000000',
            reserved: '1500000',
            period_id: '7',
            oauth: true,
            subscription_amount: '500000',
            wallet_amount: '500000',
          },
        ],
      },
    })
  show(<OrganizationBillingCard />)
  await user.type(screen.getByPlaceholderText('Organization ID'), '15')
  await user.click(screen.getByRole('button', { name: 'View' }))
  expect(
    await screen.findByText(/Shared subscription #7 · Expired/)
  ).toBeInTheDocument()
  expect(screen.getByText(/Subscription only/)).toBeInTheDocument()
  expect(screen.getByText(/Input tokens 238.*Output tokens 0/)).toBeVisible()
  expect(screen.getByText(/Settled .*Refunded /)).toBeVisible()
  expect(
    screen.getByText(/OAuth.*Refunded.*Subscription #7.*Wallet/)
  ).toBeInTheDocument()
  expect(
    screen.queryByRole('button', { name: 'Activate shared subscription' })
  ).not.toBeInTheDocument()
})

test('root reviews one pending charge at a time and preserves filters across short pages', async () => {
  login(6, 'root', 100)
  const user = userEvent.setup()
  const policy = {
    id: '2',
    monthly: '1000000',
    single: '500000',
    daily: '0',
    input_rate: '1',
    output_rate: '1',
    model: 'mock',
    channel_id: '12',
  }
  handler = async (config) => {
    const older = config.params?.after_id === '9'
    const dispatch = {
      actor: '1',
      state: 'dispatched',
      reserved: '500000',
      period_id: '0',
      subscription_reserved: '0',
      dispatched_at: '1700000000',
    }
    return response(config, {
      success: true,
      data: {
        role: 'root',
        revision: '1',
        policy,
        budget: policy,
        entries: config.params?.wallet_after_id
          ? [{ id: '8', kind: 'settle', amount: '700000' }]
          : [{ id: '11', kind: 'credit', amount: '1000000' }],
        wallet_next_after_id: config.params?.wallet_after_id ? undefined : '11',
        next_after_id: older ? undefined : '9',
        charges: [
          {
            id: older ? '8' : '9',
            model: 'mock',
            state: 'dispatched',
            user_id: '1',
            actual: '0',
            reserved: '500000',
            dispatch,
            channel_id: '12',
            reviewable: older,
            history: null,
          },
        ],
      },
    })
  }
  show(<OrganizationBillingCard />)
  await user.type(screen.getByPlaceholderText('Organization ID'), '15')
  await user.click(screen.getByRole('button', { name: 'Pending charges' }))
  await screen.findByText(/#9 ·/)
  await user.click(screen.getByRole('button', { name: 'Older wallet entries' }))
  expect(await screen.findByText(/#8 settle/)).toBeVisible()
  expect(calls.at(-1)?.params).toMatchObject({
    pending: '1',
    wallet_after_id: '11',
  })
  expect(screen.queryByRole('button', { name: 'Settle' })).toBeNull()
  await user.click(screen.getByRole('button', { name: 'Next' }))
  await user.click(await screen.findByRole('button', { name: 'Settle' }))
  expect(calls.at(-1)?.params).toMatchObject({ pending: '1', after_id: '9' })
  const confirm = screen.getByRole('button', { name: 'Confirm' })
  expect(confirm).toBeDisabled()
  await user.type(screen.getByLabelText('Evidence reference'), 'ticket-12')
  await user.type(screen.getByLabelText('Actual cost (USD)'), '2')
  expect(confirm).toBeDisabled()
  await user.clear(screen.getByLabelText('Actual cost (USD)'))
  await user.type(screen.getByLabelText('Actual cost (USD)'), '0.25')
  expect(confirm).toBeEnabled()
  await user.click(screen.getByRole('button', { name: 'Cancel' }))
  await user.click(screen.getByRole('button', { name: 'Release hold' }))
  expect(screen.getByLabelText('Evidence reference')).toHaveValue('')
})

test('owner recovers an invalid key by issuance request ID and can revoke but cannot enable it', async () => {
  const user = userEvent.setup()
  const policy = {
    id: '2',
    monthly: '100',
    single: '10',
    daily: '0',
    input_rate: '1',
    output_rate: '1',
    model: 'mock',
    channel_id: '0',
  }
  const request = '12345678-1234-4123-8123-123456789abc'
  handler = async (config) =>
    response(config, {
      success: true,
      data: {
        role: 'owner',
        revision: '1',
        policy,
        budget: policy,
        entries: null,
        charges: null,
        keys: [
          {
            id: '81',
            user_id: '3',
            model: 'mock',
            scope: 'chat',
            quota: '100',
            remaining: '10',
            state: 'invalid',
            expires_at: 1900000000,
          },
        ],
        key_receipt:
          config.params?.key_request_id === request
            ? { id: '81', state: 'invalid' }
            : undefined,
      },
    })
  show(<OrganizationBillingCard />)
  await user.type(screen.getByPlaceholderText('Organization ID'), '15')
  await user.click(screen.getByRole('button', { name: 'View' }))
  await user.type(
    await screen.findByLabelText('Key issuance request ID'),
    request
  )
  await user.click(screen.getByRole('button', { name: 'Check issuance' }))
  expect(await screen.findByText(/Revoke key #81/)).toBeVisible()
  expect(screen.queryByRole('button', { name: 'Enable' })).toBeNull()
  expect(screen.getByRole('button', { name: 'Revoke' })).toBeEnabled()
})

test('lost chat response retains the same lookup ID without sending again', async () => {
  const user = userEvent.setup()
  const policy = {
    id: '20',
    monthly: '20000',
    single: '10000',
    daily: '0',
    model: 'test',
    input_rate: '1',
    output_rate: '1',
    channel_id: '10',
  }
  let sent = ''
  handler = async (config) => {
    if (config.url?.endsWith('/chat/completions')) {
      sent = JSON.parse(config.data).request_id
      return response(config, { success: false }, 502)
    }
    if (config.url?.endsWith('/request-status')) {
      return response(config, {
        success: true,
        data: {
          request_id: sent,
          organization_id: '15',
          charge_id: '42',
          state: 'dispatched',
          reserved: '999',
          actual: '0',
        },
      })
    }
    return response(config, {
      success: true,
      data: {
        role: 'member',
        revision: '3',
        policy,
        budget: policy,
        entries: null,
        charges: null,
      },
    })
  }
  show(<OrganizationBillingCard />)
  await user.type(screen.getByPlaceholderText('Organization ID'), '15')
  await user.click(screen.getByRole('button', { name: 'View' }))
  await user.type(await screen.findByLabelText('Message'), 'local fixture')
  await user.click(screen.getByRole('button', { name: 'Send' }))
  expect(await screen.findByLabelText('Request ID')).toHaveValue(sent)
  await user.click(
    await screen.findByRole('button', { name: 'Check request status' })
  )
  expect(await screen.findByText(/#42 · Pending reconciliation/)).toBeVisible()
  expect(
    calls.filter((c) => c.url?.endsWith('/chat/completions'))
  ).toHaveLength(1)
  expect(
    JSON.parse(calls.find((c) => c.url?.endsWith('/request-status'))?.data)
  ).toEqual({ request_id: sent, source: 'dashboard' })
})

test('organization common logs separate pending subscription holds and member usage from personal charges', async () => {
  const policy = {
    id: '1',
    monthly: '50000000',
    daily: '5000000',
    single: '500000',
    model: 'mock',
    channel_id: '0',
    input_rate: '1',
    output_rate: '1',
  }
  handler = async (config) =>
    config.url?.endsWith('/billing')
      ? response(config, {
          success: true,
          data: {
            role: 'member',
            revision: '1',
            policy,
            budget: policy,
            entries: null,
            member_usage: {
              monthly_used: '0',
              monthly_held: '1028',
              daily_used: '0',
              daily_held: '1028',
            },
            charges: [
              {
                id: '1',
                state: 'dispatched',
                model: 'mock',
                oauth: true,
                user_id: '1',
                period_id: '1',
                subscription_amount: '1028',
                wallet_amount: '0',
                actual: '0',
                reserved: '1028',
                created_at: 1797717422,
                input: 0,
                output: 0,
              },
            ],
          },
        })
      : response(config, page(['Studio']))
  show(
    <OrganizationTaskScope common>
      <span>Personal logs</span>
    </OrganizationTaskScope>
  )
  const user = userEvent.setup()
  await user.click(await screen.findByRole('combobox', { name: 'View scope' }))
  await user.click(await screen.findByRole('option', { name: 'Studio #1' }))
  expect(
    await screen.findByText(/Pending reconciliation.*0.002056.*Subscription #1/)
  ).toBeVisible()
  expect(
    screen.getByText(/Input tokens.*Unknown.*Output tokens.*Unknown/)
  ).toBeVisible()
  expect(
    screen.getByText(/Monthly budget.*Remaining.*99\.997944/)
  ).toBeVisible()
  expect(screen.getByText(/Daily limit.*Remaining.*9\.997944/)).toBeVisible()
  expect(screen.queryByText('Personal logs')).toBeNull()
  expect(screen.getByText(/Actual Unknown/)).toBeVisible()
  await user.click(screen.getByRole('combobox', { name: 'View scope' }))
  await user.click(await screen.findByRole('option', { name: 'Personal' }))
  expect(screen.getByText('Personal logs')).toBeVisible()
  expect(screen.queryByText(/Pending reconciliation/)).toBeNull()
})
