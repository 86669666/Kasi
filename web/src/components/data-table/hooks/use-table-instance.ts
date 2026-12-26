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
import { createTable, type TableOptions } from '@tanstack/react-table'
import { useState } from 'react'

// Keep the TanStack v8 core instance across renders so selection, resizing,
// pagination and column memoization all see the same table. Explicitly
// controlled state takes precedence over the table's own defaults.
export function useTableInstance<T>(options: TableOptions<T>) {
  const [table] = useState(() =>
    createTable<T>({
      renderFallbackValue: null,
      state: {},
      onStateChange: () => {},
      ...options,
    })
  )
  const [state, setState] = useState(table.initialState)
  table.setOptions((previous) => ({
    ...previous,
    ...options,
    state: { ...state, ...options.state },
    onStateChange(update) {
      setState(update)
      options.onStateChange?.(update)
    },
  }))
  return table
}
