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
import { z } from 'zod'

import {
  governanceOperation,
  organizationId as id,
} from '@/features/auth/secure-verification/api'
import { api, organizationRequestOptions } from '@/lib/api'
import { requireServerSuccess } from '@/lib/server-error-message'

import {
  readOrganizationData,
  type OrganizationDetail,
  type OrganizationMember,
  type OrganizationTransfer,
} from './api'

const transferSchema = z.object({
  kind: z.literal('transfer'),
  organization_id: id,
  organization_revision: id.nullable(),
  object_id: id,
  generation: id,
  from_user_id: id,
  target_user_id: id,
  status: z.enum(['pending', 'expired', 'cancelled', 'accepted', 'declined']),
  expires_at: z.number().int().nonnegative(),
})
type Slot = z.infer<typeof transferSchema>
type Target = Pick<OrganizationDetail, 'org_id' | 'name' | 'revision'>
export type GovernanceIntent = { detail: Target } & (
  | { action: 'rename' | 'dissolve' }
  | { action: 'self_disable'; disabled: boolean }
  | {
      action: 'transfer_initiate'
      detail: OrganizationDetail
      member: OrganizationMember
      slot: Slot | null
    }
  | { action: 'transfer_cancel'; slot: Slot }
  | { action: 'transfer_accept'; slot: OrganizationTransfer }
)
export async function readSlot(
  actorId: number,
  sid: string,
  detail: Target,
  signal: AbortSignal
) {
  const slot = transferSchema
    .nullable()
    .parse(
      await readOrganizationData(
        actorId,
        sid,
        `/api/organizations/${detail.org_id}/ownership-transfer`,
        signal
      )
    )
  if (
    slot &&
    (slot.organization_id !== detail.org_id ||
      (slot.status === 'pending' &&
        (slot.from_user_id !== String(actorId) ||
          slot.organization_revision !== detail.revision)))
  ) {
    throw new Error()
  }
  return slot
}
export function governanceRequest(intent: GovernanceIntent, value: string) {
  const { revision } = intent.detail
  switch (intent.action) {
    case 'rename':
      return { path: '/name', body: { revision, name: value } }
    case 'self_disable':
      return {
        path: '/self-state',
        body: {
          revision,
          disabled: intent.disabled,
          reason: intent.disabled ? value : '',
        },
      }
    case 'dissolve':
      return { path: '/dissolve', body: { revision } }
    case 'transfer_initiate':
      return {
        path: '/ownership-transfers',
        body: {
          revision,
          target_user_id: intent.member.user_id,
          previous_id: intent.slot?.object_id ?? '0',
          previous_generation: intent.slot?.generation ?? '0',
          replace:
            intent.slot?.status === 'pending' ||
            intent.slot?.status === 'expired',
        },
      }
    case 'transfer_cancel':
    case 'transfer_accept':
      return {
        path: `/ownership-transfers/${intent.slot.object_id}/${intent.action === 'transfer_cancel' ? 'cancel' : 'accept'}`,
        body: { revision, generation: intent.slot.generation },
      }
  }
}
export async function previewGovernance(
  intent: GovernanceIntent,
  body: object,
  identity: { userId: number; sid: string },
  signal: AbortSignal
) {
  const { action, detail } = intent
  const command = {
    organization_id: detail.org_id,
    ...body,
    ...(action === 'transfer_accept'
      ? { transfer_id: intent.slot.object_id }
      : {}),
  }
  const response = await api.post(
    `/api/organizations/${detail.org_id}/authorization-context`,
    { action, command },
    organizationRequestOptions(identity, signal)
  )
  signal.throwIfAborted()
  const { operation } = z
    .object({
      operation: governanceOperation,
      display: z.object({ organization_name: z.literal(detail.name) }),
    })
    .parse(requireServerSuccess(response.data).data)
  const actual = operation.context.command
  if (
    operation.scope !== `organization.${action}` ||
    Object.entries(command).some(([k, v]) => Reflect.get(actual, k) !== v)
  ) {
    throw new Error()
  }
  const actor = String(identity.userId)
  if (operation.scope === 'organization.transfer_initiate') {
    const s = operation.context.snapshot
    if (
      intent.action !== 'transfer_initiate' ||
      s.from_user_id !== actor ||
      s.to_user_id !== intent.member.user_id ||
      s.from_member_revision !== intent.detail.my_member_revision ||
      s.to_member_revision !== intent.member.revision ||
      s.generation !== String(BigInt(intent.slot?.generation ?? 0) + 1n)
    ) {
      throw new Error()
    }
  }
  if (operation.scope === 'organization.transfer_accept') {
    const s = operation.context.snapshot
    if (
      intent.action !== 'transfer_accept' ||
      s.from_user_id !== intent.slot.from_user_id ||
      s.to_user_id !== actor ||
      intent.slot.target_user_id !== actor
    ) {
      throw new Error()
    }
  }
  return operation
}
export function matchesGovernanceReceipt(
  intent: GovernanceIntent,
  result: {
    action: string
    organization_id: string
    revision: string
    object_id: string
    object_kind: string
    generation: string | null
    status: string | null
  }
) {
  if (
    result.action !== intent.action ||
    result.organization_id !== intent.detail.org_id ||
    BigInt(result.revision) <= BigInt(intent.detail.revision)
  ) {
    return false
  }
  if (!('slot' in intent)) {
    return (
      result.object_kind === 'organization' &&
      result.object_id === intent.detail.org_id &&
      result.status === null &&
      result.generation === null
    )
  }
  if (
    result.object_kind !== 'transfer' ||
    (intent.slot && result.object_id !== intent.slot.object_id)
  ) {
    return false
  }
  if (intent.action === 'transfer_initiate') {
    return (
      result.status === 'pending' &&
      result.generation === String(BigInt(intent.slot?.generation ?? 0) + 1n)
    )
  }
  return (
    result.generation === intent.slot.generation &&
    result.status ===
      (intent.action === 'transfer_cancel' ? 'cancelled' : 'accepted')
  )
}

// A lost response is never permission to replay a proof. Only reconcile the
// selected generation, never a later request for the same pair of users.
export async function confirmedTransfer(
  intent: Extract<GovernanceIntent, { slot: unknown }>,
  identity: { userId: number; sid: string },
  signal: AbortSignal
) {
  const { detail, slot } = intent
  const actor = String(identity.userId)
  const root = `/api/organizations/${detail.org_id}`
  if (intent.action === 'transfer_initiate') {
    const latest = transferSchema
      .nullable()
      .parse(
        await readOrganizationData(
          identity.userId,
          identity.sid,
          `${root}/ownership-transfer`,
          signal
        )
      )
    return (
      latest !== null &&
      latest.organization_id === detail.org_id &&
      latest.from_user_id === actor &&
      latest.target_user_id === intent.member.user_id &&
      (!slot || slot.object_id === latest.object_id) &&
      latest.generation === String(BigInt(slot?.generation ?? 0) + 1n) &&
      latest.status === 'pending' &&
      latest.organization_revision !== null &&
      BigInt(latest.organization_revision) > BigInt(detail.revision)
    )
  }
  const original = intent.slot
  const result = transferSchema.parse(
    await readOrganizationData(
      identity.userId,
      identity.sid,
      `${root}/ownership-transfers/${original.object_id}/generations/${original.generation}`,
      signal
    )
  )
  return (
    result.organization_id === detail.org_id &&
    result.object_id === original.object_id &&
    result.generation === original.generation &&
    result.from_user_id === original.from_user_id &&
    result.target_user_id === original.target_user_id &&
    result.status ===
      (intent.action === 'transfer_cancel' ? 'cancelled' : 'accepted')
  )
}
