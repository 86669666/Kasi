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
import { useState } from 'react'

// Reset local drafts before their children render with a different source.
// Call unconditionally, passing individual inputs, not an inline options object.
export function useDraftSourceChanged(...inputs: readonly unknown[]): boolean {
  const [source, setSource] = useState<readonly unknown[] | null>(null)
  if (
    source &&
    source.length === inputs.length &&
    inputs.every((value, index) => Object.is(value, source[index]))
  ) {
    return false
  }
  setSource(inputs)
  return true
}
