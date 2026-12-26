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
  organizationId,
  platformStateOperation,
} from '@/features/auth/secure-verification/api'
import {
  api,
  organizationRequestOptions,
  type ExpectedAuthIdentity,
} from '@/lib/api'

const stateSchema = z.object({
  organization_id: organizationId,
  name: z.string().min(1),
  revision: organizationId,
  platform_disabled: z.boolean(),
  self_disabled: z.boolean(),
  dissolved: z.boolean(),
})

export type PlatformOrganizationState = z.infer<typeof stateSchema>

function data(response: { data: { success?: boolean; data?: unknown } }) {
  if (response.data.success !== true) {
    throw new Error('Invalid organization response')
  }
  return response.data.data
}

export async function readPlatformState(
  id: string,
  identity: ExpectedAuthIdentity,
  signal: AbortSignal
) {
  const response = await api.get(
    `/api/platform/organizations/${organizationId.parse(id)}/state`,
    organizationRequestOptions(identity, signal)
  )
  const state = stateSchema.parse(data(response))
  if (state.organization_id !== id) {
    throw new Error('Organization does not match')
  }
  return state
}

export async function previewPlatformState(
  state: PlatformOrganizationState,
  reason: string,
  identity: ExpectedAuthIdentity,
  signal: AbortSignal
) {
  const command = {
    organization_id: state.organization_id,
    revision: state.revision,
    disabled: !state.platform_disabled,
    reason,
  }
  const response = await api.post(
    `/api/platform/organizations/${state.organization_id}/authorization-context`,
    { action: 'platform_disable', command },
    organizationRequestOptions(identity, signal)
  )
  const { operation, display } = z
    .object({
      operation: platformStateOperation,
      display: z.object({
        organization_name: z.literal(state.name),
        disabled: z.literal(command.disabled),
      }),
    })
    .parse(data(response))
  const confirmed = operation.context.command
  if (
    confirmed.organization_id !== command.organization_id ||
    confirmed.revision !== command.revision ||
    confirmed.disabled !== display.disabled ||
    confirmed.reason !== reason
  ) {
    throw new Error('Organization preview does not match')
  }
  return operation
}

export async function writePlatformState(
  operation: z.infer<typeof platformStateOperation>,
  token: string,
  identity: ExpectedAuthIdentity,
  signal: AbortSignal
) {
  const { organization_id, ...body } = operation.context.command
  const response = await api.post(
    `/api/platform/organizations/${organization_id}/state`,
    body,
    {
      ...organizationRequestOptions(identity, signal),
      headers: { 'X-Security-Proof': token },
    }
  )
  const receipt = z
    .object({
      action: z.literal('platform_disable'),
      object_kind: z.literal('organization'),
      organization_id: z.literal(organization_id),
      object_id: z.literal(organization_id),
      revision: organizationId,
      event_id: organizationId,
    })
    .parse(data(response))
  if (BigInt(receipt.revision) <= BigInt(body.revision)) {
    throw new Error('Organization revision did not advance')
  }
  return receipt.revision
}
