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
import { zodResolver } from '@hookform/resolvers/zod'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { isAxiosError } from 'axios'
import { useForm, useWatch } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'
import { z } from 'zod'

import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import {
  ApiKeyGroupCombobox,
  type ApiKeyGroupOption,
} from '@/features/keys/components/api-key-group-combobox'
import { AutoGroupOrderEditor } from '@/features/keys/components/auto-group-order-editor'
import { api } from '@/lib/api'
import { handleServerError } from '@/lib/handle-server-error'
import {
  requireServerSuccess,
  translateServerText,
} from '@/lib/server-error-message'

import { securityProofConfig } from '../api'
import { useUsers } from './users-provider'

const schema = z.object({
  group: z.string(),
  auto_groups: z.array(z.string()),
  cross_group_retry: z.boolean(),
  inherit: z.boolean(),
})
type Routing = z.infer<typeof schema>
export type ViewKey = Omit<Routing, 'inherit'> & {
  id: number
  name: string
  masked: string
  revision: string
}
export type RoutingPage = {
  items: ViewKey[]
  total: number
  username: string
  user_group: string
  groups: Record<string, { desc: string; ratio: string | number }>
  defaults: string[]
  max_count: number
}

export function RoutingEditor(props: {
  target: number
  item: ViewKey
  page: RoutingPage
  close: () => void
}) {
  const { t } = useTranslation()
  const { requestVerification } = useUsers()
  const client = useQueryClient()
  const item = props.item
  const form = useForm<Routing>({
    resolver: zodResolver(schema),
    defaultValues: {
      group: item.group,
      auto_groups: item.auto_groups,
      cross_group_retry: item.cross_group_retry,
      inherit: !item.auto_groups.length,
    },
  })
  const values = useWatch({
    control: form.control,
    defaultValue: form.getValues(),
  }) as Routing
  const groups: ApiKeyGroupOption[] = Object.entries(props.page.groups).map(
    ([value, info]) => ({
      value,
      label: value,
      desc: translateServerText(t, info.desc),
      ratio: info.ratio,
    })
  )
  const defaults = props.page.defaults.flatMap((value) =>
    groups.filter((option) => option.value === value)
  )
  const auto = values.group === 'auto'
  const order = values.inherit ? props.page.defaults : values.auto_groups
  const invalid =
    auto &&
    (!order.length ||
      (!values.inherit && order.length > props.page.max_count) ||
      order.some((name) => !Object.hasOwn(props.page.groups, name)))
  const mutation = useMutation({
    mutationFn: async (value: Routing) => {
      const context = {
        user_id: props.target,
        token_id: item.id,
        revision: item.revision,
        group: value.group,
        auto_groups:
          value.group === 'auto' && !value.inherit ? value.auto_groups : [],
        cross_group_retry: value.group === 'auto' && value.cross_group_retry,
      }
      const proof = await requestVerification({
        scope: 'admin.user.routing',
        context,
        title: t('Save changes'),
        description: t('Verify to change routing for {{username}} · {{key}}', {
          username: props.page.username,
          key: item.name,
        }),
      })
      if (!proof) return false
      const res = await api.put(
        `/api/user-view/${props.target}/tokens/${item.id}`,
        context,
        securityProofConfig(proof.proof_token)
      )
      requireServerSuccess(res.data)
      return true
    },
    retry: false,
    onSuccess: async (saved) => {
      if (!saved) return
      toast.success(t('API Key updated successfully'))
      props.close()
      await client.invalidateQueries({
        queryKey: ['user-view', props.target, 'tokens'],
      })
    },
    meta: { errorToast: false },
    onError: async (err) => {
      if (isAxiosError(err) && err.response?.status === 409) {
        props.close()
        toast.error(t('Settings changed. Review the latest values.'))
        await client.invalidateQueries({
          queryKey: ['user-view', props.target, 'tokens'],
        })
        return
      }
      handleServerError(err, t('Failed to update API key'))
    },
  })
  return (
    <form onSubmit={form.handleSubmit((v) => mutation.mutate(v))}>
      <fieldset
        className='grid max-w-xl gap-4 pt-4'
        disabled={mutation.isPending}
      >
        <legend className='sr-only'>{item.name}</legend>
        <ApiKeyGroupCombobox
          options={groups}
          value={values.group}
          onValueChange={(group) => {
            form.setValue('group', group, { shouldDirty: true })
            form.setValue('cross_group_retry', group === 'auto', {
              shouldDirty: true,
            })
          }}
        />
        {auto && (
          <>
            <AutoGroupOrderEditor
              mode={values.inherit ? 'inherit' : 'custom'}
              options={groups}
              globalOptions={defaults}
              maxCount={props.page.max_count}
              value={values.auto_groups}
              onChange={(next) => {
                form.setValue('inherit', next.mode === 'inherit', {
                  shouldDirty: true,
                })
                form.setValue('auto_groups', next.groups, { shouldDirty: true })
              }}
            />
            {invalid && (
              <p role='alert' className='text-destructive text-sm'>
                {t('Select at least one Auto group or restore global Auto.')}
              </p>
            )}
            <Label className='flex items-center justify-between'>
              {t('Cross-group retry')}
              <Switch
                checked={values.cross_group_retry}
                onCheckedChange={(value) =>
                  form.setValue('cross_group_retry', value, {
                    shouldDirty: true,
                  })
                }
              />
            </Label>
          </>
        )}
        <div className='flex justify-end gap-2'>
          <Button type='button' variant='outline' onClick={props.close}>
            {t('Cancel')}
          </Button>
          <Button type='submit' disabled={!form.formState.isDirty || invalid}>
            {t('Save changes')}
          </Button>
        </div>
      </fieldset>
    </form>
  )
}
