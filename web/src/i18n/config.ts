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
import i18n from 'i18next'
import LanguageDetector from 'i18next-browser-languagedetector'
import { initReactI18next } from 'react-i18next'

import { convertDetectedLanguage } from './languages'
import en from './locales/en.json'
import zhCN from './locales/zh.json'

/**
 * Only the fallback and the primary audience ship inside the entry chunk.
 * The remaining languages are separate chunks fetched the first time one is
 * selected: seven locale files inline cost 4.6 MB of JavaScript (0.83 MB
 * brotli) on the entry chunk, and a visitor never needs more than one.
 *
 * `en` and `zhCN` stay bundled so neither audience pays a round trip — or sees
 * a flash of the wrong language — before the first paint.
 */
const LAZY_LOCALES: Record<
  string,
  () => Promise<{ default: Record<string, Record<string, string>> }>
> = {
  fr: () => import('./locales/fr.json'),
  ja: () => import('./locales/ja.json'),
  ru: () => import('./locales/ru.json'),
  vi: () => import('./locales/vi.json'),
  zhTW: () => import('./locales/zh-TW.json'),
}

const lazyLocaleBackend = {
  type: 'backend' as const,
  init() {
    // No configuration: the loaders are a static map.
  },
  read(
    language: string,
    namespace: string,
    callback: (error: Error | null, data: unknown) => void
  ) {
    const load = LAZY_LOCALES[language]
    if (!load) {
      callback(null, {})
      return
    }
    void (async () => {
      try {
        const bundle = (await load()).default
        callback(null, bundle[namespace] ?? bundle)
      } catch (error) {
        callback(
          error instanceof Error ? error : new Error(String(error)),
          false as never
        )
      }
    })()
  },
}

const resources = { en, zhCN }

i18n
  .use(LanguageDetector)
  .use(lazyLocaleBackend)
  .use(initReactI18next)
  .init({
    resources,
    // Bundled `en`/`zhCN` coexist with backend-loaded languages; without this
    // i18next treats `resources` as complete and never calls the backend.
    partialBundledLanguages: true,
    fallbackLng: 'en',
    supportedLngs: ['en', 'zhCN', 'fr', 'ru', 'ja', 'vi', 'zhTW'],
    load: 'currentOnly',
    nsSeparator: false, // Allow literal colons in keys (e.g., URLs, labels)
    debug: import.meta.env.DEV,
    interpolation: {
      escapeValue: false, // not needed for react as it escapes by default
    },
    detection: {
      order: ['localStorage', 'navigator'],
      caches: ['localStorage'],
      // Browsers report `zh-CN`/`zh-TW`/`zh`; map them onto our `zhCN`/`zhTW`
      // codes (non-Chinese codes pass through for normal supportedLngs matching).
      convertDetectedLanguage,
    },
  })

export { resources }
export default i18n
