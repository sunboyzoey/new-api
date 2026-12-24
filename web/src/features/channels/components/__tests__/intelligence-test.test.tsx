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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { Row } from '@tanstack/react-table'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import type { IntelligenceResult } from '../../intelligence-api'
import { channelSchema, type Channel } from '../../types'
import { ChannelsDialogs } from '../channels-dialogs'
import { ChannelsProvider } from '../channels-provider'
import { DataTableRowActions } from '../data-table-row-actions'
import { ChannelIntelligenceDialog } from '../dialogs/channel-intelligence-dialog'

const channel = channelSchema.parse({
  id: 42,
  type: 1,
  key: '',
  name: 'Drawing provider',
  models: 'model-a,model-b,gpt-6.1-sol',
  status: 1,
  created_time: 0,
  test_time: 0,
  response_time: 0,
  balance_updated_time: 0,
})
const result: IntelligenceResult = {
  id: '1700000000000-00000000000000000000000000000001',
  channel_id: 42,
  channel_name: 'Drawing provider',
  model: 'model-a',
  reasoning_effort: 'high',
  endpoint: 'openai-response',
  template_version: 'pelican_group_html_v4',
  started_at: 1700000000000,
  status: 'pending_review',
  duration_ms: 1500,
  svg: '<svg xmlns="http://www.w3.org/2000/svg"><circle r="5"/></svg>',
  output: '<script>window.shouldNeverRun=true</script>',
}
const clients: QueryClient[] = []
const originalAuth = useAuthStore.getState().auth

afterEach(() => {
  clients.forEach((client) => client.clear())
  clients.length = 0
  useAuthStore.setState({ auth: originalAuth })
})

function renderDialog() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  clients.push(client)
  const onClose = vi.fn()
  const view = render(
    <QueryClientProvider client={client}>
      <ChannelIntelligenceDialog channel={channel} onClose={onClose} />
    </QueryClientProvider>
  )
  return { ...view, onClose }
}

function intelligenceResponse(path: unknown, detail: object, history: object) {
  if (String(path).includes('intelligence-schedules')) {
    return { items: [], scheduler_enabled: true }
  }
  if (String(path).endsWith(result.id)) {
    return detail
  }
  return history
}

it('submits the chosen model and effort and lets a running test continue after closing', async () => {
  let submitted = false
  vi.spyOn(api, 'get').mockImplementation(async (path) => ({
    data: {
      success: true,
      data: intelligenceResponse(
        path,
        { ...result, status: 'running', output: undefined, svg: undefined },
        {
          items: submitted ? [{ ...result, status: 'running' }] : [],
          next_before: '',
        }
      ),
    },
  }))
  const post = vi.spyOn(api, 'post').mockImplementation(async () => {
    submitted = true
    return {
      data: {
        success: true,
        data: {
          ...result,
          status: 'running',
          output: undefined,
          svg: undefined,
        },
      },
    }
  })
  const user = userEvent.setup()
  const { onClose } = renderDialog()
  await screen.findByText('No test history yet')
  expect(screen.getByLabelText('Model', { exact: true })).toHaveValue(
    'gpt-6.1-sol'
  )
  expect(screen.getByLabelText('Reasoning effort')).toHaveValue('medium')
  await user.click(screen.getByLabelText('Model', { exact: true }))
  await user.click(await screen.findByRole('option', { name: 'model-b' }))
  await user.click(screen.getByLabelText('Reasoning effort'))
  await user.click(await screen.findByRole('option', { name: /^high$/ }))
  await user.click(screen.getByRole('button', { name: 'Start test' }))
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith('/api/channel/42/intelligence-tests', {
      model: 'model-b',
      reasoning_effort: 'high',
      endpoint: 'openai-response',
    })
  )
  expect(screen.getByRole('button', { name: 'Start test' })).toBeDisabled()
  await user.keyboard('{Escape}')
  expect(onClose).toHaveBeenCalled()
})

it('loads persisted history on reopen and shows drawing output as inert text and an image', async () => {
  vi.spyOn(api, 'get').mockImplementation(async (path) => ({
    data: {
      success: true,
      data: intelligenceResponse(path, result, {
        items: [result],
        next_before: '',
      }),
    },
  }))
  renderDialog()
  const image = await screen.findByRole('img', {
    name: 'Pelican bicycle SVG drawing',
  })
  expect(image).toHaveAttribute(
    'src',
    expect.stringContaining('data:image/svg+xml')
  )
  await userEvent.click(screen.getByText('Original output'))
  expect(screen.getByText(result.output ?? '')).toBeInTheDocument()
  expect(document.querySelector('script')).toBeNull()
  expect(screen.getByText('Ready for visual review')).toBeInTheDocument()
})

it('loads older history with its cursor and returns to the latest page', async () => {
  const get = vi.spyOn(api, 'get').mockImplementation(async (path, config) => ({
    data: {
      success: true,
      data: intelligenceResponse(path, result, {
        items: [result],
        next_before: config?.params?.before ? '' : result.id,
      }),
    },
  }))
  const user = userEvent.setup()
  renderDialog()
  await user.click(await screen.findByRole('button', { name: 'Older results' }))
  await waitFor(() =>
    expect(get).toHaveBeenCalledWith(
      '/api/channel/42/intelligence-tests',
      expect.objectContaining({ params: { before: result.id } })
    )
  )
  await user.click(screen.getByRole('button', { name: 'Latest results' }))
  expect(
    await screen.findByRole('button', { name: 'Older results' })
  ).toBeInTheDocument()
})

it('shows a retry action when local history cannot be loaded', async () => {
  const get = vi.spyOn(api, 'get').mockImplementation(async (path) => {
    if (String(path).includes('intelligence-schedules')) {
      return {
        data: { success: true, data: { items: [], scheduler_enabled: true } },
      }
    }
    throw new Error('unavailable')
  })
  renderDialog()
  await userEvent.click(await screen.findByRole('button', { name: 'Retry' }))
  await waitFor(() => expect(get.mock.calls.length).toBeGreaterThanOrEqual(2))
})

it('displays interrupted results and permits a new test', async () => {
  const interrupted = {
    ...result,
    status: 'interrupted',
    error: 'The test was interrupted; start a new test',
    svg: undefined,
    output: undefined,
  }
  vi.spyOn(api, 'get').mockImplementation(async (path) => ({
    data: {
      success: true,
      data: intelligenceResponse(path, interrupted, {
        items: [interrupted],
        next_before: '',
      }),
    },
  }))
  renderDialog()
  expect(await screen.findByRole('alert')).toHaveTextContent(
    'The test was interrupted'
  )
  expect(screen.getByRole('button', { name: 'Start test' })).toBeEnabled()
})

it('opens intelligence testing from each channel row and hides the action without operate permission', async () => {
  vi.spyOn(api, 'get').mockImplementation(async (path) => ({
    data: {
      success: true,
      data: String(path).includes('/intelligence-')
        ? intelligenceResponse(path, result, { items: [], next_before: '' })
        : [],
    },
  }))
  useAuthStore.setState({
    auth: {
      ...originalAuth,
      user: {
        id: 1,
        username: 'admin',
        display_name: 'admin',
        role: ROLE.SUPER_ADMIN,
      },
    },
  })
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  clients.push(client)
  const view = render(
    <QueryClientProvider client={client}>
      <ChannelsProvider>
        <DataTableRowActions row={{ original: channel } as Row<Channel>} />
        <ChannelsDialogs />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  await userEvent.click(
    screen.getByRole('button', { name: 'Intelligence test' })
  )
  expect(
    await screen.findByRole('dialog', {
      name: 'Intelligence test · Drawing provider',
    })
  ).toBeInTheDocument()
  view.unmount()
  useAuthStore.setState({
    auth: {
      ...originalAuth,
      user: {
        id: 2,
        username: 'reader',
        display_name: 'reader',
        role: ROLE.ADMIN,
      },
    },
  })
  render(
    <QueryClientProvider client={client}>
      <ChannelsProvider>
        <DataTableRowActions row={{ original: channel } as Row<Channel>} />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  expect(
    screen.queryByRole('button', { name: 'Intelligence test' })
  ).not.toBeInTheDocument()
})

it.each([1, 29, 10081])(
  'creates a schedule with interval %i without the former range limits',
  async (minutes) => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: {
        success: true,
        data: { items: [], scheduler_enabled: true, next_before: '' },
      },
    })
    const put = vi
      .spyOn(api, 'put')
      .mockResolvedValue({ data: { success: true, data: {} } })
    const user = userEvent.setup()
    renderDialog()
    const add = await screen.findByRole('button', {
      name: 'Add monitoring rule',
    })
    await waitFor(() => expect(add).toBeEnabled())
    await user.click(screen.getByLabelText('Model', { exact: true }))
    await user.click(await screen.findByRole('option', { name: 'model-b' }))
    const interval = screen.getByLabelText('Interval in minutes')
    await user.clear(interval)
    await user.type(interval, '0')
    expect(add).toBeDisabled()
    await user.clear(interval)
    await user.type(interval, String(minutes))
    await user.click(add)
    await waitFor(() =>
      expect(put).toHaveBeenCalledWith(
        '/api/channel/42/intelligence-schedules',
        {
          id: '',
          model: 'model-b',
          reasoning_effort: 'medium',
          endpoint: 'openai-response',
          enabled: false,
          interval_minutes: minutes,
          timeout_seconds: 180,
          failure_threshold: 0,
          history_limit: 100,
        }
      )
    )
  }
)

it('restores a saved rule model and effort when editing its schedule', async () => {
  const rule = {
    id: 'rule-a',
    model: 'model-b',
    reasoning_effort: 'high',
    endpoint: 'openai-response',
    enabled: true,
    interval_minutes: 60,
    timeout_seconds: 90,
    failure_threshold: 2,
    history_limit: 50,
    consecutive_failures: 0,
    next_run_at: 0,
    last_run_at: 0,
  }
  vi.spyOn(api, 'get').mockImplementation(async (path) => ({
    data: {
      success: true,
      data: String(path).includes('intelligence-schedules')
        ? { items: [rule], scheduler_enabled: true }
        : { items: [], next_before: '' },
    },
  }))
  const put = vi
    .spyOn(api, 'put')
    .mockResolvedValue({ data: { success: true, data: rule } })
  const user = userEvent.setup()
  renderDialog()
  await user.click(await screen.findByRole('button', { name: 'Edit' }))
  await user.click(screen.getByRole('button', { name: 'Save monitoring rule' }))
  await waitFor(() =>
    expect(put).toHaveBeenCalledWith(
      '/api/channel/42/intelligence-schedules',
      expect.objectContaining({
        id: 'rule-a',
        model: 'model-b',
        reasoning_effort: 'high',
        endpoint: 'openai-response',
        enabled: true,
        interval_minutes: 60,
      })
    )
  )
})

it('shows drawings from multiple history entries without selecting them individually', async () => {
  const older = {
    ...result,
    id: '1699999999000-00000000000000000000000000000002',
    model: 'model-b',
    started_at: 1699999999000,
    source: 'scheduled',
  }
  vi.spyOn(api, 'get').mockImplementation(async (path) => {
    let data: object = {
      items: [result, older].map((item) => ({
        ...item,
        svg: undefined,
        output: undefined,
      })),
      next_before: '',
    }
    if (String(path).includes('intelligence-schedules')) {
      data = { items: [], scheduler_enabled: true }
    } else if (String(path).endsWith(result.id)) {
      data = result
    } else if (String(path).endsWith(older.id)) {
      data = older
    }
    return { data: { success: true, data } }
  })
  renderDialog()
  await waitFor(() =>
    expect(
      screen.getAllByRole('img', { name: 'Pelican bicycle SVG drawing' })
    ).toHaveLength(2)
  )
  expect(
    screen.getAllByRole('button', { name: 'Enlarge preview' })
  ).toHaveLength(2)
  expect(screen.getByText(/^Scheduled ·/)).toBeInTheDocument()
  expect(
    screen.queryByRole('button', { pressed: true })
  ).not.toBeInTheDocument()
})

it('keeps other drawings visible when one history entry fails and can retry that entry', async () => {
  const older = {
    ...result,
    id: '1699999999000-00000000000000000000000000000002',
    model: 'model-b',
  }
  let failOlder = true
  vi.spyOn(api, 'get').mockImplementation(async (path) => {
    let data: object = {
      items: [result, older].map((item) => ({
        ...item,
        svg: undefined,
        output: undefined,
      })),
      next_before: '',
    }
    if (String(path).includes('intelligence-schedules')) {
      data = { items: [], scheduler_enabled: true }
    } else if (String(path).endsWith(result.id)) {
      data = result
    } else if (String(path).endsWith(older.id)) {
      if (failOlder) {
        throw new Error('Entry unavailable')
      }
      data = older
    }
    return { data: { success: true, data } }
  })
  renderDialog()
  expect(
    await screen.findByRole('img', { name: 'Pelican bicycle SVG drawing' })
  ).toBeInTheDocument()
  const retry = await screen.findByRole('button', { name: 'Retry' })
  failOlder = false
  await userEvent.click(retry)
  await waitFor(() =>
    expect(
      screen.getAllByRole('img', { name: 'Pelican bicycle SVG drawing' })
    ).toHaveLength(2)
  )
})

it.each([
  ['response_too_large', 'The upstream response exceeds the test size limit'],
  [
    'response_read_failed',
    'The upstream response could not be read completely',
  ],
])('explains intelligence failure %s', async (error, message) => {
  const failed = {
    ...result,
    status: 'failed',
    error,
    svg: undefined,
    output: undefined,
  }
  vi.spyOn(api, 'get').mockImplementation(async (path) => ({
    data: {
      success: true,
      data: intelligenceResponse(path, failed, {
        items: [failed],
        next_before: '',
      }),
    },
  }))
  renderDialog()
  expect(await screen.findByRole('alert')).toHaveTextContent(message)
})
