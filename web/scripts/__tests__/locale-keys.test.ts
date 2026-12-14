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
import { spawnSync } from 'node:child_process'
import {
  mkdirSync,
  mkdtempSync,
  readFileSync,
  readdirSync,
  rmSync,
  statSync,
  writeFileSync,
} from 'node:fs'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'

import { afterEach, beforeEach, expect, it } from 'vitest'

const cli = resolve('scripts/sync-i18n.mjs')
const locales = ['en', 'fr', 'ja', 'ru', 'vi', 'zh', 'zh-TW']
let root: string
let dir: string
const key = 'Hello {{name}}'

function run(args: string[], changes?: unknown) {
  return spawnSync(process.execPath, [cli, ...args], {
    cwd: root,
    input: JSON.stringify(changes),
    encoding: 'utf8',
    timeout: 10000,
  })
}

function snapshot() {
  return readdirSync(dir).map((file) => {
    const path = join(dir, file)
    return [
      file,
      statSync(path, { bigint: true }).mtimeNs,
      readFileSync(path, 'utf8'),
    ]
  })
}

beforeEach(() => {
  root = mkdtempSync(join(tmpdir(), 'newapi-i18n-'))
  dir = join(root, 'src/i18n/locales')
  mkdirSync(dir, { recursive: true })
  for (const locale of locales) {
    writeFileSync(
      join(dir, `${locale}.json`),
      JSON.stringify({ translation: { [key]: key } })
    )
  }
})

afterEach(() => rmSync(root, { recursive: true, force: true }))

it('checks exact keys, including keys absent everywhere, without writing reports or locales', () => {
  const before = snapshot()
  expect(run(['--check']).status).toBe(0)
  const missing = run(['--check', 'Not in any file'])
  expect(missing.status).toBe(1)
  expect(missing.stderr).toContain('Not in any file')
  expect(snapshot()).toEqual(before)
})

it('reports missing translations and incorrect variables without filling them', () => {
  writeFileSync(join(dir, 'fr.json'), JSON.stringify({ translation: {} }))
  writeFileSync(
    join(dir, 'ja.json'),
    JSON.stringify({ translation: { [key]: '{{other}}' } })
  )
  const before = snapshot()
  const result = run(['--check'])
  expect(result.status).toBe(1)
  expect(result.stderr).toContain('fr')
  expect(result.stderr).toContain('ja')
  expect(snapshot()).toEqual(before)
})

it('rejects the entire patch before writing on incomplete keys, invalid locales or mismatched variables', () => {
  const before = snapshot()
  for (const patch of [
    { [key]: { fr: 'Bonjour {{name}}' }, New: { en: 'New' } },
    { [key]: { fr: 'Bonjour {{name}}', zz: 'Oops' } },
    { [key]: { fr: 'Bonjour {{name}}', ja: 'No variable' } },
  ]) {
    expect(run(['--apply'], patch).status).toBe(1)
  }
  expect(snapshot()).toEqual(before)
})

it('applies all seven translations, then corrects only the requested locale', () => {
  const values = Object.fromEntries(
    locales.map((locale) => [locale, `${locale} {{n}}`])
  )
  const add = run(['--apply'], { 'Count {{n}}': values })
  expect(add.status, add.stderr).toBe(0)
  const before = snapshot()
  const edit = run(['--apply'], { [key]: { fr: 'Bonjour {{name}}' } })
  expect(edit.status, edit.stderr).toBe(0)
  expect(snapshot().filter(([file]) => file !== 'fr.json')).toEqual(
    before.filter(([file]) => file !== 'fr.json')
  )
  for (const locale of locales) {
    const file = JSON.parse(readFileSync(join(dir, `${locale}.json`), 'utf8'))
    expect(file.translation).toEqual({
      [key]: locale === 'fr' ? 'Bonjour {{name}}' : key,
      'Count {{n}}': values[locale],
    })
  }
  expect(run(['--check']).status).toBe(0)
})
