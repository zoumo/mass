import { defineConfig } from '@playwright/test'
import { main } from './tests/endpoints.mjs'

export default defineConfig({
 testDir: './tests', fullyParallel: false, workers: 1, timeout: 30000,
 reporter: process.env.PLAYWRIGHT_JSON_OUTPUT_FILE ? [['line'], ['json']] : undefined,
 use: { baseURL: main, browserName: 'chromium', channel: process.env.MASS_PLAYWRIGHT_CHROMIUM === '1' ? 'chromium' : 'chrome', trace: 'retain-on-failure' },
})
