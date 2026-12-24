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
import { ZoomIn } from 'lucide-react'
import { useRef, type ReactElement, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'

import { Dialog } from '@/components/dialog'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { toIntlLocale } from '@/i18n/languages'

export const drawingPreviewClass =
  'block aspect-4/3 w-full rounded-md border bg-white object-contain'

export function DrawingCard(props: {
  model: string
  group: string
  timestamp: number
  status: ReactNode
  preview?: ReactElement
  children?: ReactNode
}) {
  const { t, i18n } = useTranslation()
  const titleRef = useRef<HTMLSpanElement>(null)
  const date = new Date(props.timestamp)
  return (
    <Card size='sm' className='min-w-0'>
      <CardHeader>
        <CardTitle className='wrap-anywhere'>{props.model}</CardTitle>
        <div className='text-muted-foreground flex flex-wrap gap-x-2 text-xs'>
          <span className='wrap-anywhere'>{props.group}</span>
          <time dateTime={date.toISOString()}>
            {date.toLocaleString(
              toIntlLocale(i18n.resolvedLanguage || i18n.language)
            )}
          </time>
        </div>
        <div className='flex flex-wrap items-center gap-2'>{props.status}</div>
      </CardHeader>
      <CardContent className='mt-auto space-y-2'>
        {props.children}
        {props.preview && (
          <div className='relative'>
            {props.preview}
            <Dialog
              initialFocus={titleRef}
              title={
                <span ref={titleRef} tabIndex={-1}>
                  {props.model}
                </span>
              }
              contentClassName='sm:max-w-5xl'
              titleClassName='pr-8 wrap-anywhere'
              bodyClassName='[&>img]:max-h-[75dvh] [&>iframe]:max-h-[75dvh]'
              trigger={
                <Button
                  type='button'
                  variant='ghost'
                  className='absolute inset-0 size-full cursor-zoom-in items-end justify-end p-2 hover:bg-transparent dark:hover:bg-transparent'
                >
                  <span className='bg-background text-foreground flex items-center gap-1 rounded-md border px-2 py-1 text-xs shadow-sm'>
                    <ZoomIn aria-hidden='true' />
                    {t('Enlarge preview')}
                  </span>
                </Button>
              }
            >
              {props.preview}
            </Dialog>
          </div>
        )}
      </CardContent>
    </Card>
  )
}
