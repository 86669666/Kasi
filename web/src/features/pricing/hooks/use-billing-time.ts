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
import { useSyncExternalStore } from 'react'

import { subscribeMinuteClock, getMinuteClock } from '@/hooks/use-minute-clock'

import { compileBillingExpression } from '../lib/billing-expression/parser'
import { TIME_FUNCTIONS } from '../lib/billing-expression/types'

function subscribeWithoutTime(): () => void {
  return () => {}
}
function getNoTime(): undefined {
  return undefined
}

/** One minute clock for active time-dependent previews; never used by settlement logs. */
export function useBillingTime(
  expression: string | null | undefined,
  enabled = true
): number | undefined {
  const compiled =
    expression && enabled ? compileBillingExpression(expression) : null
  const needsTime =
    compiled?.status === 'ready' &&
    TIME_FUNCTIONS.some((name) => compiled.functions.has(name))
  return useSyncExternalStore(
    needsTime ? subscribeMinuteClock : subscribeWithoutTime,
    needsTime ? getMinuteClock : getNoTime,
    getNoTime
  )
}
