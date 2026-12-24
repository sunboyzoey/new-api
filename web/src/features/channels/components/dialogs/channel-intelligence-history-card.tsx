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
import { useQuery } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'

import { CopyButton } from '@/components/copy-button'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import {
  DrawingCard,
  drawingPreviewClass,
} from '@/features/pelican-monitor/drawing-card'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber } from '@/lib/format'

import {
  getIntelligenceResult,
  type IntelligenceResult,
} from '../../intelligence-api'

export function ChannelIntelligenceHistoryCard(props: {
  channelId: number
  item: IntelligenceResult
}) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const detail = useQuery({
    queryKey: ['channel-intelligence-result', props.channelId, props.item.id],
    queryFn: ({ signal }) =>
      getIntelligenceResult(props.channelId, props.item.id, signal),
    staleTime: props.item.status === 'running' ? 0 : 60000,
    refetchInterval: (query) =>
      query.state.data?.status === 'running' ? 2500 : false,
  })
  const result = detail.data || props.item
  const statuses: Record<IntelligenceResult['status'], string> = {
    running: t('Running'),
    pending_review: t('Ready for visual review'),
    failed: t('Failed'),
    interrupted: t('Interrupted'),
  }
  const errors: Record<string, string> = {
    invalid_html: t(
      'The response did not contain a complete valid HTML drawing'
    ),
    unsafe_html: t('The HTML drawing contains unsupported or unsafe content'),
    missing_animation: t('The drawing is missing the requested animation'),
    output_too_large: t('The drawing exceeds the output limit'),
    response_too_large: t('The upstream response exceeds the test size limit'),
    response_read_failed: t(
      'The upstream response could not be read completely'
    ),
    truncated_output: t('The model output was truncated'),
    invalid_response: t('Invalid response'),
    'Test timed out': t('Test timed out'),
    'Internal test error': t('Internal test error'),
    'Upstream test failed': t('Upstream test failed'),
    'The test was interrupted; start a new test': t(
      'The test was interrupted; start a new test'
    ),
    'The output contained sensitive credentials and was discarded': t(
      'The output contained sensitive credentials and was discarded'
    ),
  }

  return (
    <DrawingCard
      model={result.model}
      group={result.channel_name}
      timestamp={result.started_at}
      status={
        result.source === 'scheduled'
          ? `${t('Scheduled')} · ${statuses[result.status]}`
          : statuses[result.status]
      }
      preview={
        result.svg ? (
          <img
            className={drawingPreviewClass}
            loading='lazy'
            alt={t('Pelican bicycle SVG drawing')}
            src={`data:image/svg+xml;charset=utf-8,${encodeURIComponent(result.svg)}`}
          />
        ) : undefined
      }
    >
      <div className='space-y-2 text-sm'>
        {detail.isPending && <LoadingState />}
        {detail.isError && (
          <ErrorState
            onRetry={() => {
              void detail.refetch()
            }}
          />
        )}
        <p>
          {result.upstream_model || result.model} · {result.endpoint} ·{' '}
          {result.reasoning_effort || t('Model default')}
        </p>
        <p>
          {t('Duration')}:{' '}
          {formatNumber((result.duration_ms || 0) / 1000, locale)}{' '}
          {t('seconds')}
        </p>
        {result.status === 'running' && (
          <LoadingState
            message={t('The test continues if you close this dialog')}
          />
        )}
        {result.error && (
          <p role='alert' className='text-destructive break-words'>
            {errors[result.error] ||
              (result.error.startsWith('Upstream test failed: ')
                ? `${t('Upstream test failed')}: ${result.error.slice('Upstream test failed: '.length)}`
                : t('Failed'))}
          </p>
        )}
        {result.output && (
          <details>
            <summary className='cursor-pointer'>{t('Original output')}</summary>
            <CopyButton value={result.output} />
            <pre className='max-h-80 overflow-auto break-words whitespace-pre-wrap'>
              {result.output}
            </pre>
          </details>
        )}
      </div>
    </DrawingCard>
  )
}
