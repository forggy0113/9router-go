/**
 * The auto-ping schedule editor: before this existed the schedule could only be
 * written by PUTting a raw settings blob, so the dashboard offered a "on reset"
 * switch and no way to configure the anchored schedule the scheduler actually
 * reads (internal/schedule/scheduler.go iterates cfg.Schedules).
 *
 * The assertions are on what the operator sees and what reaches the server, not
 * on "the modal opened" — an opened modal that saves the wrong shape is the
 * failure this suite exists for.
 */

import { afterAll, beforeAll, describe, expect, test } from 'bun:test'
import type { Page } from '@playwright/test'

import { startDashboard, type Dashboard } from './harness'

const SLOW = 20_000

let app: Dashboard
let page: Page

/**
 * Sessions are cookies, so every authenticated call goes through Playwright's
 * request context (`page.request`) rather than a bare fetch — a bare fetch has
 * no session and the dashboard answers 401.
 */
async function seedClaudeConnection(page: Page, baseURL: string): Promise<void> {
  const res = await page.request.post(`${baseURL}/api/connections`, {
    data: {
      provider: 'claude',
      authType: 'oauth',
      name: 'e2e-claude',
      providerSpecificData: { authMethod: 'oauth' },
    },
  })
  if (!res.ok()) {
    throw new Error(`seed connection: ${res.status()} ${await res.text()}`)
  }
}

/** Reads one key of the settings blob through the logged-in session. */
async function readSettings(page: Page, baseURL: string): Promise<Record<string, unknown>> {
  const res = await page.request.get(`${baseURL}/api/settings`)
  if (!res.ok()) {
    throw new Error(`read settings: ${res.status()} ${await res.text()}`)
  }
  return (await res.json()) as Record<string, unknown>
}

/** Slots the modal previews, as one string. */
async function previewText(page: Page): Promise<string> {
  return (await page.locator('p:has-text("→")').first().innerText()).trim()
}

/**
 * Opens the reused ModelPickerModal from a rule row's "Ping model" button,
 * verifies it stays scoped to a single provider without Combos, optionally
 * filters via search, and selects a model pill.
 */
async function pickPingModel(
  page: Page,
  rowIndex: number,
  options: {
    pillIndex?: number
    modelValue?: string
    search?: string
    expectedProvider: string
    excludedProviders?: string[]
  }
): Promise<string> {
  const trigger = page.getByLabel('Ping model').nth(rowIndex)
  await trigger.click()
  const dialog = page.getByRole('dialog', { name: 'Select Ping Model' })
  await dialog.waitFor()
  expect(await dialog.getByText('Combos', { exact: true }).count()).toBe(0)
  await dialog.getByText(options.expectedProvider, { exact: true }).waitFor()
  for (const excluded of options.excludedProviders ?? ['SearXNG']) {
    expect(await dialog.getByText(excluded, { exact: true }).count()).toBe(0)
  }
  if (options.search) {
    await dialog.getByPlaceholder(/Search models/i).fill(options.search)
  }
  const target = options.modelValue
    ? dialog.locator(`button[value="${options.modelValue}"]`)
    : dialog.locator('button[value]').nth(options.pillIndex ?? 0)
  await target.waitFor()
  const value = await target.getAttribute('value')
  expect(value).toBeTruthy()
  await target.click()
  await dialog.waitFor({ state: 'hidden' })
  return value!
}

beforeAll(async () => {
  app = await startDashboard(20431)
  page = app.page
  await seedClaudeConnection(page, app.baseURL)
  await page.goto(`${app.baseURL}/dashboard/quota`)
}, SLOW)

afterAll(async () => {
  await app.stop()
})

describe('auto-ping schedule editor', () => {
  test(
    'the row offers a schedule control and opens the editor',
    async () => {
      // The quota tracker renders one card per connection, not a <tr>, so the
      // control is addressed by its accessible name. There is exactly one
      // connection in this fixture, so the name is unambiguous.
      await page.getByRole('button', { name: 'Configure auto-ping schedule' }).click()

      await page.getByRole('heading', { name: 'Auto-ping settings' }).waitFor()

      // Three modes, and the schedule one is not preselected for a connection
      // with neither half set — opening the editor must not silently enable a
      // schedule the operator never asked for.
      //
      // Each mode button carries its material icon as text ("block Off"), so
      // the names are matched as substrings rather than exactly.
      for (const label of [/Off$/, /On reset$/, /Schedule$/]) {
        await page.getByRole('button', { name: label }).waitFor()
      }
      await page.getByRole('button', { name: /Schedule$/ }).click()
    },
    SLOW
  )

  test(
    'the preview matches the values in the form',
    async () => {
      await page.getByLabel('Anchor time').fill('09:30')
      await page.getByLabel('Window (hours)').fill('5')
      await page.getByLabel('Pings per day').fill('3')

      expect(await previewText(page)).toBe('09:30 → 14:30 → 19:30')

      // A value the window cannot fit is refused rather than clamped on the way
      // out: the operator gets the bound, not a schedule quietly different from
      // the one they typed.
      await page.getByLabel('Pings per day').fill('9')
      await page.getByRole('button', { name: 'Save' }).waitFor()
      expect(await page.getByRole('button', { name: 'Save' }).isDisabled()).toBe(true)
    },
    SLOW
  )

  test(
    'saving writes both halves of the settings key',
    async () => {
      await page.getByLabel('Pings per day').fill('3')
      await page.getByRole('button', { name: 'Save' }).click()
      await page.getByRole('heading', { name: 'Auto-ping settings' }).waitFor({ state: 'hidden' })

      // The schedule half, read back from the server — the whole point of the
      // editor is that the value the scheduler reads is the one set here.
      const settings = await readSettings(page, app.baseURL)
      const claude = settings.claudeAutoPing as {
        connections?: Record<string, boolean>
        schedules?: Record<string, { enabled?: boolean; anchor?: string; slotsPerDay?: number }>
      }
      const entries = Object.entries(claude?.schedules ?? {})
      expect(entries.length).toBe(1)
      const [, schedule] = entries[0]
      expect(schedule.enabled).toBe(true)
      expect(schedule.anchor).toBe('09:30')
      expect(schedule.slotsPerDay).toBe(3)

      // The switch half must be false: "Schedule" means the anchored slots, and
      // leaving the reactive ping on would fire both.
      const switches = Object.values(claude?.connections ?? {})
      expect(switches).toEqual([false])
    },
    SLOW
  )

  test(
    'the row lights the schedule control once a schedule exists',
    async () => {
      const button = page.getByRole('button', { name: 'Configure auto-ping schedule' })
      // The modal closed before the reload, so the row has to reflect the
      // persisted half rather than local state.
      await page.reload()
      await button.waitFor()
      expect(await button.getAttribute('class')).toContain('text-primary')
    },
    SLOW
  )

  test(
    'settings must load before editing; retry restores the saved schedule',
    async () => {
      const edit = page.getByRole('button', { name: 'Configure auto-ping schedule' })
      const pending = Promise.withResolvers<void>()
      const release = Promise.withResolvers<void>()
      let reads = 0
      await page.route('**/api/settings', async route => {
        // The first read boots the dashboard; delay only the quota view's read.
        if (++reads !== 2) return route.continue()
        pending.resolve()
        await release.promise
        await route.fulfill({ status: 503, json: { error: 'Unavailable' } })
      })
      try {
        await page.reload()
        await pending.promise
        await edit.waitFor()
        const disabledWhileLoading = await edit.isDisabled()
        const failed = page.waitForResponse('**/api/settings')
        release.resolve()
        await failed
        expect(disabledWhileLoading).toBe(true)
        const alert = page.getByRole('alert').filter({ hasText: 'Could not load auto-ping settings' })
        await alert.waitFor()
        expect(await edit.isDisabled()).toBe(true)
        await alert.getByRole('button', { name: 'Retry' }).click()
        await edit.click()
        expect(await page.getByLabel('Anchor time').inputValue()).toBe('09:30')
        await page.getByRole('button', { name: 'Cancel' }).click()
      } finally {
        release.resolve()
        await page.unroute('**/api/settings')
      }
    },
    SLOW
  )

  test(
    'changing the ping model preserves a stored non-local schedule timezone',
    async () => {
      const settings = await readSettings(page, app.baseURL)
      const saved = settings.claudeAutoPing as { schedules: Record<string, { timezone: string }> }
      const [id, original] = Object.entries(saved.schedules)[0]
      const timezone = original.timezone === 'Asia/Tokyo' ? 'Europe/Paris' : 'Asia/Tokyo'
      const clear = await page.request.put(`${app.baseURL}/api/settings`, {
        data: { claudeAutoPing: { rules: { [id]: [] } } },
      })
      expect(clear.ok()).toBe(true)
      const res = await page.request.put(`${app.baseURL}/api/settings`, {
        data: { claudeAutoPing: { schedules: { [id]: { ...original, timezone } } } },
      })
      expect(res.ok()).toBe(true)
      await page.reload()
      await page.locator('button[aria-label="Configure auto-ping schedule"].text-primary').click()
      await page.getByText(`Daily slots (${timezone})`).waitFor()
      // Escape closes only the model picker, leaving Auto-ping settings open underneath.
      await page.getByLabel('Ping model').click()
      const picker = page.getByRole('dialog', { name: 'Select Ping Model' })
      await picker.waitFor()
      await page.keyboard.press('Escape')
      await picker.waitFor({ state: 'hidden' })
      await page.getByRole('heading', { name: 'Auto-ping settings' }).waitFor()
      const picked = await pickPingModel(page, 0, {
        search: 'haiku',
        pillIndex: 1,
        expectedProvider: 'Claude Code',
        excludedProviders: ['SearXNG', 'OpenCode'],
      })
      expect(picked.toLowerCase()).toContain('haiku')
      expect((await page.getByLabel('Ping model').locator('span').first().innerText()).trim()).toBe(picked)
      await page.getByRole('button', { name: 'Save' }).click()
      await page.getByRole('heading', { name: 'Auto-ping settings' }).waitFor({ state: 'hidden' })
      const updated = (await readSettings(page, app.baseURL)).claudeAutoPing as typeof saved
      expect(updated.schedules[id]).toEqual({ ...original, timezone })
    },
    SLOW
  )
  test(
    'choosing Off clears the schedule',
    async () => {
      await page.getByRole('button', { name: 'Configure auto-ping schedule' }).click()
      await page.getByRole('button', { name: /Off$/ }).click()
      await page.getByRole('button', { name: 'Save' }).click()
      await page.getByRole('heading', { name: 'Auto-ping settings' }).waitFor({ state: 'hidden' })

      // The server deletes the entry rather than storing `{enabled:false}`
      // (internal/schedule/autopingconfig.go): keeping the numbers would
      // resurrect a schedule the operator stopped. So "cleared" means absent,
      // and the assertion has to be on absence rather than on a flag.
      const settings = await readSettings(page, app.baseURL)
      const claude = settings.claudeAutoPing as {
        connections?: Record<string, boolean>
        schedules?: Record<string, unknown>
      }
      expect(Object.keys(claude?.schedules ?? {})).toEqual([])
      // ...and the switch half must be off too, or the reactive ping would
      // still fire after the operator chose Off.
      expect(Object.values(claude?.connections ?? {})).toEqual([false])
    },
    SLOW
  )
  test(
    'legacy On reset opens on its session window even without fresh usage',
    async () => {
      const settings = await readSettings(page, app.baseURL)
      const saved = settings.claudeAutoPing as { connections: Record<string, boolean> }
      const [id] = Object.keys(saved.connections)
      const res = await page.request.put(`${app.baseURL}/api/settings`, {
        data: { claudeAutoPing: { connections: { [id]: true } } },
      })
      expect(res.ok()).toBe(true)
      await page.reload()
      await page.locator('button[aria-label="Configure auto-ping schedule"].text-primary').click()
      expect(await page.getByLabel('Quota window').inputValue()).toBe('session (5h)')
      const save = page.getByRole('button', { name: 'Save' })
      await save.click()
      await save.waitFor({ state: 'hidden' })
      const updated = (await readSettings(page, app.baseURL)).claudeAutoPing as {
        rules: Record<string, { windowKey: string }[]>
      }
      expect(updated.rules[id][0].windowKey).toBe('session (5h)')
    },
    SLOW
  )
  test(
    'multiple schedules persist independently; removing one keeps the other ID',
    async () => {
      const edit = page.getByRole('button', { name: 'Configure auto-ping schedule' })
      const save = page.getByRole('button', { name: 'Save' })
      const readRules = async () => {
        const settings = await readSettings(page, app.baseURL)
        const config = settings.claudeAutoPing as { rules: Record<string, { id: string; model: string }[]> }
        return Object.values(config.rules)[0]
      }
      await edit.click()
      await page.getByRole('button', { name: /Schedule$/ }).click()
      await page.getByRole('button', { name: '+ Add' }).click()
      await page.getByRole('alert').filter({ hasText: 'duplicate rules' }).waitFor()
      expect(await save.isDisabled()).toBe(true)
      await page.getByLabel('Anchor time').nth(1).fill('03:30')
      await page.getByLabel('Window (hours)').nth(1).fill('3')
      await page.getByLabel('Pings per day').nth(1).fill('2')
      await page.getByText('03:30 → 06:30').waitFor()
      const model = await pickPingModel(page, 1, {
        pillIndex: 1,
        expectedProvider: 'Claude Code',
      })
      await save.click()
      await save.waitFor({ state: 'hidden' })
      const rules = await readRules()
      expect(rules.length).toBe(2)
      expect(rules[1].model).toBe(model)
      expect(rules[1].id).not.toBe(rules[0].id)
      const { claudeAutoPing } = await readSettings(page, app.baseURL)
      const echo = await page.request.put(`${app.baseURL}/api/settings`, { data: { claudeAutoPing } })
      expect(echo.ok()).toBe(true)
      expect(await readRules()).toEqual(rules)
      await page.reload()
      await page.locator('button[aria-label="Configure auto-ping schedule"].text-primary').click()
      await page.getByText('03:30 → 06:30').waitFor()
      await page.getByRole('button', { name: 'Remove', exact: true }).first().click()
      await save.click()
      await save.waitFor({ state: 'hidden' })
      expect(await readRules()).toEqual([rules[1]])
    },
    SLOW
  )
  test(
    'a newly supported account persists its selected non-default reset window and model',
    async () => {
      const resetsAt = new Date(Date.now() + 3_600_000).toISOString()
      const upstream = Bun.serve({
        hostname: '127.0.0.1', port: 0,
        fetch: () => Response.json({ usage: {
          rolling: { percent: 5, resetsAt }, weekly: { percent: 30, resetsAt },
        } }),
      })
      try {
        const res = await page.request.post(`${app.baseURL}/api/connections`, {
          data: {
            provider: 'opencode-zen', authType: 'apiKey', name: 'e2e-zen', isActive: 1,
            data: { apiKey: 'e2e-dummy-key', baseUrl: `http://127.0.0.1:${upstream.port}/chat/completions` },
          },
        })
        expect(res.ok()).toBe(true)
        await page.goto(`${app.baseURL}/dashboard/quota?provider=opencode-zen`)
        const edit = page.getByRole('button', { name: 'Configure auto-ping schedule' })
        await edit.click()
        await page.getByRole('button', { name: /On reset$/ }).click()
        const window = page.getByLabel('Quota window')
        await window.selectOption('Weekly')
        const models = page.getByLabel('Ping model')
        const model = await pickPingModel(page, 0, {
          pillIndex: 0,
          expectedProvider: 'OpenCode Zen',
          excludedProviders: ['Claude Code', 'SearXNG'],
        })
        await page.getByRole('button', { name: '+ Add' }).click()
        await window.nth(1).selectOption('Rolling')
        await pickPingModel(page, 1, {
          search: model,
          modelValue: model,
          expectedProvider: 'OpenCode Zen',
          excludedProviders: ['Claude Code', 'SearXNG'],
        })
        await page.getByRole('button', { name: 'Save' }).click()
        await page.getByRole('heading', { name: 'Auto-ping settings' }).waitFor({ state: 'hidden' })
        const settings = await readSettings(page, app.baseURL)
        const saved = settings['opencode-zenAutoPing'] as { rules: Record<string, { windowKey: string; model: string }[]> }
        expect(Object.values(saved.rules)[0].map(r => [r.windowKey, r.model])).toEqual([
          ['Weekly', model], ['Rolling', model],
        ])
        await page.reload()
        await page.locator('button[aria-label="Configure auto-ping schedule"].text-primary').waitFor()
        await edit.click()
        await window.first().locator('option[value="Weekly"]').waitFor({ state: 'attached' })
        expect(await window.first().inputValue()).toBe('Weekly')
        expect(await window.nth(1).inputValue()).toBe('Rolling')
        expect((await models.first().locator('span').first().innerText()).trim()).toBe(model)
      } finally {
        upstream.stop(true)
      }
    },
    SLOW
  )
})
