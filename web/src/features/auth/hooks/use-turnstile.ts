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
import i18next from 'i18next'
import { useCallback, useState } from 'react'
import { toast } from 'sonner'

import { useStatus } from '@/hooks/use-status'
import { getBotProtectionFromStatus } from '@/lib/bot-protection'

export type { BotProtectionProvider } from '@/lib/bot-protection'

/** Manage a single-use Turnstile or Cap.js challenge across auth requests. */
export function useTurnstile() {
  const { status } = useStatus()
  const { enabled, provider, turnstileSiteKey, capApiEndpoint } =
    getBotProtectionFromStatus({ ...status?.data, ...status })
  const configured = provider === 'capjs' ? capApiEndpoint : turnstileSiteKey
  const config = `${provider}:${configured}`
  const [challenge, setChallenge] = useState({ config, key: 0, token: '' })
  const [widgetReady, setWidgetReady] = useState(false)
  const turnstileWidgetKey = challenge.key
  const resetChallenge = () => {
    setChallenge({ config, key: turnstileWidgetKey + 1, token: '' })
    setWidgetReady(false)
  }
  if (challenge.config !== config) resetChallenge()

  // A removed widget can still deliver a late verification or expiry callback.
  const onVerify = useCallback(
    (token: string) => {
      setChallenge((current) =>
        current.key === turnstileWidgetKey ? { ...current, token } : current
      )
    },
    [turnstileWidgetKey]
  )
  const onExpire = useCallback(() => onVerify(''), [onVerify])
  const onReady = useCallback(() => setWidgetReady(true), [])
  const turnstileReady = !enabled || Boolean(configured && challenge.token)

  // Siteverify can consume the token even when the operation that follows fails.
  const consumeTurnstileToken = (): string | null => {
    if (!enabled) return ''
    if (!turnstileReady) {
      toast.info(
        i18next.t(
          widgetReady
            ? 'Please complete the human verification before continuing.'
            : 'Please wait a moment, human check is initializing...'
        )
      )
      return null
    }
    resetChallenge()
    return challenge.token
  }

  return {
    isTurnstileEnabled: enabled,
    turnstileReady,
    turnstileWidgetKey,
    turnstileProps: {
      provider,
      turnstileSiteKey,
      capApiEndpoint,
      onVerify,
      onExpire,
      onReady,
    },
    consumeTurnstileToken,
  }
}
