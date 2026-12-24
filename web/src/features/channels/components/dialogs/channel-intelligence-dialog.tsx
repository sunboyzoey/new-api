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
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { Dialog } from '@/components/dialog'
import { EmptyState } from '@/components/empty-state'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Button } from '@/components/ui/button'
import { Combobox } from '@/components/ui/combobox'
import { Label } from '@/components/ui/label'
import { PelicanResultGrid } from '@/features/pelican-monitor/group-history'
import { handleServerError } from '@/lib/handle-server-error'

import {
  getIntelligenceHistory,
  startIntelligenceTest,
  type IntelligenceResult,
} from '../../intelligence-api'
import type { Channel } from '../../types'
import { ChannelIntelligenceHistoryCard } from './channel-intelligence-history-card'
import { ChannelIntelligenceSchedules } from './channel-intelligence-schedules'

export function ChannelIntelligenceDialog(props: {
  channel: Channel
  onClose: () => void
}) {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const models = props.channel.models
    .split(',')
    .map((model) => model.trim())
    .filter(Boolean)
  let defaultModel = props.channel.test_model || ''
  if (!models.includes(defaultModel)) {
    defaultModel = models[0] || ''
  }
  if (models.includes('gpt-6.1-sol')) {
    defaultModel = 'gpt-6.1-sol'
  }
  const [model, setModel] = useState(defaultModel)
  const [effort, setEffort] = useState('medium')
  const [endpoint, setEndpoint] = useState('openai-response')
  const [before, setBefore] = useState('')
  const historyKey = ['channel-intelligence-history', props.channel.id, before]
  const history = useQuery({
    queryKey: historyKey,
    queryFn: ({ signal }) =>
      getIntelligenceHistory(props.channel.id, before, signal),
    refetchInterval: (query) =>
      query.state.data?.items.some((item) => item.status === 'running')
        ? 2500
        : false,
  })
  const start = useMutation({
    mutationFn: () =>
      startIntelligenceTest(props.channel.id, {
        model,
        reasoning_effort: effort,
        endpoint,
      }),
    onSuccess: handleTestStarted,
    onError: (error) => handleServerError(error),
  })
  const running = history.data?.items.some((item) => item.status === 'running')

  function handleTestStarted(result: IntelligenceResult) {
    setBefore('')
    queryClient.setQueryData(
      ['channel-intelligence-result', props.channel.id, result.id],
      result
    )
    queryClient.setQueryData<
      Awaited<ReturnType<typeof getIntelligenceHistory>>
    >(['channel-intelligence-history', props.channel.id, ''], (previous) => ({
      items: [
        result,
        ...(previous?.items.filter((item) => item.id !== result.id) || []),
      ].slice(0, 20),
      next_before: previous?.next_before || '',
    }))
    void queryClient.invalidateQueries({
      queryKey: ['channel-intelligence-history', props.channel.id],
    })
  }

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) props.onClose()
      }}
      title={`${t('Intelligence test')} · ${props.channel.name}`}
      contentClassName='sm:max-w-4xl'
    >
      <div className='space-y-4'>
        <p className='text-muted-foreground text-sm'>
          {t(
            'Generate an animated pelican riding a bicycle. Results are saved on this server. This uses upstream credits; visual quality does not prove model identity.'
          )}
        </p>
        <div className='grid gap-3 sm:grid-cols-3'>
          <div className='space-y-2'>
            <Label htmlFor='intelligence-model'>{t('Model')}</Label>
            <Combobox
              id='intelligence-model'
              options={models.map((value) => ({ value, label: value }))}
              value={model}
              onValueChange={(value) => setModel(value || '')}
            />
          </div>
          <div className='space-y-2'>
            <Label htmlFor='intelligence-effort'>{t('Reasoning effort')}</Label>
            <Combobox
              id='intelligence-effort'
              value={effort}
              onValueChange={(value) => setEffort(value || '')}
              options={[
                { value: '', label: t('Model default') },
                ...[
                  'none',
                  'minimal',
                  'low',
                  'medium',
                  'high',
                  'xhigh',
                  'max',
                ].map((value) => ({ value, label: value })),
              ]}
            />
          </div>
          <div className='space-y-2'>
            <Label htmlFor='intelligence-endpoint'>{t('Endpoint')}</Label>
            <Combobox
              id='intelligence-endpoint'
              value={endpoint}
              onValueChange={(value) => setEndpoint(value || 'auto')}
              options={[
                { value: 'auto', label: t('Auto detect (default)') },
                { value: 'openai', label: 'Chat Completions' },
                { value: 'openai-response', label: 'Responses' },
              ]}
            />
          </div>
        </div>
        <p className='text-muted-foreground text-xs'>
          {t(
            'Unsupported reasoning levels return an error. Channel parameter overrides still apply.'
          )}
        </p>
        <Button
          disabled={!model || start.isPending || !!running}
          onClick={() => start.mutate()}
        >
          {start.isPending ? t('Submitting...') : t('Start test')}
        </Button>
        <ChannelIntelligenceSchedules
          onOptions={(options) => {
            setModel(options.model)
            setEffort(options.reasoning_effort)
            setEndpoint(options.endpoint)
          }}
          channelId={props.channel.id}
          options={{ model, reasoning_effort: effort, endpoint }}
          onResult={handleTestStarted}
        />
        <h3 className='font-medium'>{t('Test history')}</h3>
        {history.isPending && <LoadingState />}
        {history.isError && (
          <ErrorState
            onRetry={() => {
              void history.refetch()
            }}
          />
        )}
        {history.data?.items.length === 0 && (
          <EmptyState title={t('No test history yet')} />
        )}
        <PelicanResultGrid>
          {history.data?.items.map((item) => (
            <ChannelIntelligenceHistoryCard
              key={item.id}
              channelId={props.channel.id}
              item={item}
            />
          ))}
        </PelicanResultGrid>
        <div className='flex gap-2'>
          {before && (
            <Button
              variant='outline'
              onClick={() => {
                setBefore('')
              }}
            >
              {t('Latest results')}
            </Button>
          )}
          {history.data?.next_before && (
            <Button
              variant='outline'
              onClick={() => {
                setBefore(history.data.next_before)
              }}
            >
              {t('Older results')}
            </Button>
          )}
        </div>
      </div>
    </Dialog>
  )
}
