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

import { createTable, getCoreRowModel } from '@tanstack/react-table'
import { fireEvent, waitFor } from '@testing-library/react'
import { expect } from 'vitest'

// jsdom computes Vaul's exit animation but has no AnimationEvent constructor.
// Radix checks the actual animation name before unmounting the dialog.
export async function finishDrawerExit(drawer: HTMLElement) {
  await waitFor(() => expect(drawer).toHaveAttribute('data-state', 'closed'))
  const animationName = getComputedStyle(drawer).animationName
  fireEvent(
    drawer,
    Object.assign(new Event('animationend', { bubbles: true }), {
      animationName,
    })
  )
}

export function createFilterTable() {
  return createTable<never>({
    data: [],
    columns: [],
    state: {},
    onStateChange: () => {},
    renderFallbackValue: null,
    getCoreRowModel: getCoreRowModel(),
  })
}
