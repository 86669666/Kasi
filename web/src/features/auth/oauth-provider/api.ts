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
import axios from 'axios'

import type { SecurityProof } from '@/features/auth/secure-verification/types'
import { validPublicOAuthScopes } from '@/features/system-settings/auth/public-oauth/types'

import {
  authorizationIdentityMatches,
  validateAuthorizationRedirect,
  type AuthorizationIdentity,
  type AuthorizationPhase,
} from './lib/authorization'

export type AuthorizationPreview = {
  automatic?: true
  preview_token: string
  expires_at: number
  phase: AuthorizationPhase
  client_id: string
  client_name: string
  username: string
  requested_scopes: string[]
  allowed_scopes: string[]
  audience: string
  inference_consent_ref?: string
  inference_max_quota?: number
}

type AuthorizationDecision = {
  preview: AuthorizationPreview
  approve: boolean
  email: boolean
  offline: boolean
  balance: boolean
  usage: boolean
  tokens: boolean
  tokensWrite: boolean
  models?: boolean
  inference?: boolean
  inferenceProof?: SecurityProof
}

export function selectedScopes(decision: AuthorizationDecision) {
  if (!decision.approve || decision.preview.phase !== 'consent') return []
  const { requested_scopes, allowed_scopes } = decision.preview
  const choices = {
    profile: true,
    openid: true,
    email: decision.email,
    offline_access: decision.offline,
    'balance:read': decision.balance,
    'tokens:read': decision.tokens,
    'tokens:write': decision.tokensWrite,
    'usage:read': decision.usage,
    'models:read': decision.models,
    'inference:write': decision.inference,
  }
  return Object.entries(choices)
    .filter(
      ([scope, checked]) =>
        checked &&
        requested_scopes.includes(scope) &&
        allowed_scopes.includes(scope)
    )
    .map(([scope]) => scope)
}

// Intentionally separate from the dashboard client's refresh/token interceptors.
// No shared query/mutation cache ever retains this instance's responses/errors.
export const providerHTTP = axios.create({
  baseURL: '/',
  withCredentials: true,
  withXSRFToken: false,
  headers: {
    'Content-Type': 'application/json',
    Accept: 'application/json',
    'Cache-Control': 'no-store',
  },
})

export async function requestAuthorization(
  identity: AuthorizationIdentity,
  phase: AuthorizationPhase,
  signal: AbortSignal,
  challenge: string,
  decision?:
    | AuthorizationDecision
    | { automatic: true; preview: AuthorizationPreview }
): Promise<AuthorizationPreview | string> {
  try {
    if (signal.aborted || !authorizationIdentityMatches(identity)) {
      throw new Error('invalid_identity')
    }
    const body: Record<string, unknown> = { challenge }
    if (decision && 'automatic' in decision) {
      body.preview_token = decision.preview.preview_token
      body.decision = 'automatic'
      if (phase === 'consent') body.selected_scopes = []
    } else if (decision) {
      body.preview_token = decision.preview.preview_token
      let action = 'deny'
      if (decision.approve) {
        action = phase === 'login' ? 'continue' : 'approve'
      }
      body.decision = action
      if (phase === 'consent') {
        const scopes = selectedScopes(decision)
        if (decision.approve && !validPublicOAuthScopes(scopes)) {
          throw new Error('invalid_scopes')
        }
        body.selected_scopes = scopes
        if (scopes.includes('inference:write')) {
          const proof = decision.inferenceProof
          if (
            !proof ||
            proof.scope !== 'oauth.inference.authorize' ||
            !['password', '2fa', 'passkey'].includes(proof.method) ||
            typeof proof.proof_token !== 'string' ||
            !proof.proof_token.trim() ||
            !Number.isSafeInteger(proof.expires_at) ||
            proof.expires_at <= Date.now() / 1000
          ) {
            throw new Error('invalid_proof')
          }
          body.inference_proof = proof.proof_token
        }
      }
    }
    const response = await providerHTTP.post<unknown>(
      `/api/oauth/provider/${phase}${decision ? '' : '/preview'}`,
      body,
      { signal, headers: { Authorization: `Bearer ${identity.token}` } }
    )
    if (signal.aborted || !authorizationIdentityMatches(identity)) {
      throw new Error('invalid_identity')
    }
    const value = response.data
    if (!value || typeof value !== 'object' || Array.isArray(value)) {
      throw new Error('invalid_response')
    }
    const record = value as Record<string, unknown>
    if (decision) {
      if (Object.keys(record).length !== 1) {
        throw new Error('invalid_response')
      }
      return validateAuthorizationRedirect(record.redirect_to)
    }
    const fields = [
      'preview_token',
      'expires_at',
      'phase',
      'client_id',
      'client_name',
      'username',
      'requested_scopes',
      'allowed_scopes',
      'audience',
    ]
    const requested = record.requested_scopes
    const allowed = record.allowed_scopes
    const validPreview = (scopes: unknown): scopes is string[] =>
      validPublicOAuthScopes(scopes) ||
      (record.automatic === true &&
        Array.isArray(scopes) &&
        scopes.includes('organization:inference') &&
        scopes.includes('models:read') &&
        scopes.includes('inference:write') &&
        new Set(scopes).size === scopes.length &&
        validPublicOAuthScopes(
          scopes.filter((s) => s !== 'organization:inference')
        ))
    if (
      !validPreview(requested) ||
      !validPreview(allowed) ||
      !allowed.every((scope) => requested.includes(scope))
    ) {
      throw new Error('invalid_scopes')
    }
    if (record.automatic === true) fields.push('automatic')
    if (phase === 'consent' && allowed.includes('inference:write')) {
      fields.push('inference_consent_ref', 'inference_max_quota')
      if (
        typeof record.inference_consent_ref !== 'string' ||
        !/^[a-f0-9]{64}$/.test(record.inference_consent_ref) ||
        typeof record.inference_max_quota !== 'number' ||
        !Number.isSafeInteger(record.inference_max_quota) ||
        record.inference_max_quota <= 0
      ) {
        throw new Error('invalid_inference_preview')
      }
    }
    if (
      Object.keys(record).length !== fields.length ||
      fields.some((key) => !(key in record)) ||
      record.phase !== phase ||
      typeof record.expires_at !== 'number' ||
      !Number.isSafeInteger(record.expires_at) ||
      record.expires_at <= Date.now() / 1000 ||
      typeof record.preview_token !== 'string' ||
      !/^[A-Za-z0-9._~-]{1,2048}$/.test(record.preview_token) ||
      ['client_id', 'client_name', 'username', 'audience'].some(
        (key) => typeof record[key] !== 'string'
      ) ||
      !record.client_id ||
      !record.username ||
      !record.audience
    ) {
      throw new Error('invalid_response')
    }
    // Every required field and its type was checked above.
    return record as unknown as AuthorizationPreview
  } catch {
    // Discard Axios config/cause/request/response, which can contain capabilities.
    throw new Error(
      'Authorization could not be completed. Start again from your client.'
    )
  }
}
