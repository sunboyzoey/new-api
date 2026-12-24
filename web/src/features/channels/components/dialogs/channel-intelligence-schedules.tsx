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

import { ConfirmDialog } from '@/components/confirm-dialog'
import { EmptyState } from '@/components/empty-state'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber, formatTimestampToDate } from '@/lib/format'
import { handleServerError } from '@/lib/handle-server-error'

import {
  deleteIntelligenceSchedule,
  getIntelligenceSchedules,
  saveIntelligenceSchedule,
  startIntelligenceTest,
  type IntelligenceOptions,
  type IntelligenceResult,
  type IntelligenceSchedule,
} from '../../intelligence-api'

export function ChannelIntelligenceSchedules(props: {
  channelId: number
  options: IntelligenceOptions
  onOptions: (options: IntelligenceOptions) => void
  onResult: (result: IntelligenceResult) => void
}) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const client = useQueryClient()
  const [editing, setEditing] = useState('')
  const [enabled, setEnabled] = useState(false)
  const [interval, setInterval] = useState(360)
  const [timeout, setTimeout] = useState(180)
  const [threshold, setThreshold] = useState(0)
  const [retention, setRetention] = useState(100)
  const [deleting, setDeleting] = useState<IntelligenceSchedule | null>(null)
  const key = ['channel-intelligence-schedules', props.channelId]
  const query = useQuery({
    queryKey: key,
    queryFn: ({ signal }) => getIntelligenceSchedules(props.channelId, signal),
    refetchInterval: 30000,
  })
  const save = useMutation({
    mutationFn: () =>
      saveIntelligenceSchedule(props.channelId, {
        ...props.options,
        id: editing,
        enabled,
        interval_minutes: interval,
        timeout_seconds: timeout,
        failure_threshold: threshold,
        history_limit: retention,
      }),
    onSuccess: () => {
      setEditing('')
      setEnabled(false)
      void client.invalidateQueries({ queryKey: key })
    },
    onError: (error) => handleServerError(error),
  })
  const remove = useMutation({
    mutationFn: (id: string) => deleteIntelligenceSchedule(props.channelId, id),
    onSuccess: () => {
      setDeleting(null)
      setEditing('')
      void client.invalidateQueries({ queryKey: key })
    },
    onError: (error) => handleServerError(error),
  })
  const run = useMutation({
    mutationFn: (rule: IntelligenceSchedule) =>
      startIntelligenceTest(props.channelId, {
        model: rule.model,
        reasoning_effort: rule.reasoning_effort,
        endpoint: rule.endpoint,
      }),
    onSuccess: props.onResult,
    onError: (error) => handleServerError(error),
  })
  const valid =
    Number.isSafeInteger(interval) &&
    interval >= 1 &&
    Number.isInteger(timeout) &&
    timeout >= 30 &&
    timeout <= 180 &&
    Number.isInteger(threshold) &&
    threshold >= 0 &&
    threshold <= 20 &&
    Number.isInteger(retention) &&
    retention >= 10 &&
    retention <= 1000
  const pauses: Record<string, string> = {
    'Channel unavailable or disabled': t('Channel unavailable or disabled'),
    'Model or monitoring configuration unavailable': t(
      'Model or monitoring configuration unavailable'
    ),
    'Monitoring owner unavailable': t('Monitoring owner unavailable'),
  }

  return (
    <section
      className='space-y-3 rounded-md border p-3'
      aria-label={t('Scheduled monitoring')}
    >
      <h3 className='font-medium'>{t('Scheduled monitoring')}</h3>
      <p className='text-muted-foreground text-xs'>
        {t(
          'Rules use the model and reasoning level selected above. Configure one monitoring server in multi-node deployments. Missed runs are skipped after restart.'
        )}
      </p>
      {query.isPending && <LoadingState />}
      {query.isError && (
        <ErrorState
          onRetry={() => {
            void query.refetch()
          }}
        />
      )}
      {query.data?.scheduler_enabled === false && (
        <p role='alert'>{t('The scheduler is disabled on this server')}</p>
      )}
      <div className='flex items-center gap-2'>
        <Switch
          id='intelligence-schedule-enabled'
          checked={enabled}
          onCheckedChange={setEnabled}
        />
        <Label htmlFor='intelligence-schedule-enabled'>
          {t('Enable scheduled monitoring')}
        </Label>
      </div>
      <div className='grid gap-3 sm:grid-cols-2'>
        <div className='space-y-1'>
          <Label htmlFor='intelligence-interval'>
            {t('Interval in minutes')}
          </Label>
          <Input
            id='intelligence-interval'
            type='number'
            min={1}
            step={1}
            value={Number.isNaN(interval) ? '' : interval}
            onChange={(event) => setInterval(event.target.valueAsNumber)}
          />
        </div>
        <div className='space-y-1'>
          <Label htmlFor='intelligence-timeout'>
            {t('Timeout in seconds')}
          </Label>
          <Input
            id='intelligence-timeout'
            type='number'
            min={30}
            max={180}
            step={1}
            value={Number.isNaN(timeout) ? '' : timeout}
            onChange={(event) => setTimeout(event.target.valueAsNumber)}
          />
        </div>
        <div className='space-y-1'>
          <Label htmlFor='intelligence-failures'>
            {t('Consecutive failures before alert (0 disables)')}
          </Label>
          <Input
            id='intelligence-failures'
            type='number'
            min={0}
            max={20}
            step={1}
            value={Number.isNaN(threshold) ? '' : threshold}
            onChange={(event) => setThreshold(event.target.valueAsNumber)}
          />
        </div>
        <div className='space-y-1'>
          <Label htmlFor='intelligence-retention'>
            {t('Scheduled results to keep per rule')}
          </Label>
          <Input
            id='intelligence-retention'
            type='number'
            min={10}
            max={1000}
            step={1}
            value={Number.isNaN(retention) ? '' : retention}
            onChange={(event) => setRetention(event.target.valueAsNumber)}
          />
        </div>
      </div>
      <p className='text-muted-foreground text-xs'>
        {t(
          'Alerts use the root administrator notification settings. Manual results are not removed by scheduled retention.'
        )}
      </p>
      <div className='flex gap-2'>
        <Button
          variant='outline'
          disabled={
            !props.options.model ||
            !valid ||
            save.isPending ||
            query.isPending ||
            query.isError
          }
          onClick={() => save.mutate()}
        >
          {editing ? t('Save monitoring rule') : t('Add monitoring rule')}
        </Button>
        {editing && (
          <Button
            variant='ghost'
            onClick={() => {
              setEditing('')
              setEnabled(false)
            }}
          >
            {t('Cancel')}
          </Button>
        )}
      </div>
      {query.data?.items.length === 0 && (
        <EmptyState className='min-h-24' title={t('No monitoring rules')} />
      )}
      {query.data?.items.map((rule) => (
        <div key={rule.id} className='space-y-2 rounded-md border p-3 text-sm'>
          <p className='break-words'>
            {rule.model} · {rule.reasoning_effort || t('Model default')} ·{' '}
            {rule.endpoint}
          </p>
          <p>
            {rule.enabled ? t('Enabled') : t('Disabled')} ·{' '}
            {formatNumber(rule.interval_minutes, locale)} {t('minutes')} ·{' '}
            {t('Consecutive failures')}:{' '}
            {formatNumber(rule.consecutive_failures, locale)}
          </p>
          <p>
            {t('Next run')}: {formatTimestampToDate(rule.next_run_at)} ·{' '}
            {t('Last run')}: {formatTimestampToDate(rule.last_run_at / 1000)}
          </p>
          {rule.pause_reason && (
            <p role='alert'>{pauses[rule.pause_reason] || t('Failed')}</p>
          )}
          <div className='flex flex-wrap gap-2'>
            <Button
              size='sm'
              variant='outline'
              onClick={() => {
                props.onOptions({
                  model: rule.model,
                  reasoning_effort: rule.reasoning_effort,
                  endpoint: rule.endpoint,
                })
                setEditing(rule.id)
                setEnabled(rule.enabled)
                setInterval(rule.interval_minutes)
                setTimeout(rule.timeout_seconds)
                setThreshold(rule.failure_threshold)
                setRetention(rule.history_limit)
              }}
            >
              {t('Edit')}
            </Button>
            <Button
              size='sm'
              variant='outline'
              disabled={run.isPending}
              onClick={() => run.mutate(rule)}
            >
              {t('Run now')}
            </Button>
            <Button
              size='sm'
              variant='outline'
              onClick={() => setDeleting(rule)}
            >
              {t('Delete')}
            </Button>
          </div>
        </div>
      ))}
      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(open) => {
          if (!open) setDeleting(null)
        }}
        title={t('Delete monitoring rule')}
        desc={t(
          'Existing test history will remain available. A running test may still finish.'
        )}
        handleConfirm={() => {
          if (deleting) remove.mutate(deleting.id)
        }}
        isLoading={remove.isPending}
        destructive
      />
    </section>
  )
}
