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
import { useState, type ComponentProps } from 'react'

import { Input } from '@/components/ui/input'
import { getCurrencyDisplay } from '@/lib/currency'

type Props = Omit<ComponentProps<'input'>, 'value' | 'onChange'> & {
  value: number
  onChange: (units: number) => void
}

// Keep form defaults, dirty tracking and API payloads in integer quota units.
// Retain incomplete decimals locally so typing a small amount never rounds to zero.
export function UsdQuotaInput({ value, onChange, ...props }: Props) {
  const { quotaPerUnit } = getCurrencyDisplay().config
  const [draft, setDraft] = useState('')
  return (
    <Input
      {...props}
      type='number'
      inputMode='decimal'
      min={0}
      step='any'
      value={Number.isFinite(value) ? value / quotaPerUnit : draft}
      onChange={(event) => {
        const { value: text, valueAsNumber: usd } = event.currentTarget
        setDraft(text)
        const units = Math.round(usd * quotaPerUnit)
        onChange(
          Number.isSafeInteger(units) && units / quotaPerUnit === usd
            ? units
            : Number.NaN
        )
      }}
    />
  )
}
