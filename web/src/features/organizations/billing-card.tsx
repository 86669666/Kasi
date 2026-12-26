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
import { useQuery } from '@tanstack/react-query'
import type { TFunction } from 'i18next'
import { useEffect, useState, useRef } from 'react'
import { useTranslation } from 'react-i18next'
import { z } from 'zod'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { CopyButton } from '@/components/copy-button'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { MaskedValueDisplay } from '@/components/masked-value-display'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Switch } from '@/components/ui/switch'
import { TitledCard } from '@/components/ui/titled-card'
import {
  SecureVerificationDialog,
  useSecureVerification,
} from '@/features/auth/secure-verification'
import {
  chargeSnapshot,
  governanceOperation,
  organizationId,
} from '@/features/auth/secure-verification/api'
import { UsdQuotaInput } from '@/features/system-settings/components/usd-quota-input'
import { toIntlLocale } from '@/i18n/languages'
import {
  api,
  organizationRequestOptions,
  applyOrganizationAuthReplacement,
} from '@/lib/api'
import { formatQuotaWithCurrency } from '@/lib/currency'
import { formatNumber, formatTimestamp } from '@/lib/format'
import { requireServerSuccess } from '@/lib/server-error-message'
import { useAuthStore } from '@/stores/auth-store'

const limits = z.object({
  id: z.string(),
  monthly: z.string(),
  daily: z.string(),
  single: z.string(),
  model: z.string(),
  input_rate: z.string(),
  output_rate: z.string(),
  channel_id: z.string(),
})
const viewSchema = z.object({
  member_usage: z
    .object({
      daily_used: z.string(),
      daily_held: z.string(),
      monthly_used: z.string(),
      monthly_held: z.string(),
    })
    .optional(),
  wallet_next_after_id: organizationId.optional(),
  can_settle: z.boolean().optional(),
  key_receipt: z
    .object({
      id: organizationId,
      state: z.enum(['active', 'disabled', 'expired', 'invalid', 'revoked']),
    })
    .optional(),
  keys: z
    .array(
      z.object({
        id: organizationId,
        user_id: organizationId,
        model: z.string(),
        scope: z.enum(['chat', 'chat_stream']),
        quota: organizationId,
        remaining: z.string(),
        state: z.enum(['active', 'disabled', 'expired', 'invalid']),
        expires_at: z.number(),
      })
    )
    .optional(),
  subscription: z
    .object({
      id: organizationId,
      total: organizationId,
      used: z.string(),
      held: z.string(),
      ends_at: z.number(),
      wallet_overflow: z.boolean(),
    })
    .optional(),
  subscription_active: z.boolean().optional(),
  role: z.string(),
  revision: organizationId,
  policy: limits,
  budget: limits,
  balance: z.string().optional(),
  held: z.string().optional(),
  entries: z
    .array(
      z.object({ id: organizationId, kind: z.string(), amount: z.string() })
    )
    .nullable(),
  next_after_id: organizationId.optional(),
  charges: z
    .array(
      z.object({
        id: organizationId,
        model: z.string(),
        user_id: organizationId,
        state: z.string(),
        created_at: z.number().optional(),
        settled_at: z.number().optional(),
        refunded_at: z.number().optional(),
        released_at: z.number().optional(),
        input: z.number().optional(),
        output: z.number().optional(),
        oauth: z.boolean().optional(),
        key_id: z.string().optional(),
        period_id: z.string().optional(),
        subscription_amount: z.string().optional(),
        wallet_amount: z.string().optional(),
        actual: z.string(),
        reserved: z.string(),
        channel_id: organizationId.optional(),
        dispatch: chargeSnapshot.optional(),
        reviewable: z.boolean().optional(),
        history: z
          .array(
            z.object({
              operator: organizationId,
              at: z.number(),
              decision: z.string(),
              actual: z.string(),
              evidence: z.string(),
              event_id: organizationId,
            })
          )
          .nullish(),
      })
    )
    .nullable(),
})
type View = z.infer<typeof viewSchema>
const money = (v: string | number) =>
  formatQuotaWithCurrency(Number(v), {
    digitsLarge: 6,
    digitsSmall: 6,
    abbreviate: false,
  })
type Charge = NonNullable<View['charges']>[number]
function chargeLabel(t: TFunction, state: string) {
  switch (state) {
    case 'dispatched':
      return t('Pending reconciliation')
    case 'reserved':
      return t('Reserved')
    case 'released':
      return t('Hold released')
    case 'settled':
      return t('Settled')
    case 'refunded':
      return t('Refunded')
    default:
      return t('Unknown')
  }
}
function MemberBudget({ view }: { view: View }) {
  const { t } = useTranslation()
  const usage = view.member_usage
  if (!usage || view.budget.id === '0') return null
  return (
    <div className='grid gap-1 text-sm break-words'>
      {(['monthly', 'daily'] as const).map((period) => {
        const limit = Number(view.budget[period])
        const used = Number(usage[`${period}_used`])
        const held = Number(usage[`${period}_held`])
        const unlimited = period === 'daily' && limit === 0
        return (
          <p key={period}>
            {t('Member')} ·{' '}
            {period === 'monthly'
              ? t('Monthly budget (USD)')
              : t('Daily limit (USD)')}{' '}
            {unlimited ? t('Unlimited') : money(limit)} · {t('Used')}{' '}
            {money(used)} · {t('Reserved')} {money(held)} · {t('Remaining')}{' '}
            {unlimited
              ? t('Unlimited')
              : money(Math.max(0, limit - used - held))}
          </p>
        )
      })}
    </div>
  )
}
function ChargeDetails({ row }: { row: Charge }) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const pending = row.state === 'reserved' || row.state === 'dispatched'
  const confirmed = row.state === 'settled' || row.state === 'refunded'
  const known = confirmed && Number(row.input) > 0
  let source = row.model ? t('Dashboard') : t('Unknown')
  if (row.oauth) source = 'OAuth'
  else if (row.key_id && row.key_id !== '0') {
    source = `${t('API Key')} #${row.key_id}`
  }
  return (
    <div className='min-w-0 space-y-1 text-sm wrap-anywhere'>
      <p>
        #{row.id} · {t('User ID')} {row.user_id} · {row.model || t('Unknown')} ·{' '}
        {source} · {chargeLabel(t, row.state)}{' '}
        {money(confirmed ? row.actual : row.reserved)}
        {row.subscription_amount && row.wallet_amount && (
          <>
            {' '}
            · {t('Subscription')} {row.period_id !== '0' && `#${row.period_id}`}{' '}
            {money(row.subscription_amount)} · {t('Wallet')}{' '}
            {money(row.wallet_amount)}
          </>
        )}
      </p>
      <p>
        {t('Reserved')} {money(row.reserved)}
        {confirmed && (
          <>
            {' '}
            · {t('Actual')} {money(row.actual)}
          </>
        )}
        {row.state === 'refunded' && (
          <>
            {' '}
            · {t('Refund')} {money(row.actual)}
          </>
        )}
        {pending && (
          <>
            {' '}
            · {t('Actual')} {t('Unknown')}
          </>
        )}
      </p>
      <p>
        {t('Input tokens')}{' '}
        {known ? formatNumber(row.input, locale) : t('Unknown')} ·{' '}
        {t('Output tokens')}{' '}
        {known && row.output != null
          ? formatNumber(row.output, locale)
          : t('Unknown')}
      </p>
      <p className='text-muted-foreground text-xs'>
        {!!row.created_at && (
          <>
            {t('Time')} {formatTimestamp(row.created_at)}
          </>
        )}
        {!!row.settled_at && (
          <>
            {' '}
            · {t('Settled')} {formatTimestamp(row.settled_at)}
          </>
        )}
        {!!row.released_at && (
          <>
            {' '}
            · {t('Hold released')} {formatTimestamp(row.released_at)}
          </>
        )}
        {!!row.refunded_at && (
          <>
            {' '}
            · {t('Refunded')} {formatTimestamp(row.refunded_at)}
          </>
        )}
      </p>
    </div>
  )
}

export function OrganizationChargeLog(props: {
  actorId: number
  sid: string
  orgId: string
}) {
  const { t } = useTranslation()
  const [cursor, setCursor] = useState('')
  const query = useQuery({
    queryKey: [
      'organizations',
      props.actorId,
      props.sid,
      props.orgId,
      'charge-log',
      cursor,
    ],
    queryFn: async ({ signal }) => {
      const res = await api.get(
        `/api/organizations/${organizationId.parse(props.orgId)}/billing`,
        {
          ...organizationRequestOptions(
            { userId: props.actorId, sid: props.sid },
            signal
          ),
          params: cursor ? { after_id: cursor } : {},
        }
      )
      return viewSchema.parse(requireServerSuccess(res.data).data)
    },
    gcTime: 0,
    retry: false,
    meta: { errorToast: false },
  })
  if (query.isFetching) return <LoadingState />
  const view = query.data
  if (!view || query.isError) {
    return (
      <ErrorState
        title={t('Unable to load charges')}
        onRetry={() => void query.refetch()}
      />
    )
  }
  return (
    <div className='h-full overflow-auto'>
      <TitledCard title={t('Organization billing')}>
        <div className='space-y-3'>
          <MemberBudget view={view} />
          <Button
            variant='outline'
            onClick={() => (cursor ? setCursor('') : void query.refetch())}
          >
            {t('Refresh')}
          </Button>
          {!view.charges?.length && <p>{t('No records')}</p>}
          {view.charges?.map((row) => (
            <div key={row.id} className='border-t pt-3'>
              <ChargeDetails row={row} />
            </div>
          ))}
          {view.next_after_id && (
            <Button
              variant='outline'
              onClick={() => setCursor(view.next_after_id ?? '')}
            >
              {t('Next')}
            </Button>
          )}
        </div>
      </TitledCard>
    </div>
  )
}

function ChargeReview({
  org,
  row,
  run,
}: {
  org: string
  row: Charge
  run: (action: string, params: Record<string, string>) => Promise<void>
}) {
  const { t } = useTranslation()
  const [decision, choose] = useState<'settle' | 'release' | 'refund'>()
  const [evidence, setEvidence] = useState('')
  const [cost, setCost] = useState(Number.NaN)
  const labels = {
    settle: t('Settle'),
    release: t('Release hold'),
    refund: t('Refund'),
  }
  const reset = () => {
    choose(undefined)
    setEvidence('')
    setCost(Number.NaN)
  }
  const valid =
    /^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,95}$/.test(evidence) &&
    (decision !== 'settle' ||
      (Number.isSafeInteger(cost) && cost > 0 && cost <= Number(row.reserved)))
  if (!row.dispatch) return null
  return (
    <>
      <div className='grid w-full gap-1 text-xs wrap-anywhere'>
        <span>
          {t('Channel')} #{row.channel_id} ·{' '}
          {formatTimestamp(Number(row.dispatch.dispatched_at))}
        </span>
        {row.history?.map((h) => (
          <span key={h.event_id}>
            #{h.event_id} · {formatTimestamp(h.at)} · {t('Operator')} #
            {h.operator} · {h.decision} {money(h.actual)} · {h.evidence}
          </span>
        ))}
      </div>
      {row.state === 'settled' && Number(row.actual) > 0 && (
        <Button
          type='button'
          variant='outline'
          onClick={() => choose('refund')}
        >
          {labels.refund}
        </Button>
      )}
      {row.reviewable && (
        <>
          <Button
            type='button'
            variant='outline'
            onClick={() => choose('settle')}
          >
            {labels.settle}
          </Button>
          <Button
            type='button'
            variant='outline'
            onClick={() => choose('release')}
          >
            {labels.release}
          </Button>
        </>
      )}
      {row.state === 'dispatched' &&
        !row.reviewable &&
        Number(row.dispatch.dispatched_at) > 0 && (
          <span>
            {t('Review after')}{' '}
            {formatTimestamp(Number(row.dispatch.dispatched_at) + 900)}
          </span>
        )}
      {decision && (
        <ConfirmDialog
          open
          onOpenChange={(open) => {
            if (!open) reset()
          }}
          title={labels[decision]}
          desc={
            <div className='grid gap-2 wrap-anywhere'>
              <span>
                {t('Organization ID')} #{org} · {t('Charge ID')} #{row.id} ·{' '}
                {t('User ID')} #{row.user_id} · {row.model}
              </span>
              <strong>
                {decision === 'refund' ? t('Refund') : t('Reserved')}{' '}
                {money(decision === 'refund' ? row.actual : row.reserved)}
              </strong>
              <span>
                {t(
                  'Check upstream billing first. A timeout or 502 does not prove zero cost.'
                )}
              </span>
            </div>
          }
          disabled={!valid}
          confirmText={t('Confirm')}
          handleConfirm={() => {
            if (!valid) return
            void run(
              decision === 'refund' ? 'billing_refund' : 'billing_resolve',
              {
                charge_id: row.id,
                evidence,
                decision,
                actual: {
                  refund: row.actual,
                  release: '0',
                  settle: String(cost),
                }[decision],
              }
            )
            reset()
          }}
        >
          {decision === 'settle' && (
            <label>
              {t('Actual cost (USD)')}
              <UsdQuotaInput value={cost} onChange={setCost} />
            </label>
          )}
          <label>
            {t('Evidence reference')}
            <Input
              maxLength={96}
              placeholder='ticket-123'
              value={evidence}
              onChange={(e) => setEvidence(e.target.value)}
            />
          </label>
        </ConfirmDialog>
      )}
    </>
  )
}
export function OrganizationBillingCard({
  chatOnly = false,
}: { chatOnly?: boolean } = {}) {
  const { auth } = useAuthStore()
  if (!auth.user || !auth.session) return null
  return (
    <Billing
      key={auth.user.id}
      userId={auth.user.id}
      sid={auth.session.sid}
      root={!chatOnly && auth.user.role === 100}
      chatOnly={chatOnly}
    />
  )
}
function Billing({
  userId,
  sid,
  root,
  chatOnly,
}: {
  userId: number
  sid: string
  root: boolean
  chatOnly: boolean
}) {
  const { t } = useTranslation()
  const verify = useSecureVerification()
  const [org, setOrg] = useState('')
  const [lookup, setLookup] = useState('')
  const [filter, setFilter] = useState<Record<string, string>>({})
  const [view, setView] = useState<View>()
  const [fields, setFields] = useState<Record<string, string>>({})
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [secret, setSecret] = useState('')
  const [request, setRequest] = useState('')
  const [source, setSource] = useState('dashboard')
  const [status, setStatus] = useState('')
  const requestStorage = `organization.chat-request.${userId}.${org}`
  const [answer, setAnswer] = useState('')
  const expected = useRef('')
  const running = useRef<AbortController | null>(null)
  const credit = useRef('')
  const [issuance, setIssuance] = useState('')
  const [pendingKey, setPendingKey] = useState('')
  const [retryKey, setRetryKey] = useState('')
  const issuanceStorage = `organization.key-request.${userId}.${org}`
  const [chargeCursor, setChargeCursor] = useState('')
  const [walletCursor, setWalletCursor] = useState('')
  useEffect(() => {
    const unsub = useAuthStore.subscribe(({ auth }, prev) => {
      if (
        auth.user?.id === userId &&
        auth.user.role === prev.auth.user?.role &&
        auth.session &&
        (auth.session.sid === prev.auth.session?.sid ||
          auth.session.sid === expected.current)
      ) {
        return
      }
      setRequest('')
      setStatus('')
      running.current?.abort()
      setSecret('')
      setView(undefined)
      setFields({})
      setAnswer('')
      setError('')
      setBusy(false)
    })
    return () => {
      unsub()
      running.current?.abort()
    }
  }, [userId])
  const base = (platform: boolean) =>
    `/api/${platform ? 'platform/' : ''}organizations/${organizationId.parse(
      org
    )}`
  const platform = view?.role === 'root'
  const value = (k: string) => fields[k] ?? ''
  const field = (k: string, label: string, amount = false) => {
    const update = (v: string) => setFields((prev) => ({ ...prev, [k]: v }))
    return (
      <label className='grid min-w-0 gap-1 text-sm'>
        {label}
        {amount ? (
          <UsdQuotaInput
            value={value(k) === '' ? Number.NaN : Number(value(k))}
            onChange={(n) => update(String(n))}
          />
        ) : (
          <Input value={value(k)} onChange={(e) => update(e.target.value)} />
        )}
      </label>
    )
  }
  async function run(
    action: string,
    params: Record<string, string> = {},
    usePlatform = platform
  ) {
    if (running.current) return
    if (action === 'wallet_credit') {
      credit.current ||= crypto.randomUUID()
      params = { ...params, request_id: credit.current }
    }
    const ctrl = new AbortController()
    running.current = ctrl
    const signal = ctrl.signal
    let identity = { userId, sid }
    const options = () => organizationRequestOptions(identity, signal)
    setSecret('')
    setBusy(true)
    setError('')
    try {
      const url = base(usePlatform)
      setStatus('')
      if (action === 'request_status') {
        const requestId = z.uuid().parse(request)
        const response = await api.post(
          `${url}/request-status`,
          {
            request_id: requestId,
            source,
            ...(platform
              ? { actor_id: organizationId.parse(value('status_actor')) }
              : {}),
            ...(source === 'key'
              ? { key_id: organizationId.parse(value('status_key')) }
              : {}),
          },
          options()
        )
        signal.throwIfAborted()
        const result = z
          .object({
            request_id: z.literal(requestId),
            organization_id: z.literal(org),
            charge_id: organizationId,
            state: z.string(),
            reserved: z.string(),
            actual: z.string(),
          })
          .parse(requireServerSuccess(response.data).data)
        setStatus(
          `#${result.charge_id} · ${chargeLabel(t, result.state)} · ${t('Reserved')} ${money(result.reserved)} · ${t('Actual')} ${result.state === 'dispatched' || result.state === 'reserved' ? t('Unknown') : money(result.actual)}`
        )
        return
      }
      let query: Record<string, string> = {}
      if (action === 'load') query = params
      if (action === 'older' || action === 'wallet_older') query = filter
      if (action === 'key_status') {
        query = { key_request_id: z.uuid().parse(issuance) }
      }
      if (params.charge_id) query = { charge_id: params.charge_id }
      if (params.charge_id) setLookup(params.charge_id)
      if (action === 'load') {
        setSource('dashboard')
        setRequest('')
        if (!usePlatform) {
          try {
            const last = sessionStorage.getItem(requestStorage)
            if (last && z.uuid().safeParse(last).success) setRequest(last)
          } catch {
            /* Storage may be disabled. Manual lookup remains available. */
          }
        }
        setSecret('')
        setView(undefined)
        setAnswer('')
        setFields({})
      } else if (
        view &&
        !['older', 'wallet_older', 'key_status'].includes(action)
      ) {
        if (action === 'chat' || action === 'stream') {
          setAnswer('')
          const stream = action === 'stream'
          const requestId = crypto.randomUUID()
          setSource('dashboard')
          setRequest(requestId)
          try {
            sessionStorage.setItem(requestStorage, requestId)
          } catch {
            /* Keep the UUID in view. */
          }
          const res = await api.post(
            `${url}/chat/completions`,
            {
              request_id: requestId,
              policy_id: view.policy.id,
              budget_id: view.budget.id,
              model: view.policy.model,
              max_tokens: 512,
              messages: [{ role: 'user', content: value('prompt') }],
              stream,
            },
            {
              ...options(),
              ...(stream
                ? { adapter: 'fetch', responseType: 'stream' as const }
                : {}),
            }
          )
          signal.throwIfAborted()
          if (stream) {
            const reader = (res.data as ReadableStream<BufferSource>)
              .pipeThrough(new TextDecoderStream())
              .getReader()
            let buf = '',
              done = false
            while (true) {
              const chunk = await reader.read()
              signal.throwIfAborted()
              if (chunk.done) break
              buf += chunk.value
              const frames = buf.split('\n\n')
              buf = frames.pop() ?? ''
              for (const frame of frames) {
                const item = z
                  .object({
                    delta: z.string().optional(),
                    charge_id: organizationId.optional(),
                  })
                  .parse(JSON.parse(frame.slice(6)))
                if (item.delta) setAnswer((prev) => prev + item.delta)
                if (item.charge_id) done = true
              }
            }
            if (!done) throw new Error()
          } else {
            setAnswer(
              z.string().parse(requireServerSuccess(res.data).data.text)
            )
          }
        } else {
          const command = {
            organization_id: org,
            revision: view.revision,
            ...params,
          }
          const res = await api.post(
            `${url}/authorization-context`,
            { action, command },
            options()
          )
          signal.throwIfAborted()
          const op = governanceOperation.parse(
            requireServerSuccess(res.data).data.operation
          )
          const fieldsExpected = Object.entries(command)
          if (
            op.scope !==
              `${usePlatform ? 'platform.' : ''}organization.${action}` ||
            Object.keys(op.context.command).length !== fieldsExpected.length ||
            fieldsExpected.some(
              ([k, v]) => Reflect.get(op.context.command, k) !== v
            )
          ) {
            throw new Error()
          }
          if (params.charge_id) {
            const selected = view.charges?.find(
              (row) => row.id === params.charge_id
            )
            if (
              !selected?.dispatch ||
              !('charge' in op.context.snapshot) ||
              JSON.stringify(selected.dispatch) !==
                JSON.stringify(op.context.snapshot.charge)
            ) {
              throw new Error()
            }
          }
          const proof = await verify.requestVerification({
            ...op,
            description: [
              action,
              `#${org}`,
              ...Object.entries(params)
                .filter(([k]) => k !== 'request_id')
                .map(
                  ([k, v]) =>
                    `${k} ${
                      [
                        'actual',
                        'amount',
                        'input_rate',
                        'output_rate',
                        'monthly',
                        'daily',
                        'single',
                      ].includes(k)
                        ? money(v)
                        : v
                    }`
                ),
              ...('wallet_amount' in op.context.snapshot
                ? [money(op.context.snapshot.wallet_amount)]
                : []),
            ].join(' · '),
          })
          signal.throwIfAborted()
          if (!proof) return
          expected.current = proof.auth_bundle.session.sid
          try {
            applyOrganizationAuthReplacement(
              proof.auth_bundle,
              identity,
              signal
            )
            identity = { userId, sid: proof.auth_bundle.session.sid }
          } finally {
            expected.current = ''
          }
          let path = `/billing/${action}`
          if (action === 'wallet_settle') path = '/wallet/settlements'
          if (action === 'wallet_credit') path = '/wallet/credits'
          if (action === 'wallet_reverse') {
            path = `/wallet/credits/${organizationId.parse(params.credit_id)}/reverse`
          }
          const data: Record<string, string> = {
            revision: view.revision,
            ...params,
          }
          delete data.credit_id
          if (params.charge_id) setView(undefined)
          if (action === 'key_create') {
            sessionStorage.setItem(issuanceStorage, params.request_id)
            setIssuance(params.request_id)
            setPendingKey(params.request_id)
            setRetryKey('')
          }
          const write = await api.post(url + path, data, {
            ...options(),
            headers: { 'X-Security-Proof': proof.proof_token },
          })
          signal.throwIfAborted()
          const receipt = requireServerSuccess(write.data).data
          if (
            receipt.organization_id !== org ||
            (params.request_id && action.startsWith('wallet_')
              ? receipt.request_id !== params.request_id
              : receipt.action !== action)
          ) {
            throw new Error()
          }
          if (action === 'key_create') {
            if (
              typeof receipt.secret !== 'string' ||
              !/^orgk_[a-f0-9]{64}$/.test(receipt.secret)
            ) {
              throw new Error()
            }
            setSecret(receipt.secret)
            sessionStorage.removeItem(issuanceStorage)
            setPendingKey('')
          }
          if (action === 'wallet_credit') credit.current = ''
          setFields({})
        }
      }
      let nextCharge = action === 'older' ? view?.next_after_id : ''
      if (action === 'wallet_older') nextCharge = chargeCursor
      let nextWallet =
        action === 'wallet_older' ? view?.wallet_next_after_id : ''
      if (action === 'older') nextWallet = walletCursor
      const res = await api.get(`${url}/billing`, {
        ...options(),
        params: {
          ...query,
          ...(nextCharge && { after_id: nextCharge }),
          ...(nextWallet && { wallet_after_id: nextWallet }),
        },
      })
      signal.throwIfAborted()
      const next = viewSchema.parse(requireServerSuccess(res.data).data)
      setChargeCursor(nextCharge ?? '')
      setWalletCursor(nextWallet ?? '')
      setFilter(action === 'key_status' ? {} : query)
      if (next.role === 'owner' && !chatOnly) {
        let pending = sessionStorage.getItem(issuanceStorage) ?? ''
        if (
          action === 'key_status' &&
          pending === issuance &&
          next.key_receipt?.state === 'revoked'
        ) {
          sessionStorage.removeItem(issuanceStorage)
          pending = ''
        }
        setPendingKey(pending)
        if (action === 'load') setIssuance(pending)
        setRetryKey('')
        if (action === 'key_status' && !next.key_receipt) {
          if (pending === issuance) setRetryKey(issuance)
          setError(t('No issuance found. Retry only with the same request ID.'))
        }
      }
      setView(next)
      if (usePlatform) {
        setFields((prev) => ({
          ...prev,
          ...Object.fromEntries(
            Object.entries(next.policy).map(([k, v]) => [`p_${k}`, v])
          ),
        }))
      }
    } catch {
      if (!signal.aborted) {
        setError(
          action === 'request_status'
            ? t('Status unavailable. Do not resend.')
            : t('Check the organization ledger before retrying.')
        )
      }
    } finally {
      if (running.current === ctrl) {
        running.current = null
        setBusy(false)
      }
    }
  }
  const budget = (p: string) => (
    <div className='grid gap-2 sm:grid-cols-3'>
      {field(`${p}monthly`, t('Monthly budget (USD)'), true)}
      {field(`${p}daily`, t('Daily limit (USD)'), true)}
      {field(`${p}single`, t('Per request (USD)'), true)}
    </div>
  )
  const caps = (p: string) => ({
    monthly: value(`${p}monthly`),
    daily: value(`${p}daily`) || '0',
    single: value(`${p}single`) || '0',
  })
  const button = (
    label: string,
    action: string,
    params: () => Record<string, string> = () => ({})
  ) => (
    <Button
      type='button'
      variant='outline'
      onClick={() => void run(action, params())}
    >
      {label}
    </Button>
  )
  return (
    <TitledCard
      title={t('Organization billing')}
      description={t(
        'Organization funds only. Monthly zero disables spending. Budgets reset at 00:00 UTC.'
      )}
    >
      <fieldset disabled={busy} className='grid min-w-0 gap-4'>
        <div className='flex flex-wrap gap-2'>
          <Input
            className='w-40'
            placeholder={t('Organization ID')}
            value={org}
            onChange={(e) => {
              setOrg(e.target.value)
              credit.current = ''
              setIssuance('')
              setPendingKey('')
              setLookup('')
              setSecret('')
              setView(undefined)
              setAnswer('')
              setFields({})
              setError('')
            }}
          />
          <Button type='button' onClick={() => void run('load', {}, false)}>
            {t('View')}
          </Button>
          {root && (
            <Button
              type='button'
              variant='outline'
              onClick={() => void run('load', {}, true)}
            >
              {t('Platform')}
            </Button>
          )}
        </div>
        {root && (
          <div className='flex flex-wrap gap-2'>
            <Button
              type='button'
              variant='outline'
              onClick={() => void run('load', { pending: '1' }, true)}
            >
              {t('Pending charges')}
            </Button>
            <Input
              className='w-40'
              placeholder={t('Charge ID')}
              aria-label={t('Charge ID')}
              value={lookup}
              onChange={(e) => setLookup(e.target.value)}
            />
            <Button
              type='button'
              variant='outline'
              disabled={!organizationId.safeParse(lookup).success}
              onClick={() => void run('load', { charge_id: lookup }, true)}
            >
              {t('Search')}
            </Button>
          </div>
        )}
        {root && platform && !view?.charges?.length && <p>{t('No results')}</p>}
        {error && <p role='alert'>{error}</p>}
        {view && (
          <>
            <details open={Boolean(request)} className='grid gap-2 text-sm'>
              <summary className='cursor-pointer'>
                {t('Check request status')}
              </summary>
              <div
                className='mt-2 flex flex-wrap items-end gap-2'
                onChange={() => setStatus('')}
              >
                <label className='grid min-w-0 flex-1 gap-1'>
                  {t('Request ID')}
                  <Input
                    className='min-w-48'
                    value={request}
                    onChange={(e) => setRequest(e.target.value.trim())}
                  />
                </label>
                {request && <CopyButton value={request} />}
                {(
                  [
                    ['dashboard', t('Dashboard')],
                    ['oauth', t('OAuth')],
                    ['key', t('API Key')],
                  ] as const
                ).map(([id, label]) => (
                  <Button
                    key={id}
                    type='button'
                    size='sm'
                    variant={source === id ? 'default' : 'outline'}
                    aria-pressed={source === id}
                    onClick={() => {
                      setSource(id)
                      setStatus('')
                    }}
                  >
                    {label}
                  </Button>
                ))}
                {platform && field('status_actor', t('User ID'))}
                {source === 'key' && field('status_key', t('Key ID'))}
                {button(t('Check request status'), 'request_status')}
              </div>
              {status && (
                <output className='mt-2 block break-all'>{status}</output>
              )}
            </details>
            <MemberBudget view={view} />
            {view.subscription && (
              <div className='grid gap-1 text-sm break-words'>
                <strong>
                  {t('Shared subscription')} #{view.subscription.id} ·{' '}
                  {view.subscription_active ? t('Active') : t('Expired')}
                </strong>
                <p>
                  {t('Expires at')} {formatTimestamp(view.subscription.ends_at)}{' '}
                  ·{' '}
                  {view.subscription.wallet_overflow
                    ? t(
                        'Use the organization wallet for shortfalls or after expiry'
                      )
                    : t('Subscription only')}
                </p>
                <p>
                  {t('Available')}{' '}
                  {money(
                    view.subscription_active
                      ? String(
                          Number(view.subscription.total) -
                            Number(view.subscription.used) -
                            Number(view.subscription.held)
                        )
                      : '0'
                  )}{' '}
                  · {t('Used')} {money(view.subscription.used)} ·{' '}
                  {t('Reserved')} {money(view.subscription.held)}
                </p>
              </div>
            )}
            {view.balance !== undefined && (
              <p>
                {t('Balance')} {money(view.balance)} · {t('Reserved')}{' '}
                {money(view.held ?? '0')}
              </p>
            )}
            <p className='text-sm break-all'>
              {view.policy.model} · {t('Monthly budget (USD)')}{' '}
              {money(view.policy.monthly)} / {t('Member')}{' '}
              {money(view.budget.monthly)}
            </p>
            {platform && (
              <>
                {budget('p_')}
                <div className='grid gap-2 sm:grid-cols-2'>
                  {field('p_model', t('Model'))}
                  {field('p_channel_id', t('Channel ID'))}
                  {field('p_input_rate', t('Input USD / 1M tokens'), true)}
                  {field('p_output_rate', t('Output USD / 1M tokens'), true)}
                </div>
                {button(t('Save billing policy'), 'billing_policy', () =>
                  value('p_monthly') === '0'
                    ? {
                        monthly: '0',
                        single: '0',
                        daily: '0',
                        model: '',
                        channel_id: '0',
                        input_rate: '0',
                        output_rate: '0',
                      }
                    : {
                        ...caps('p_'),
                        model: value('p_model'),
                        channel_id: value('p_channel_id'),
                        input_rate: value('p_input_rate'),
                        output_rate: value('p_output_rate'),
                      }
                )}
                {!view.subscription_active && view.policy.monthly !== '0' && (
                  <div className='grid gap-3 border-y py-3'>
                    <div className='grid gap-2 sm:grid-cols-2'>
                      {field('allowance', t('Shared allowance (USD)'), true)}
                      {field('days', t('Duration in days (1–366)'))}
                    </div>
                    <label className='flex items-center gap-2 text-sm'>
                      <Switch
                        checked={value('overflow') === 'wallet'}
                        onCheckedChange={(checked) =>
                          setFields((prev) => ({
                            ...prev,
                            overflow: checked ? 'wallet' : 'only',
                          }))
                        }
                      />
                      {t(
                        'Use the organization wallet for shortfalls or after expiry'
                      )}
                    </label>
                    {button(
                      t('Activate shared subscription'),
                      'subscription',
                      () => ({
                        amount: value('allowance'),
                        days: value('days'),
                        decision: value('overflow') || 'only',
                        request_id: crypto.randomUUID(),
                      })
                    )}
                  </div>
                )}
                {field('amount', t('Amount (USD)'), true)}
                {field('reference', t('Reference'))}
                {field('reason', t('Reason'))}
                {button(t('Credit wallet'), 'wallet_credit', () => ({
                  amount: value('amount'),
                  reason: value('reason'),
                  reference: value('reference'),
                }))}
                {view.can_settle &&
                  view.balance &&
                  button(
                    t('Settle remaining organization balance'),
                    'wallet_settle',
                    () => ({
                      amount: view.balance ?? '',
                      reason: value('reason'),
                      reference: value('reference'),
                      request_id: crypto.randomUUID(),
                    })
                  )}
              </>
            )}
            {!chatOnly && view.role !== 'member' && (
              <>
                {view.entries?.map((row) => (
                  <div
                    key={row.id}
                    className='flex flex-wrap items-center justify-between gap-2'
                  >
                    #{row.id} {row.kind} {money(row.amount)}
                    {platform &&
                      row.kind === 'credit' &&
                      button(t('Reverse credit'), 'wallet_reverse', () => ({
                        credit_id: row.id,
                        request_id: crypto.randomUUID(),
                        reason: value('reason'),
                      }))}
                  </div>
                ))}
                {view.wallet_next_after_id &&
                  button(t('Older wallet entries'), 'wallet_older')}
              </>
            )}
            {!chatOnly && view.role === 'owner' && (
              <>
                {field('target', t('User ID'))}
                {budget('')}
                {button(t('Save member budget'), 'member_budget', () => ({
                  ...caps(''),
                  target_user_id: value('target'),
                }))}
                <section className='grid min-w-0 gap-3 border-y py-3'>
                  <h3 className='font-medium'>{t('Organization API keys')}</h3>
                  <code className='text-xs break-all'>
                    POST /api/org-key/v1/chat/completions
                    <br />
                    Authorization: Bearer orgk_…
                    <br />
                    Idempotency-Key: UUID
                  </code>
                  <label>
                    {t('Key issuance request ID')}
                    <Input
                      value={issuance}
                      onChange={(e) => {
                        setRetryKey('')
                        setIssuance(e.target.value)
                        setView({ ...view, key_receipt: undefined })
                      }}
                    />
                  </label>
                  {button(t('Check issuance'), 'key_status')}
                  {pendingKey && (
                    <p className='break-all'>
                      {t('Pending issuance request')} · {pendingKey}
                    </p>
                  )}
                  {view.key_receipt && (
                    <p role='status'>
                      {view.key_receipt.state === 'revoked'
                        ? t('Key revoked')
                        : t(
                            'Revoke key #{{id}} before replacing it. The secret cannot be recovered.',
                            { id: view.key_receipt.id }
                          )}
                    </p>
                  )}
                  {secret && (
                    <div className='bg-muted grid min-w-0 gap-2 rounded-lg p-3 text-sm'>
                      <p>{t('Copy this key now. It cannot be shown again.')}</p>
                      <div className='flex items-center justify-between gap-2'>
                        <MaskedValueDisplay
                          label={t('API Key')}
                          fullValue={secret}
                          maskedValue='orgk_••••••••'
                          copyTooltip={t('Copy')}
                          copyAriaLabel={t('Copy')}
                        />
                        <Button
                          type='button'
                          variant='outline'
                          onClick={() => setSecret('')}
                        >
                          {t('Close')}
                        </Button>
                      </div>
                    </div>
                  )}
                  {view.policy.monthly !== '0' && view.policy.model && (
                    <>
                      <p className='text-muted-foreground text-sm break-all'>
                        {t(
                          'Chat only. Set a member budget before issuing a key.'
                        )}{' '}
                        · {view.policy.model}
                      </p>
                      <div className='grid gap-2 sm:grid-cols-3'>
                        {field('key_user', t('Member ID'))}
                        {field(
                          'key_limit',
                          t('Lifetime key limit (USD)'),
                          true
                        )}
                        {field('key_days', t('Duration in days (1–366)'))}
                      </div>
                      <label className='flex items-center gap-2 text-sm'>
                        <Switch
                          checked={value('key_scope') === 'chat_stream'}
                          onCheckedChange={(checked) =>
                            setFields((prev) => ({
                              ...prev,
                              key_scope: checked ? 'chat_stream' : 'chat',
                            }))
                          }
                        />
                        {t('Allow streaming')}
                      </label>
                      {(!pendingKey || retryKey === pendingKey) &&
                        button(t('Create API Key'), 'key_create', () => ({
                          target_user_id: value('key_user'),
                          model: view.policy.model,
                          amount: value('key_limit'),
                          days: value('key_days'),
                          decision: value('key_scope') || 'chat',
                          request_id: pendingKey || crypto.randomUUID(),
                        }))}
                    </>
                  )}
                  {view.keys?.map((k) => (
                    <div
                      key={k.id}
                      className='grid gap-2 border-t pt-2 text-sm'
                    >
                      <p className='break-all'>
                        #{k.id} · {t('User ID')} {k.user_id} · {k.model} ·{' '}
                        {k.scope === 'chat_stream'
                          ? t('Allow streaming')
                          : t('Chat')}{' '}
                        ·{' '}
                        {
                          {
                            active: t('Active'),
                            disabled: t('Disabled'),
                            expired: t('Expired'),
                            invalid: t('Authorization invalid'),
                          }[k.state]
                        }
                      </p>
                      <p>
                        {t('Remaining')} {money(k.remaining)} / {money(k.quota)}{' '}
                        · {t('Expires at')} {formatTimestamp(k.expires_at)}
                      </p>
                      <div className='flex flex-wrap gap-2'>
                        {k.state === 'active' &&
                          button(t('Disable'), 'key_disable', () => ({
                            key_id: k.id,
                          }))}
                        {k.state === 'disabled' &&
                          button(t('Enable'), 'key_enable', () => ({
                            key_id: k.id,
                          }))}
                        {button(t('Revoke'), 'key_revoke', () => ({
                          key_id: k.id,
                        }))}
                      </div>
                    </div>
                  ))}
                </section>
              </>
            )}
            {!platform &&
              view.policy.monthly !== '0' &&
              view.budget.monthly !== '0' && (
                <>
                  <strong>
                    {t('Organization billing')} · #{org} · {view.policy.model}
                  </strong>
                  {field('prompt', t('Message'))}
                  <div className='flex flex-wrap gap-2'>
                    {button(t('Send'), 'chat')}
                    {button(t('Stream'), 'stream')}
                  </div>
                  <p className='break-all whitespace-pre-wrap'>{answer}</p>
                </>
              )}
            <div className='grid max-h-80 gap-2 overflow-auto'>
              {view.charges?.map((row) => (
                <div
                  className='flex flex-wrap items-center gap-2 border-t py-2 text-sm'
                  key={row.id}
                >
                  <ChargeDetails row={row} />
                  {root && platform && (
                    <ChargeReview org={org} row={row} run={run} />
                  )}
                </div>
              ))}
            </div>
          </>
        )}
        {view?.next_after_id && button(t('Next'), 'older')}
      </fieldset>
      <SecureVerificationDialog {...verify.dialogProps} />
    </TitledCard>
  )
}
