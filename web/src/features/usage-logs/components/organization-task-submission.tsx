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
import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { Button } from '@/components/ui/button'
import { Textarea } from '@/components/ui/textarea'
import {
  OrganizationRequestFailure,
  submitOrganizationTask,
} from '@/features/organizations/api'
import { pendingRequest } from '@/features/organizations/request-receipt'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber, formatQuota } from '@/lib/format'

export type OrganizationTaskIntent = { id: string; text: string }
type Props = {
  actorId: number
  sid: string
  orgId: string
  orgName: string
  reservation: number
  policyVersion: string
  unconfirmed: Map<string, OrganizationTaskIntent>
  refresh: () => void
}

export function OrganizationTaskSubmission(props: Props) {
  const { t, i18n } = useTranslation()
  const [open, setOpen] = useState(false)
  const [text, setText] = useState('')
  const [pending, setPending] = useState(false)
  const [error, setError] = useState('')
  const [taskId, setTaskId] = useState('')
  const tooLong = new TextEncoder().encode(text).length > 4096
  const active = useRef<AbortController | null>(null)
  useEffect(() => () => active.current?.abort(), [])

  async function confirm() {
    if (active.current || !text.trim() || tooLong) return
    const controller = new AbortController()
    active.current = controller
    setPending(true)
    let request: Awaited<ReturnType<typeof pendingRequest>> | undefined
    try {
      request = await pendingRequest(
        props,
        'task',
        props.orgId,
        text,
        controller.signal
      )
      controller.signal.throwIfAborted()
      const intent = { id: request.id, text }
      props.unconfirmed.set(props.orgId, intent)
      const receipt = await submitOrganizationTask(
        props.actorId,
        props.sid,
        props.orgId,
        intent.id,
        props.reservation,
        intent.text,
        props.policyVersion,
        controller.signal
      )
      if (controller.signal.aborted) return
      request.clear()
      props.unconfirmed.delete(props.orgId)
      setTaskId(receipt.task_id)
      setError('')
      setOpen(false)
      props.refresh()
    } catch (failure) {
      if (controller.signal.aborted) return
      if (!request) {
        setError(
          'Cannot save the request ID. Enable browser storage and try again.'
        )
        return
      }
      const status =
        failure instanceof OrganizationRequestFailure
          ? failure.status
          : undefined
      if (
        status &&
        [400, 401, 402, 403, 404, 409, 413, 415, 429].includes(status)
      ) {
        // A later refusal cannot settle an earlier ambiguous attempt.
        if (request && !request.retry) {
          request.clear()
          props.unconfirmed.delete(props.orgId)
        }
        if (status === 402) {
          setError('Insufficient available organization wallet balance.')
        } else if (status === 400 || status === 413 || status === 415) {
          setError('Invalid organization request.')
        } else {
          setError('Refresh the list and try again.')
        }
        if (status === 403 || status === 404) props.refresh()
      } else {
        setError(
          'Submission unconfirmed. Retry this request or check the task list.'
        )
      }
    } finally {
      active.current = null
      if (!controller.signal.aborted) setPending(false)
    }
  }

  return (
    <>
      <Button
        size='sm'
        onClick={() => {
          const last = props.unconfirmed.get(props.orgId)
          setText(last?.text ?? '')
          setError(
            last
              ? 'Submission unconfirmed. Retry this request or check the task list.'
              : ''
          )
          setTaskId('')
          setOpen(true)
        }}
      >
        {t('Submit organization task')}
      </Button>
      {taskId && (
        <span role='status'>
          {t('Task ID')}: {taskId}
        </span>
      )}
      <ConfirmDialog
        open={open}
        onOpenChange={(next) => {
          if (!active.current) setOpen(next)
        }}
        title={t('Submit organization task')}
        desc={
          <>
            <span className='block break-all'>
              {t(
                'This task reserves {{amount}} quota units from {{organization}}.',
                {
                  organization: props.orgName,
                  amount: formatNumber(
                    props.reservation,
                    toIntlLocale(i18n.resolvedLanguage || i18n.language)
                  ),
                }
              )}
            </span>
            <span className='block'>
              #{props.orgId} · {formatQuota(props.reservation)}
            </span>
            <span className='block'>
              {t(
                'Retry with the original prompt. A different prompt starts a new task.'
              )}
            </span>
          </>
        }
        confirmText={error ? t('Retry') : t('Submit')}
        disabled={!text.trim() || tooLong}
        isLoading={pending}
        handleConfirm={() => void confirm()}
      >
        <label className='space-y-1'>
          <span>{t('Prompt')}</span>
          <Textarea
            value={text}
            readOnly={pending}
            maxLength={4096}
            onChange={(e) => {
              setError('')
              setText(e.target.value)
            }}
          />
        </label>
        {tooLong && <p role='alert'>{t('The prompt exceeds 4096 bytes.')}</p>}
        {error && <p role='alert'>{t(error)}</p>}
      </ConfirmDialog>
    </>
  )
}
