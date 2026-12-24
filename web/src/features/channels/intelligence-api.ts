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
import { api } from '@/lib/api'
import { requireServerSuccess } from '@/lib/server-error-message'

export type IntelligenceResult = {
  source?: 'manual' | 'scheduled'
  rule_id?: string
  scheduled_at?: number
  id: string
  channel_id: number
  channel_name: string
  model: string
  upstream_model?: string
  reasoning_effort: string
  endpoint: string
  template_version: string
  started_at: number
  finished_at?: number
  duration_ms?: number
  status: 'running' | 'pending_review' | 'failed' | 'interrupted'
  error?: string
  output?: string
  svg?: string
}

export type IntelligenceSchedule = IntelligenceOptions & {
  id: string
  channel_id: number
  enabled: boolean
  interval_minutes: number
  timeout_seconds: number
  failure_threshold: number
  history_limit: number
  next_run_at: number
  last_run_at: number
  last_result_id?: string
  last_status?: string
  consecutive_failures: number
  pause_reason?: string
}

export async function getIntelligenceSchedules(
  channelId: number,
  signal?: AbortSignal
): Promise<{ items: IntelligenceSchedule[]; scheduler_enabled: boolean }> {
  return requireServerSuccess(
    (
      await api.get(`/api/channel/${channelId}/intelligence-schedules`, {
        signal,
      })
    ).data
  ).data
}

export async function saveIntelligenceSchedule(
  channelId: number,
  rule: Partial<IntelligenceSchedule>
): Promise<IntelligenceSchedule> {
  return requireServerSuccess(
    (await api.put(`/api/channel/${channelId}/intelligence-schedules`, rule))
      .data
  ).data
}

export async function deleteIntelligenceSchedule(
  channelId: number,
  id: string
): Promise<void> {
  requireServerSuccess(
    (await api.delete(`/api/channel/${channelId}/intelligence-schedules/${id}`))
      .data
  )
}

export type IntelligenceOptions = {
  model: string
  reasoning_effort: string
  endpoint: string
}

export async function startIntelligenceTest(
  channelId: number,
  options: IntelligenceOptions
): Promise<IntelligenceResult> {
  const response = await api.post(
    `/api/channel/${channelId}/intelligence-tests`,
    options
  )
  return requireServerSuccess(response.data).data
}

export async function getIntelligenceHistory(
  channelId: number,
  before: string,
  signal?: AbortSignal
): Promise<{ items: IntelligenceResult[]; next_before: string }> {
  const response = await api.get(
    `/api/channel/${channelId}/intelligence-tests`,
    { params: { before }, signal }
  )
  return requireServerSuccess(response.data).data
}

export async function getIntelligenceResult(
  channelId: number,
  id: string,
  signal?: AbortSignal
): Promise<IntelligenceResult> {
  const response = await api.get(
    `/api/channel/${channelId}/intelligence-tests/${id}`,
    { signal }
  )
  return requireServerSuccess(response.data).data
}
