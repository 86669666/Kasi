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
import { useQueryClient } from '@tanstack/react-query'
import {
  createContext,
  useContext,
  useEffect,
  useRef,
  useState,
  type ReactNode,
} from 'react'
import { useForm, useWatch } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'
import { z } from 'zod'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  SecureVerificationDialog,
  useSecureVerification,
} from '@/features/auth/secure-verification'
import {
  organizationOperation,
  organizationId,
} from '@/features/auth/secure-verification/api'
import {
  api,
  organizationRequestOptions,
  applyOrganizationAuthReplacement,
} from '@/lib/api'
import { requireServerSuccess } from '@/lib/server-error-message'
import { useAuthStore } from '@/stores/auth-store'

import {
  projectOrganizationRequestFailure,
  type OrganizationDetail,
  type OrganizationInvitationSlot,
  type OrganizationMember,
} from './api'
import {
  confirmedTransfer,
  governanceRequest,
  previewGovernance,
  matchesGovernanceReceipt,
  type GovernanceIntent,
} from './governance'
import { pendingRequest } from './request-receipt'

type Intent =
  | GovernanceIntent
  | { action: 'create' }
  | { action: 'leave'; detail: OrganizationDetail; close: () => void }
  | { action: 'invite'; detail: OrganizationDetail }
  | {
      action: 'reissue'
      detail: OrganizationDetail
      slot: OrganizationInvitationSlot
    }
  | {
      action: 'change_role'
      detail: OrganizationDetail
      member: OrganizationMember
    }

const Management = createContext<((intent: Intent) => void) | null>(null)
const receipt = z.object({
  organization_id: organizationId,
  revision: organizationId,
  event_id: organizationId,
  action: z.string(),
  object_kind: z.string(),
  object_id: organizationId,
  generation: organizationId.nullable(),
  status: z.string().nullable(),
})

function useIntentTitle(intent: Intent | null) {
  const { t } = useTranslation()
  switch (intent?.action) {
    case 'rename':
      return t('Rename organization')
    case 'self_disable':
      return intent.disabled
        ? t('Disable organization')
        : t('Restore organization')
    case 'dissolve':
      return t('Dissolve organization')
    case 'transfer_initiate':
      return intent.slot?.status === 'pending' ||
        intent.slot?.status === 'expired'
        ? t('Replace transfer')
        : t('Transfer ownership')
    case 'transfer_cancel':
      return t('Cancel transfer')
    case 'transfer_accept':
      return t('Accept transfer')
    default:
      return ''
  }
}
export function ManagementButton({
  intent,
  disabled,
}: {
  intent: Intent
  disabled?: boolean
}) {
  const governanceTitle = useIntentTitle(intent)
  const { t } = useTranslation()
  const open = useContext(Management)
  if (!open) return null
  let title = governanceTitle || t('Create organization')
  if (intent.action === 'leave') title = t('Leave organization')
  if (intent.action === 'invite') title = t('Invite member')
  if (intent.action === 'reissue') title = t('Reissue invitation')
  if (intent.action === 'change_role') {
    title = intent.member.role === 'member' ? t('Promote') : t('Demote')
  }
  return (
    <Button
      variant='outline'
      size='sm'
      disabled={disabled}
      onClick={() => open(intent)}
    >
      {title}
    </Button>
  )
}

// Keep the confirmation alive across the one SID rotation caused by verification.
export function OrganizationManagement({
  actorId,
  sid,
  children,
}: {
  actorId: number
  sid: string
  children: ReactNode
}) {
  const { t } = useTranslation()
  const client = useQueryClient()
  const verification = useSecureVerification()
  const [intent, setIntent] = useState<Intent | null>(null)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const active = useRef<AbortController | null>(null)
  const expected = useRef<string | null>(null)
  const { register, control, reset, handleSubmit } = useForm({
    defaultValues: { value: '' },
  })
  const value = useWatch({ control, name: 'value' }).trim()
  useEffect(() => {
    const unsubscribe = useAuthStore.subscribe(({ auth }, prev) => {
      if (
        auth.user?.id === actorId &&
        auth.user?.role === prev.auth.user?.role &&
        auth.session &&
        (auth.session.sid === prev.auth.session?.sid ||
          auth.session.sid === expected.current)
      ) {
        return
      }
      active.current?.abort()
      active.current = null
      setIntent(null)
      setBusy(false)
      reset()
    })
    return () => {
      unsubscribe()
      active.current?.abort()
    }
  }, [actorId, reset])
  let title = t('Create organization')
  let description = t('Organization owner')
  let label = t('Organization name')
  let confirm = t('Create')
  let valid = value.length > 0 && [...value].length <= 64
  if (intent && intent.action !== 'create') {
    const { detail } = intent
    description = `${detail.name} #${detail.org_id} · ${t('Organization member')}`
    title = t('Invite member')
    confirm = t('Invite member')
    label = t('Username or #ID')
    valid = value.startsWith('#')
      ? organizationId.safeParse(value.slice(1)).success
      : value.length > 0 && [...value].length <= 20
    if (intent.action === 'leave') {
      title = confirm = t('Leave organization')
      description = `${detail.name} #${detail.org_id}`
      valid = true
    }
    if (intent.action === 'reissue') {
      title = confirm = t('Reissue invitation')
      description += ` · ${intent.slot.target_username} #${intent.slot.target_user_id}`
      valid = true
    }
    if (intent.action === 'change_role') {
      const { member } = intent
      title = confirm = member.role === 'member' ? t('Promote') : t('Demote')
      description = `${detail.name} #${detail.org_id} · ${
        member.username ?? ''
      } #${member.user_id} → ${
        member.role === 'member'
          ? t('Organization administrator')
          : t('Organization member')
      }`
      valid = true
    }
  }

  const governanceTitle = useIntentTitle(intent)
  const showReason = intent?.action === 'self_disable' && intent.disabled
  if (intent && intent.action !== 'create' && governanceTitle) {
    title = confirm = governanceTitle
    const { detail } = intent
    description = `${title} · ${detail.name} #${detail.org_id}`
    valid = true
    if (intent.action === 'rename') {
      label = t('Organization name')
      valid =
        value !== detail.name &&
        value.length > 0 &&
        [...value].length <= 64 &&
        !/\p{Cc}/u.test(value)
      description += ` → ${value}`
    } else if (showReason) {
      label = t('Reason')
      valid =
        value.length > 0 && [...value].length <= 128 && !/\p{Cc}/u.test(value)
      description += ` · ${t(
        'Save the ID for recovery. Pending invitations and transfers will be cancelled.'
      )} ${value}`
    } else if (intent.action === 'dissolve') {
      label = t('Type the organization ID to confirm')
      valid = value === detail.org_id
      description += ` · ${t(
        'This is permanent. The wallet balance and reserved quota must both be zero.'
      )}`
    } else if (intent.action === 'transfer_initiate') {
      if (intent.slot?.status === 'pending') {
        description += ` · ${t('Pending')} #${intent.slot.target_user_id}`
      }
      if (intent.slot?.status === 'expired') {
        description += ` · ${t('Expired')} #${intent.slot.target_user_id}`
      }
      description += ` → ${intent.member.username ?? ''} #${intent.member.user_id}`
    } else if (intent.action === 'transfer_accept') {
      description += ` · #${intent.slot.from_user_id} → #${actorId} · ${t(
        'You become the owner. The previous owner becomes an administrator.'
      )}`
    } else if (intent.action === 'transfer_cancel') {
      description += ` · #${intent.slot.target_user_id}`
    }
  }
  async function submit() {
    if (!intent || active.current || !valid) return
    const controller = new AbortController()
    const { signal } = controller
    active.current = controller
    setBusy(true)
    setError('')
    let identity = { userId: actorId, sid }
    let refresh = false
    try {
      const options = organizationRequestOptions(identity, signal)
      if (intent.action === 'create') {
        const request = await pendingRequest(
          { actorId, sid },
          'create',
          '',
          value,
          signal
        )
        signal.throwIfAborted()
        refresh = true
        const response = await api.post(
          '/api/organizations',
          { name: value },
          { ...options, headers: { 'Idempotency-Key': request.id } }
        )
        signal.throwIfAborted()
        const result = receipt.parse(requireServerSuccess(response.data).data)
        if (
          result.action !== 'create' ||
          result.object_kind !== 'organization' ||
          result.object_id !== result.organization_id
        ) {
          throw new Error()
        }
        request.clear()
        toast.success(`${t('Organization created')} #${result.organization_id}`)
      } else {
        const { detail } = intent
        const root = `/api/organizations/${detail.org_id}`
        if (intent.action === 'leave') {
          refresh = true
          const response = await api.post(
            `${root}/leave`,
            { revision: detail.revision },
            options
          )
          signal.throwIfAborted()
          const result = receipt.parse(requireServerSuccess(response.data).data)
          if (
            result.action !== 'leave' ||
            result.object_kind !== 'member' ||
            result.organization_id !== detail.org_id ||
            BigInt(result.revision) <= BigInt(detail.revision)
          ) {
            throw new Error()
          }
          intent.close()
        } else if (
          intent.action !== 'change_role' &&
          intent.action !== 'invite' &&
          intent.action !== 'reissue'
        ) {
          const { path, body } = governanceRequest(intent, value)
          let headers
          if (
            intent.action !== 'rename' &&
            intent.action !== 'transfer_cancel'
          ) {
            const operation = await previewGovernance(
              intent,
              body,
              identity,
              signal
            )
            signal.throwIfAborted()
            const proof = await verification.requestVerification({
              ...operation,
              description,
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
            } finally {
              expected.current = null
            }
            identity = { userId: actorId, sid: proof.auth_bundle.session.sid }
            headers = { 'X-Security-Proof': proof.proof_token }
          }
          signal.throwIfAborted()
          refresh = true
          const response = await api.request({
            ...organizationRequestOptions(identity, signal),
            url: root + path,
            method: intent.action === 'rename' ? 'PATCH' : 'POST',
            data: body,
            headers,
          })
          signal.throwIfAborted()
          if (
            !matchesGovernanceReceipt(
              intent,
              receipt.parse(requireServerSuccess(response.data).data)
            )
          ) {
            throw new Error()
          }
          toast.success(`${t('Organization updated')} #${detail.org_id}`)
        } else if (intent.action === 'change_role') {
          const { member } = intent
          const command = {
            organization_id: detail.org_id,
            revision: detail.revision,
            target_user_id: member.user_id,
            role: member.role === 'member' ? 'admin' : 'member',
          }
          const preview = await api.post(
            `${root}/authorization-context`,
            { action: intent.action, command },
            options
          )
          signal.throwIfAborted()
          const { operation } = z
            .object({
              operation: organizationOperation,
              display: z.object({ organization_name: z.literal(detail.name) }),
            })
            .parse(requireServerSuccess(preview.data).data)
          if (operation.scope !== 'organization.change_role') throw new Error()
          const actual = operation.context.command
          if (
            actual.target_user_id !== member.user_id ||
            actual.role !== command.role ||
            actual.revision !== detail.revision ||
            actual.organization_id !== detail.org_id
          ) {
            throw new Error()
          }
          const proof = await verification.requestVerification({
            ...operation,
            description,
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
          } finally {
            expected.current = null
          }
          identity = { userId: actorId, sid: proof.auth_bundle.session.sid }
          refresh = true
          const response = await api.patch(
            `${root}/members/${member.user_id}/role`,
            { revision: detail.revision, role: command.role },
            {
              ...organizationRequestOptions(identity, signal),
              headers: { 'X-Security-Proof': proof.proof_token },
            }
          )
          signal.throwIfAborted()
          const result = receipt.parse(requireServerSuccess(response.data).data)
          if (
            result.action !== intent.action ||
            result.organization_id !== detail.org_id ||
            result.object_kind !== 'member' ||
            result.object_id !== member.member_id ||
            BigInt(result.revision) <= BigInt(detail.revision)
          ) {
            throw new Error()
          }
          toast.success(t('Member role updated'))
        } else {
          const slot = intent.action === 'reissue' ? intent.slot : null
          let target:
            | { username: string }
            | { target_user_id: string; generation?: string } = {
            username: value,
          }
          if (slot) {
            target = {
              target_user_id: slot.target_user_id,
              generation: slot.generation,
            }
          } else if (value.startsWith('#')) {
            target = { target_user_id: value.slice(1) }
          }
          refresh = true
          const response = await api.post(
            `${root}/invitations${slot ? `/${slot.object_id}/reissue` : ''}`,
            { revision: detail.revision, role: 'member', ...target },
            options
          )
          signal.throwIfAborted()
          const result = receipt.parse(requireServerSuccess(response.data).data)
          if (
            result.action !== intent.action ||
            result.organization_id !== detail.org_id ||
            result.object_kind !== 'invitation' ||
            result.status !== 'pending' ||
            (slot && result.object_id !== slot.object_id) ||
            result.generation !== String(BigInt(slot?.generation ?? 0) + 1n) ||
            BigInt(result.revision) <= BigInt(detail.revision)
          ) {
            throw new Error()
          }
          toast.success(t('Invitation sent'))
        }
      }
      setIntent(null)
      reset()
    } catch (e) {
      if (signal.aborted) return
      const failure = projectOrganizationRequestFailure(e, signal)
      if (intent.action === 'create') setError(failure.message)
      else {
        const uncertain =
          refresh &&
          governanceTitle &&
          (!failure.status ||
            failure.status >= 500 ||
            failure.status < 400 ||
            failure.status === 408)
        refresh = true
        if (uncertain && 'slot' in intent && intent.action !== 'reissue') {
          const confirmed = await confirmedTransfer(
            intent,
            identity,
            signal
          ).catch(() => false)
          if (signal.aborted) return
          if (confirmed) {
            setIntent(null)
            reset()
            toast.success(
              `${t('Organization updated')} #${intent.detail.org_id}`
            )
            return
          }
        }
        setIntent(null)
        toast.error(
          uncertain
            ? t(
                'The result could not be confirmed. Refresh the organization before trying again.'
              )
            : t(failure.message)
        )
      }
    } finally {
      if (active.current === controller) {
        active.current = null
        setBusy(false)
        if (refresh) {
          void client.invalidateQueries({
            queryKey: ['organizations', actorId, identity.sid],
          })
        }
      }
    }
  }
  return (
    <Management.Provider
      value={(next) => {
        if (!active.current) {
          reset()
          setError('')
          setIntent(next)
        }
      }}
    >
      {children}
      {intent && (
        <ConfirmDialog
          open
          onOpenChange={(open) => {
            if (!open && !active.current) setIntent(null)
          }}
          title={title}
          desc={description}
          confirmText={confirm}
          destructive={
            intent.action === 'leave' ||
            intent.action === 'dissolve' ||
            showReason
          }
          disabled={!valid}
          isLoading={busy}
          handleConfirm={() => void handleSubmit(submit)()}
        >
          {(intent?.action === 'create' ||
            intent?.action === 'invite' ||
            intent.action === 'rename' ||
            intent.action === 'dissolve' ||
            showReason) && (
            <div className='space-y-2'>
              <Label htmlFor='org-entry'>{label}</Label>
              <Input
                id='org-entry'
                {...register('value')}
                autoComplete='off'
                readOnly={busy}
              />
            </div>
          )}
          {error && <p role='alert'>{t(error)}</p>}
        </ConfirmDialog>
      )}
      <SecureVerificationDialog {...verification.dialogProps} />
    </Management.Provider>
  )
}
