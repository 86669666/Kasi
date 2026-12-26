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
import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { z } from 'zod'

import { EmptyState } from '@/components/empty-state'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { organizationId as id } from '@/features/auth/secure-verification/api'
import { formatTimestamp } from '@/lib/format'

import {
  projectOrganizationRequestFailure,
  readOrganizationData,
  type OrganizationDetail,
  type OrganizationMember,
} from './api'
import { readSlot } from './governance'
import { ManagementButton } from './management'

type Session = { actorId: number; sid: string }
function useGovernanceRead<T>(
  { actorId, sid }: Session,
  key: string[],
  read: (signal: AbortSignal) => Promise<T>
) {
  return useQuery({
    queryKey: ['organizations', actorId, sid, 'governance', ...key],
    queryFn: async ({ signal }) => {
      try {
        return await read(signal)
      } catch (error) {
        throw projectOrganizationRequestFailure(error, signal)
      }
    },
    gcTime: 0,
    retry: false,
    meta: { errorToast: false },
  })
}

export function Recovery(session: Session) {
  const { t } = useTranslation()
  const [value, setValue] = useState('')
  const [selected, setSelected] = useState('')
  const [open, setOpen] = useState(false)
  return (
    <div className='mt-2 space-y-2'>
      <Button
        variant='outline'
        size='sm'
        aria-expanded={open}
        onClick={() => setOpen(!open)}
      >
        {t('Find disabled organization')}
      </Button>
      {open && (
        <>
          <div className='flex gap-2'>
            <Input
              aria-label={t('Organization ID')}
              placeholder={t('Organization ID')}
              inputMode='numeric'
              value={value}
              onChange={(e) => {
                setSelected('')
                setValue(e.target.value.trim())
              }}
            />
            <Button
              variant='secondary'
              disabled={!id.safeParse(value).success}
              onClick={() => setSelected(value)}
            >
              {t('Search')}
            </Button>
          </div>
          {selected && <RecoveryResult {...session} orgId={selected} />}
        </>
      )}
    </div>
  )
}
function RecoveryResult(props: Session & { orgId: string }) {
  const { t } = useTranslation()
  const { actorId, sid, orgId } = props
  const query = useGovernanceRead(props, ['state', orgId], async (signal) =>
    z
      .object({
        organization_id: z.literal(orgId),
        revision: id,
        name: z.string().min(1),
        my_role: z.enum(['owner', 'admin', 'member']),
        dissolved: z.boolean(),
        platform_disabled: z.boolean(),
        self_disabled: z.boolean(),
      })
      .parse(
        await readOrganizationData(
          actorId,
          sid,
          `/api/organizations/${orgId}/self-state`,
          signal
        )
      )
  )
  if (query.isFetching || query.isPending) return <LoadingState />
  if (query.isError) {
    return (
      <ErrorState
        title={t(query.error.message)}
        onRetry={() => void query.refetch()}
      />
    )
  }
  const state = query.data
  let status = ''
  if (state.dissolved) status = t('Dissolved')
  else if (state.platform_disabled) status = t('Disabled by platform')
  else if (!state.self_disabled) status = t('Active')
  else if (state.my_role !== 'owner') {
    status = t('Only the owner can restore this organization.')
  }
  return (
    <div className='flex flex-wrap items-center gap-2 break-all'>
      {state.name} #{orgId}
      {status || (
        <ManagementButton
          intent={{
            action: 'self_disable',
            disabled: false,
            detail: {
              org_id: orgId,
              name: state.name,
              revision: state.revision,
            },
          }}
        />
      )}
    </div>
  )
}

type PanelProps = Session & {
  detail: OrganizationDetail
  members: OrganizationMember[]
}
export function GovernancePanel(props: PanelProps) {
  const { t } = useTranslation()
  const { detail } = props
  const [panel, setPanel] = useState<'events' | 'transfer' | null>(null)
  const owner = detail.my_role === 'owner'
  return (
    <div className='space-y-3 border-y py-3'>
      <div className='flex flex-wrap gap-2'>
        <ManagementButton intent={{ action: 'rename', detail }} />
        <Button
          size='sm'
          variant='outline'
          aria-expanded={panel === 'events'}
          onClick={() => setPanel(panel === 'events' ? null : 'events')}
        >
          {t('Audit Logs')}
        </Button>
        {owner && (
          <>
            <Button
              size='sm'
              variant='outline'
              aria-expanded={panel === 'transfer'}
              onClick={() => setPanel(panel === 'transfer' ? null : 'transfer')}
            >
              {t('Transfer ownership')}
            </Button>
            <ManagementButton
              intent={{ action: 'self_disable', disabled: true, detail }}
            />
            <ManagementButton intent={{ action: 'dissolve', detail }} />
          </>
        )}
      </div>
      {owner && (
        <p className='text-muted-foreground text-sm'>
          {t(
            'Dissolution requires an empty wallet, no active subscription or holds, and seven days since the last unrefunded charge. Disable spending and contact the platform to settle any remaining balance.'
          )}
        </p>
      )}
      {panel === 'events' && <Events {...props} />}
      {owner && panel === 'transfer' && <Transfers {...props} />}
    </div>
  )
}
function Transfers(props: PanelProps) {
  const { t } = useTranslation()
  const { actorId, sid, detail, members } = props
  const query = useGovernanceRead(
    props,
    ['slot', detail.org_id, detail.revision],
    (signal) => readSlot(actorId, sid, detail, signal)
  )
  if (query.isFetching || query.isPending) return <LoadingState />
  if (query.isError) {
    return (
      <ErrorState
        title={t(query.error.message)}
        onRetry={() => void query.refetch()}
      />
    )
  }
  const slot = query.data
  const labels = {
    pending: t('Pending'),
    expired: t('Expired'),
    cancelled: t('Cancelled'),
    declined: t('Declined'),
    accepted: t('Accepted'),
  }
  const options = members.filter(
    (m) => m.role !== 'owner' && m.user_id !== String(actorId)
  )
  return (
    <div className='space-y-2 text-sm'>
      {slot && (
        <div className='flex flex-wrap items-center gap-2'>
          #{slot.target_user_id} · {labels[slot.status]}
          {slot.status === 'pending' && (
            <>
              {t('Expires at {{time}}', {
                time: formatTimestamp(slot.expires_at),
              })}
              <ManagementButton
                intent={{ action: 'transfer_cancel', detail, slot }}
              />
            </>
          )}
        </div>
      )}
      {options.length === 0 ? (
        <EmptyState title={t('No members to display')} />
      ) : (
        <ul className='divide-y'>
          {options.map((member) => (
            <li
              key={member.member_id}
              className='flex flex-wrap items-center justify-between gap-2 py-2 break-all'
            >
              {member.username} #{member.user_id}
              <ManagementButton
                intent={{ action: 'transfer_initiate', member, detail, slot }}
              />
            </li>
          ))}
        </ul>
      )}
    </div>
  )
}

const zeroOrId = z.union([z.literal('0'), id])
function Events(props: PanelProps) {
  const { t } = useTranslation()
  const {
    actorId,
    sid,
    detail: { org_id: orgId, revision },
  } = props
  const [pages, setPages] = useState(['0'])
  const cursor = pages.at(-1) ?? '0'
  const query = useGovernanceRead(
    props,
    ['events', orgId, revision, cursor],
    async (signal) => {
      const page = z
        .object({
          limit: z.literal(20),
          next_after_id: id.nullable(),
          items: z
            .array(
              z.object({
                org_id: z.literal(orgId),
                event_id: id,
                organization_revision: id,
                actor_user_id: zeroOrId,
                subject_user_id: zeroOrId,
                action: z.string().min(1),
                object_kind: z.string(),
                object_id: id,
                before_state: z.string(),
                after_state: z.string(),
                created_at: z.number().int().nonnegative(),
              })
            )
            .max(20),
        })
        .parse(
          await readOrganizationData(
            actorId,
            sid,
            `/api/organizations/${orgId}/events`,
            signal,
            { limit: 20, after_id: cursor }
          )
        )
      let previous = cursor
      for (const event of page.items) {
        if (BigInt(event.event_id) <= BigInt(previous)) throw new Error()
        previous = event.event_id
      }
      if (page.next_after_id !== (page.items.length === 20 ? previous : null)) {
        throw new Error()
      }
      return page
    }
  )
  if (query.isFetching || query.isPending) return <LoadingState />
  if (query.isError) {
    return (
      <ErrorState
        title={t(query.error.message)}
        onRetry={() => void query.refetch()}
      />
    )
  }
  const { items, next_after_id: next } = query.data
  return (
    <div className='space-y-2 text-sm'>
      {!items.length && <EmptyState title={t('No records')} />}
      <ol className='divide-y'>
        {items.map((event) => (
          <li key={event.event_id} className='py-2 break-all'>
            <div>
              #{event.event_id} · {formatTimestamp(event.created_at)} ·{' '}
              {t('Operator')} #{event.actor_user_id}
              {event.subject_user_id !== '0' && ` → #${event.subject_user_id}`}
            </div>
            <div className='text-muted-foreground'>
              {event.action} · {event.object_kind} #{event.object_id} · v
              {event.organization_revision}{' '}
              {event.before_state && `${event.before_state} → `}
              {event.after_state}
            </div>
          </li>
        ))}
      </ol>
      <div className='flex gap-2'>
        <Button
          size='sm'
          variant='outline'
          disabled={pages.length === 1}
          onClick={() => setPages(pages.slice(0, -1))}
        >
          {t('Previous page')}
        </Button>
        <Button
          size='sm'
          variant='outline'
          disabled={!next}
          onClick={() => next && setPages([...pages, next])}
        >
          {t('Next page')}
        </Button>
      </div>
    </div>
  )
}
