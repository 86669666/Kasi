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
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { StrictMode } from 'react'
import { afterEach, assert, expect, test, vi } from 'vitest'

import { PlaygroundInput } from '@/features/playground/components/input/playground-input'
import {
  DEFAULT_CONFIG,
  DEFAULT_PARAMETER_ENABLED,
} from '@/features/playground/constants'

import {
  PromptInput,
  PromptInputProvider,
  PromptInputSpeechButton,
  PromptInputTextarea,
} from '../prompt-input'

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

test.each([false, true])(
  'a failed read keeps the draft and attachment for retry (edited while reading: %s)',
  async (edit) => {
    const file = new File(['hi'], 'sample.txt', { type: 'text/plain' })
    mockObjectUrls()
    const read = vi
      .spyOn(FileReader.prototype, 'readAsDataURL')
      .mockImplementationOnce(() => {})
    const user = userEvent.setup()
    const onSubmit = vi.fn()
    const onError = vi.fn()
    render(
      <PromptInput onSubmit={onSubmit} onError={onError}>
        <PromptInputTextarea />
        <button type='submit'>Send</button>
      </PromptInput>
    )
    const input = screen.getByRole('textbox')
    const send = screen.getByRole('button', { name: 'Send' })
    await user.upload(screen.getByLabelText('Upload files'), file)
    await user.type(input, 'draft')
    await user.click(send)
    await waitFor(() => expect(read).toHaveBeenCalledWith(file))
    if (edit) fireEvent.change(input, { target: { value: 'new draft' } })
    const reader = read.mock.contexts[0]
    assert.instanceOf(reader, FileReader)
    await act(async () => {
      reader.dispatchEvent(new ProgressEvent('error'))
      reader.dispatchEvent(new ProgressEvent('loadend'))
    })
    expect(onSubmit).not.toHaveBeenCalled()
    expect(onError).toHaveBeenCalledExactlyOnceWith({
      code: 'read',
      message: 'Failed to load',
    })
    const text = edit ? 'new draft' : 'draft'
    expect(input).toHaveValue(text)
    await user.click(send)
    await waitFor(() =>
      expect(onSubmit).toHaveBeenCalledWith(
        {
          text,
          files: [
            {
              type: 'file',
              filename: file.name,
              mediaType: file.type,
              url: 'data:text/plain;base64,aGk=',
            },
          ],
        },
        expect.anything()
      )
    )
    expect(input).toHaveValue('')
  }
)

function mockObjectUrls() {
  const live = new Map<string, Blob>()
  let serial = 0
  vi.stubGlobal(
    'URL',
    class extends URL {
      static createObjectURL(blob: Blob) {
        const url = `blob:fixture-${serial++}`
        live.set(url, blob)
        return url
      }
      static revokeObjectURL(url: string) {
        live.delete(url)
      }
    }
  )
  vi.stubGlobal('fetch', async (url: string) => {
    const file = live.get(url)
    if (!file) throw new Error('Object URL no longer available')
    return { blob: async () => file }
  })
  return live
}

function pasteFile(input: HTMLElement, file: File) {
  fireEvent.paste(input, {
    clipboardData: { items: [{ kind: 'file', getAsFile: () => file }] },
  })
}

test.each([false, true])(
  'separate pastes submit both files once (retry after a failed read: %s)',
  async (retry) => {
    const live = mockObjectUrls()
    const onError = vi.fn()
    const onSubmit = vi.fn()
    const user = userEvent.setup()
    render(
      <PromptInput onSubmit={onSubmit} onError={onError}>
        <PromptInputTextarea />
        <button type='submit'>Send</button>
      </PromptInput>
    )
    const input = screen.getByRole('textbox')
    const send = screen.getByRole('button', { name: 'Send' })
    await user.type(input, 'draft')
    pasteFile(input, new File(['a'], 'a.txt', { type: 'text/plain' }))
    if (retry) {
      vi.spyOn(FileReader.prototype, 'readAsDataURL').mockImplementationOnce(
        function (this: FileReader) {
          this.dispatchEvent(new ProgressEvent('error'))
          this.dispatchEvent(new ProgressEvent('loadend'))
        }
      )
      await user.click(send)
      await waitFor(() =>
        expect(onError).toHaveBeenCalledExactlyOnceWith({
          code: 'read',
          message: 'Failed to load',
        })
      )
      expect(onSubmit).not.toHaveBeenCalled()
      await user.type(input, ' revised')
    }
    pasteFile(input, new File(['b'], 'b.txt', { type: 'text/plain' }))
    await user.click(send)
    await waitFor(() =>
      expect(onSubmit).toHaveBeenCalledExactlyOnceWith(
        {
          text: retry ? 'draft revised' : 'draft',
          files: [
            {
              filename: 'a.txt',
              type: 'file',
              mediaType: 'text/plain',
              url: 'data:text/plain;base64,YQ==',
            },
            {
              filename: 'b.txt',
              type: 'file',
              mediaType: 'text/plain',
              url: 'data:text/plain;base64,Yg==',
            },
          ],
        },
        expect.anything()
      )
    )
    expect(onError).toHaveBeenCalledTimes(retry ? 1 : 0)
    expect(live.size).toBe(0)
  }
)

test('removing one attachment leaves the other readable until unmount', async () => {
  const live = mockObjectUrls()
  const user = userEvent.setup()
  const { unmount } = render(
    <StrictMode>
      <PromptInput onSubmit={vi.fn()}>
        <PromptInputTextarea />
      </PromptInput>
    </StrictMode>
  )
  const input = screen.getByRole('textbox')
  const first = new File(['a'], 'a.txt')
  const second = new File(['b'], 'b.txt')
  fireEvent.change(screen.getByLabelText('Upload files'), {
    target: { files: [first, second] },
  })
  await user.click(input)
  await user.keyboard('{Backspace}')
  expect([...live.values()]).toEqual([first])
  expect([...live.values()][0]).toBe(first)
  unmount()
  expect(live.size).toBe(0)
})

test('unmounting a prompt leaves provider attachments available for the next prompt', async () => {
  const live = mockObjectUrls()
  const onSubmit = vi.fn()
  const tree = (key: string) => (
    <PromptInputProvider>
      <PromptInput key={key} onSubmit={onSubmit}>
        <PromptInputTextarea />
      </PromptInput>
    </PromptInputProvider>
  )
  const { rerender } = render(tree('first'))
  const file = new File(['a'], 'a.txt')
  pasteFile(screen.getByRole('textbox'), file)
  rerender(tree('next'))
  expect([...live.values()][0]).toBe(file)
  await userEvent.setup().type(screen.getByRole('textbox'), '{Enter}')
  await waitFor(() => expect(onSubmit).toHaveBeenCalledOnce())
  expect(live.size).toBe(0)
})

test('Playground sends the captured text once and keeps edits made while reading', async () => {
  mockObjectUrls()
  const read = vi
    .spyOn(FileReader.prototype, 'readAsDataURL')
    .mockImplementationOnce(() => {})
  const onSubmit = vi.fn()
  render(
    <PlaygroundInput
      config={DEFAULT_CONFIG}
      onSubmit={onSubmit}
      models={[{ label: 'Demo', value: 'demo' }]}
      modelValue='demo'
      onModelChange={vi.fn()}
      groups={[{ label: 'Demo', value: 'demo', ratio: 1 }]}
      groupValue='demo'
      onGroupChange={vi.fn()}
      onConfigChange={vi.fn()}
      onParameterEnabledChange={vi.fn()}
      parameterEnabled={DEFAULT_PARAMETER_ENABLED}
    />
  )
  const input = screen.getByRole('textbox')
  fireEvent.change(input, { target: { value: 'original' } })
  pasteFile(input, new File(['a'], 'a.txt'))
  fireEvent.keyDown(input, { key: 'Enter' })
  await waitFor(() => expect(read).toHaveBeenCalledOnce())
  fireEvent.change(input, { target: { value: 'next' } })
  const reader = read.mock.contexts[0]
  assert.instanceOf(reader, FileReader)
  Object.defineProperty(reader, 'result', {
    value: 'data:text/plain;base64,YQ==',
  })
  await act(async () => {
    reader.dispatchEvent(new ProgressEvent('loadend'))
  })
  expect(onSubmit).toHaveBeenCalledExactlyOnceWith('original')
  expect(input).toHaveValue('next')
  fireEvent.keyDown(input, { key: 'Enter' })
  await waitFor(() => expect(input).toHaveValue(''))
  expect(onSubmit.mock.calls).toEqual([['original'], ['next']])
})

class Recognition extends EventTarget {
  onstart: (() => void) | null = null
  onend: (() => void) | null = null
  onresult:
    | ((event: {
        results: { isFinal: boolean; 0: { transcript: string } }[]
      }) => void)
    | null = null
  start() {
    this.onstart?.()
  }
  stop = vi.fn()
  fail() {
    this.dispatchEvent(Object.assign(new Event('error'), { error: 'aborted' }))
  }
  result(transcript: string, isFinal = true) {
    this.onresult?.({ results: [{ isFinal, 0: { transcript } }] })
  }
}

test('replacement starts idle and ignores late events from stopped recognizers', async () => {
  const instances: Recognition[] = []
  vi.stubGlobal(
    'SpeechRecognition',
    class extends Recognition {
      constructor() {
        super()
        instances.push(this)
      }
    }
  )
  const log = vi.spyOn(console, 'error').mockImplementation(() => {})
  const user = userEvent.setup()
  const textareaRef = { current: document.createElement('textarea') }
  const previous = vi.fn()
  const active = vi.fn()
  const { rerender, unmount } = render(
    <PromptInputSpeechButton
      textareaRef={textareaRef}
      onTranscriptionChange={previous}
    />
  )
  const button = screen.getByRole('button')
  await user.click(button)
  expect(button).toHaveClass('animate-pulse')
  rerender(
    <PromptInputSpeechButton
      textareaRef={textareaRef}
      onTranscriptionChange={active}
    />
  )
  const [old, current] = instances
  expect(old.stop).toHaveBeenCalledOnce()
  expect(button).not.toHaveClass('animate-pulse')
  act(() => old.onstart?.())
  expect(button).not.toHaveClass('animate-pulse')
  await user.click(button)
  act(() => {
    old.fail()
    old.onend?.()
    old.result('stale')
  })
  expect(button).toHaveClass('animate-pulse')
  expect(log).not.toHaveBeenCalled()
  expect(previous).not.toHaveBeenCalled()
  expect(textareaRef.current.value).toBe('')
  act(() => {
    current.result('partial', false)
    current.result('final')
  })
  expect(active).toHaveBeenCalledExactlyOnceWith('final')
  expect(textareaRef.current.value).toBe('final')
  act(() => current.fail())
  expect(button).not.toHaveClass('animate-pulse')
  await user.click(button)
  act(() => current.fail())
  expect(button).not.toHaveClass('animate-pulse')
  expect(log).toHaveBeenCalledTimes(2)
  expect(log).toHaveBeenCalledWith('Speech recognition error:', 'aborted')
  await user.click(button)
  expect(button).toHaveClass('animate-pulse')
  await user.click(button)
  expect(current.stop).toHaveBeenCalledOnce()
  act(() => current.onend?.())
  expect(button).not.toHaveClass('animate-pulse')
  current.stop.mockClear()
  unmount()
  expect(current.stop).toHaveBeenCalledOnce()
  current.fail()
  current.result('late')
  expect(log).toHaveBeenCalledTimes(2)
  expect(textareaRef.current.value).toBe('final')
})
