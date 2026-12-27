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
import { Link } from '@tanstack/react-router'
import { Eye, ArrowLeft, ArrowRight, RefreshCw } from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { EmptyState } from '@/components/empty-state'
import { ErrorState } from '@/components/error-state'
import { SectionPageLayout } from '@/components/layout'
import { LoadingState } from '@/components/loading-state'
import { Button } from '@/components/ui/button'
import { Pagination } from '@/components/ui/pagination'
import { Tabs, TabsList, TabsTrigger, TabsContent } from '@/components/ui/tabs'
import { CacheReadSummary } from '@/features/usage-logs/components/cache-hit-badge'
import { DetailsDialog } from '@/features/usage-logs/components/dialogs/details-dialog'
import { LogCostDisplay } from '@/features/usage-logs/components/log-cost-display'
import {
  usageLogSchema,
  type UsageLog,
} from '@/features/usage-logs/data/schema'
import {
  getLogCacheUsage,
  parseLogOther,
} from '@/features/usage-logs/lib/format'
import { getLogTypeConfig } from '@/features/usage-logs/lib/utils'
import { toIntlLocale } from '@/i18n/languages'
import { api } from '@/lib/api'
import { formatNumber, formatTimestampToDate } from '@/lib/format'
import { ROLE } from '@/lib/roles'
import { requireServerSuccess } from '@/lib/server-error-message'
import { useAuthStore } from '@/stores/auth-store'

import { RoutingEditor, type RoutingPage } from './user-routing'

const pageSize = 15
type LogPage = { items: UsageLog[]; username: string; total: number }

function PersonalLogs(props: { items: UsageLog[] }) {
  const { t } = useTranslation()
  const [selected, setSelected] = useState<UsageLog>()
  if (!props.items.length) return <EmptyState title={t('No Logs Found')} />
  return (
    <>
      {props.items.map((log) => {
        const other = parseLogOther(log.other)
        const usage = getLogCacheUsage(log, other)
        return (
          <div
            key={log.id}
            className='grid min-w-0 gap-3 border-b py-4 text-sm sm:grid-cols-[minmax(0,1fr)_auto_auto] sm:items-center'
          >
            <div className='min-w-0'>
              <div className='truncate font-medium'>
                {log.model_name || t(getLogTypeConfig(log.type, other).label)} ·{' '}
                {log.token_name || t(getLogTypeConfig(log.type, other).label)}
              </div>
              <div className='text-muted-foreground mt-1 truncate text-xs'>
                {formatTimestampToDate(log.created_at)} · {log.group || '—'}
              </div>
            </div>
            <div className='flex flex-wrap items-center gap-3 text-xs'>
              {usage.showRead && (
                <CacheReadSummary read={usage.read} hit={usage.hit} />
              )}
              <LogCostDisplay
                quota={log.quota}
                other={other}
                showBillingSource
              />
            </div>
            <Button
              size='sm'
              variant='outline'
              onClick={() => setSelected(log)}
            >
              {t('View details')}
            </Button>
          </div>
        )
      })}
      {selected && (
        <DetailsDialog
          log={selected}
          open
          isAdmin={false}
          isRoot={false}
          onOpenChange={(open) => {
            if (!open) setSelected(undefined)
          }}
        />
      )}
    </>
  )
}

function PersonalKeys(props: { target: number; data: RoutingPage }) {
  const { t } = useTranslation()
  const [editing, setEditing] = useState<number>()
  if (!props.data.items.length) {
    return <EmptyState title={t('No API Keys Found')} />
  }
  return props.data.items.map((item) => {
    const open = editing === item.id
    const order = item.auto_groups.length
      ? item.auto_groups
      : props.data.defaults
    return (
      <div key={item.id} className='border-b py-4'>
        <div className='flex items-center gap-3'>
          <div className='min-w-0 flex-1 text-sm'>
            <div className='truncate font-medium'>
              {item.name}{' '}
              <span className='text-muted-foreground font-mono font-normal'>
                {item.masked}
              </span>
            </div>
            <p className='text-muted-foreground mt-1 break-words'>
              {item.group || t('Follow user group')}
              {item.group === 'auto' && ` · ${order.join(' → ')}`}
              {item.cross_group_retry && ` · ${t('Cross-group retry')}`}
            </p>
          </div>
          <Button
            size='sm'
            variant='outline'
            disabled={editing !== undefined && !open}
            aria-expanded={open}
            onClick={() => setEditing(open ? undefined : item.id)}
          >
            {open ? t('Close') : t('Edit')}
          </Button>
        </div>
        {open && (
          <RoutingEditor
            key={item.revision}
            target={props.target}
            item={item}
            page={props.data}
            close={() => setEditing(undefined)}
          />
        )}
      </div>
    )
  })
}

export default function UserView(props: { target: number }) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const user = useAuthStore((s) => s.auth.user)
  const [tab, setTab] = useState('tokens')
  const [page, setPage] = useState(1)
  const query = useQuery({
    queryKey: ['user-view', props.target, tab, user?.id, page],
    enabled: user?.role === ROLE.SUPER_ADMIN,
    retry: false,
    gcTime: 0,
    refetchOnWindowFocus: false,
    queryFn: async ({ signal }) => {
      const res = await api.get<{
        success: boolean
        data: RoutingPage | LogPage
      }>(`/api/user-view/${props.target}/${tab}`, {
        params: { p: page, page_size: pageSize },
        signal,
      })
      const data = requireServerSuccess(res.data).data
      if ('groups' in data) return data
      return { ...data, items: usageLogSchema.array().parse(data.items) }
    },
  })
  if (user?.role !== ROLE.SUPER_ADMIN) return null
  const data = query.data
  const pages = Math.max(1, Math.ceil((data?.total ?? 0) / pageSize))
  return (
    <SectionPageLayout>
      <SectionPageLayout.Title>{t('User view')}</SectionPageLayout.Title>
      <SectionPageLayout.Actions>
        <Button
          variant='outline'
          size='sm'
          render={<Link to='/users' search={{}} />}
        >
          {t('Exit user view')}
        </Button>
      </SectionPageLayout.Actions>
      <SectionPageLayout.Content>
        <div className='mx-auto w-full max-w-5xl space-y-4'>
          <div className='flex items-center gap-2 rounded-lg border border-orange-300/60 bg-orange-50 px-4 py-3 text-sm text-orange-950 dark:bg-orange-950/40 dark:text-orange-100'>
            <Eye className='size-4 shrink-0' />
            <span className='truncate font-medium'>
              {data?.username} #{props.target}
            </span>
            <span className='ml-auto shrink-0 text-xs'>
              {t('Actions are audited')}
            </span>
          </div>
          <Tabs
            value={tab}
            onValueChange={(next) => {
              setTab(String(next))
              setPage(1)
            }}
          >
            <div className='flex justify-between gap-2'>
              <TabsList>
                <TabsTrigger value='tokens'>{t('API Keys')}</TabsTrigger>
                <TabsTrigger value='logs'>{t('Usage Logs')}</TabsTrigger>
              </TabsList>
              <Button
                variant='ghost'
                size='icon'
                aria-label={t('Refresh')}
                disabled={query.isFetching}
                onClick={() => void query.refetch()}
              >
                <RefreshCw />
              </Button>
            </div>
            {query.isPending && <LoadingState />}
            {query.isError && (
              <ErrorState onRetry={() => void query.refetch()} />
            )}
            {query.isSuccess && data && (
              <>
                <TabsContent value='tokens'>
                  {'groups' in data && (
                    <PersonalKeys target={props.target} data={data} />
                  )}
                </TabsContent>
                <TabsContent value='logs'>
                  {!('groups' in data) && <PersonalLogs items={data.items} />}
                </TabsContent>
              </>
            )}
          </Tabs>
          {(pages > 1 || page > 1) && (
            <Pagination className='items-center gap-4 text-sm'>
              <Button
                aria-label={t('Previous page')}
                variant='outline'
                size='icon'
                disabled={page === 1}
                onClick={() => setPage(page - 1)}
              >
                <ArrowLeft />
              </Button>
              {formatNumber(page, locale)} / {formatNumber(pages, locale)}
              <Button
                aria-label={t('Next page')}
                variant='outline'
                size='icon'
                disabled={page >= pages}
                onClick={() => setPage(page + 1)}
              >
                <ArrowRight />
              </Button>
            </Pagination>
          )}
        </div>
      </SectionPageLayout.Content>
    </SectionPageLayout>
  )
}
