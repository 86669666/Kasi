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
import { useTranslation } from 'react-i18next'

import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { formatQuota } from '@/lib/format'

import { getOrganizationWallet } from './api'

type OrganizationWalletProps = {
  actorId: number
  sid: string
  orgId: string
}

export function OrganizationWalletSummary(props: OrganizationWalletProps) {
  const { t } = useTranslation()
  const wallet = useQuery({
    queryKey: [
      'organizations',
      props.actorId,
      props.sid,
      props.orgId,
      'wallet',
    ],
    queryFn: ({ signal }) =>
      getOrganizationWallet(props.actorId, props.sid, props.orgId, signal),
    gcTime: 0,
    retry: false,
    meta: { errorToast: false },
  })

  return (
    <section aria-label={t('Organization wallet')} className='space-y-2'>
      <h4 className='font-medium'>{t('Organization wallet')}</h4>
      {wallet.isPending && <LoadingState />}
      {wallet.isError && (
        <ErrorState
          title={t('Unable to load organization wallet')}
          onRetry={() => void wallet.refetch()}
        />
      )}
      {wallet.isSuccess && (
        <dl className='grid grid-cols-3 gap-2 text-sm'>
          <div>
            <dt className='text-muted-foreground'>{t('Balance')}</dt>
            <dd>{formatQuota(Number(wallet.data.balance))}</dd>
          </div>
          <div>
            <dt className='text-muted-foreground'>{t('Reserved')}</dt>
            <dd>{formatQuota(Number(wallet.data.reserved))}</dd>
          </div>
          <div>
            <dt className='text-muted-foreground'>{t('Available')}</dt>
            <dd>{formatQuota(Number(wallet.data.available))}</dd>
          </div>
        </dl>
      )}
    </section>
  )
}
