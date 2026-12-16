<script lang="ts">
  // Port of 9router src/app/(dashboard)/dashboard/providers/[id]/
  // AutoPingScheduleModal.js (Next.js) to the Go dashboard's Svelte components.
  import Modal from '../../lib/ui/Modal.svelte'
  import Input from '../../lib/ui/Input.svelte'
  import ModelPickerModal from '../combos/ModelPickerModal.svelte'
  import type { PickerProviderScope } from '../combos/pickerData'
  import {
    PING_SCHEDULE_DEFAULTS,
    coverageEndLabel,
    isScheduleFormValid,
    maxSlotsPerDay,
    scheduleSlotLabels,
    validateScheduleForm
  } from './pingschedule'

  export interface AutoPingSchedule {
    enabled: boolean
    anchor: string
    timezone: string
    windowHours: number
    slotsPerDay: number
  }

  export interface AutoPingRule {
    id: string
    model: string
    windowKey?: string
    schedule?: AutoPingSchedule
  }

  let {
    open = false, providerId, providerName, connectionName = '', reactive = false,
    schedule, rules = [], timezone, windowOptions = [], modelOptions = [], defaultModel = '',
    defaultWindow = '', available = true, saving = false, error = '', onClose, onSave
  }: {
    open?: boolean
    providerId: string
    providerName: string
    connectionName?: string
    reactive?: boolean
    schedule?: AutoPingSchedule
    rules?: AutoPingRule[]
    timezone: string
    windowOptions?: string[]
    modelOptions?: string[]
    defaultModel?: string
    defaultWindow?: string
    available?: boolean
    saving?: boolean
    error?: string
    onClose: () => void
    onSave: (rows: AutoPingRule[]) => void
  } = $props()

  type Mode = 'off' | 'reset' | 'schedule'

  const MODE_OPTIONS: { value: Mode; label: string; icon: string; hint: string }[] = [
    { value: 'off', label: 'Off', icon: 'block', hint: 'No automatic pings.' },
    {
      value: 'reset',
      label: 'On reset',
      icon: 'bolt',
      hint: 'Sends a short ping near a reported reset or when a new quota window is detected.'
    },
    {
      value: 'schedule',
      label: 'Schedule',
      icon: 'schedule',
      hint: 'Pings at fixed times in the timezone shown for each schedule.'
    }
  ]

  function draft(rule?: AutoPingRule) {
    const timing = rule?.schedule
    return {
      id: rule?.id ?? Array.from(crypto.getRandomValues(new Uint32Array(4))).join('-'),
      model: rule?.model ?? '', windowKey: rule?.windowKey ?? '',
      timezone: timing?.timezone || timezone,
      anchor: timing?.anchor ?? PING_SCHEDULE_DEFAULTS.anchor,
      windowHours: String(timing?.windowHours ?? PING_SCHEDULE_DEFAULTS.windowHours),
      slotsPerDay: String(timing?.slotsPerDay ?? PING_SCHEDULE_DEFAULTS.slotsPerDay),
    }
  }

  let mode = $state<Mode>(rules[0]?.schedule || schedule?.enabled ? 'schedule' : rules.length || reactive ? 'reset' : 'off')
  let rows = $state(
    rules.length
      ? rules.map(draft)
      : [draft(
          schedule?.enabled
            ? { id: 'legacy', model: '', schedule }
            : reactive && defaultWindow
              ? { id: 'legacy', model: '', windowKey: defaultWindow }
              : undefined
        )]
  )
  const effectiveWindows = $derived(Array.from(new Set([
    ...windowOptions,
    ...rules.map(r => r.windowKey ?? '').filter(Boolean),
    ...(reactive && !rules.length && defaultWindow ? [defaultWindow] : []),
  ])))
  const activeHint = $derived(MODE_OPTIONS.find((option) => option.value === mode)?.hint ?? '')
  const fallback = $derived(modelOptions.includes(defaultModel) ? defaultModel : '')
  const timings = $derived(rows.map(row => ({
    enabled: true, timezone: row.timezone, anchor: row.anchor,
    windowHours: Number(row.windowHours), slotsPerDay: Number(row.slotsPerDay),
  })))
  const result = $derived<AutoPingRule[]>(mode === 'off' ? [] : rows.map((row, i) => ({
    id: row.id, model: row.model || fallback,
    ...(mode === 'reset' ? { windowKey: row.windowKey } : { schedule: timings[i] }),
  })))
  const duplicate = $derived(new Set(result.map(({ model, windowKey, schedule }) =>
    JSON.stringify([model, windowKey, schedule]))).size !== result.length)
  const canSave = $derived(!saving && (mode === 'off' || (available && !duplicate && result.length > 0 &&
    result.every(rule => modelOptions.includes(rule.model) && (rule.schedule
      ? isScheduleFormValid(validateScheduleForm(rule.schedule))
      : effectiveWindows.includes(rule.windowKey ?? ''))))))

  let pickerRowIndex = $state<number | null>(null)
  $effect(() => {
    if (!open || mode === 'off') pickerRowIndex = null
  })
  const providerScope = $derived<PickerProviderScope>({
    id: providerId,
    name: providerName,
    models: modelOptions,
  })
  const pickerAddedModels = $derived(
    pickerRowIndex !== null
      ? [rows[pickerRowIndex]?.model || fallback].filter(Boolean)
      : []
  )
  function selectPingModel(modelValue: string) {
    if (pickerRowIndex !== null && rows[pickerRowIndex]) {
      rows[pickerRowIndex].model = modelValue
    }
    pickerRowIndex = null
  }
</script>

<Modal isOpen={open} title="Auto-ping settings" size="lg" onClose={onClose}>
  <div class="flex flex-col gap-4">
    <p class="text-sm text-text-muted">
      Configure automated quota pings{connectionName ? ` for ${connectionName}` : ''} — pick one
      mode.
    </p>

    <div class="grid grid-flow-col auto-cols-fr gap-1 rounded-[10px] bg-surface-2 p-1">
      {#each MODE_OPTIONS.filter((o) => available || o.value === 'off') as option (option.value)}
        {@const isSelected = mode === option.value}
        <button
          type="button"
          onclick={() => (mode = option.value)}
          aria-pressed={isSelected}
          class="flex h-9 items-center justify-center gap-1.5 rounded-[8px] px-3 text-sm font-medium transition-all cursor-pointer {isSelected
            ? 'bg-surface text-text-main shadow-sm'
            : 'text-text-muted hover:text-text-main'}"
        >
          <span class="material-symbols-outlined text-[15px] leading-none">{option.icon}</span>
          <span>{option.label}</span>
        </button>
      {/each}
    </div>

    {#if error}<p role="alert" class="text-sm text-red-500">{error}</p>{/if}
    {#if !available}
      <p class="text-xs text-text-muted">Auto-ping is unavailable for this account. Select Off to remove previous settings.</p>
    {:else if mode === 'reset' && !effectiveWindows.length}
      <p class="text-xs text-text-muted">No reliable reset data for this account. Refresh usage or choose Schedule.</p>
    {:else if activeHint}
      <p class="text-xs text-text-muted">{activeHint}</p>
    {/if}

    {#if mode !== 'off' && available}
      {#each rows as row, i (row.id)}
        <fieldset class="flex flex-col gap-3 rounded-[10px] border border-border-subtle p-3">
          <div class="flex items-center justify-between text-sm text-text-main">
            <span>{mode === 'reset' ? 'On reset' : 'Schedule'} {i + 1}</span>
            <button type="button" class="text-text-muted hover:text-primary" onclick={() => {
              if (pickerRowIndex === i) pickerRowIndex = null
              else if (pickerRowIndex !== null && pickerRowIndex > i) pickerRowIndex -= 1
              rows.splice(i, 1)
              if (!rows.length) { rows.push(draft()); mode = 'off' }
            }}>Remove</button>
          </div>
          <div class="grid grid-cols-1 gap-4 {mode === 'reset' ? 'sm:grid-cols-2' : ''}">
            {#if mode === 'reset'}
              <label class="flex flex-col gap-1 text-sm text-text-main">
                Quota window
                <select
                  bind:value={row.windowKey}
                  class="h-9 rounded-lg border border-border-subtle bg-surface-2 px-2 text-sm text-text-main"
                >
                  <option value="">{effectiveWindows.length ? 'Choose a window' : 'No resettable quota available'}</option>
                  {#each effectiveWindows as key (key)}
                    <option value={key}>{key}</option>
                  {/each}
                </select>
              </label>
            {/if}
            <div class="flex min-w-0 flex-col gap-1 text-sm text-text-main">
              <label for="auto-ping-model-{row.id}">Ping model</label>
              <button
                id="auto-ping-model-{row.id}"
                type="button"
                aria-haspopup="dialog"
                aria-describedby="auto-ping-value-{row.id}"
                disabled={!modelOptions.length}
                onclick={() => (pickerRowIndex = i)}
                class="flex h-9 w-full items-center justify-between gap-2 rounded-lg border border-border-subtle bg-surface-2 px-2.5 text-left text-sm text-text-main transition-colors hover:border-brand-500/50 disabled:cursor-not-allowed disabled:opacity-50 cursor-pointer"
              >
                <span class="truncate" id="auto-ping-value-{row.id}">
                  {row.model || (fallback ? `Default (${fallback})` : modelOptions.length ? 'Choose a model' : 'No enabled models')}
                </span>
                <span class="material-symbols-outlined shrink-0 text-[18px] text-text-muted" aria-hidden="true">unfold_more</span>
              </button>
            </div>
          </div>
        {#if mode === 'schedule'}
          {@const timing = timings[i]}
          {@const errors = validateScheduleForm(timing)}
          {@const previewSlots = isScheduleFormValid(errors) ? scheduleSlotLabels(timing) : []}
          {@const slotsMax = maxSlotsPerDay(timing.windowHours)}
          <div class="grid grid-cols-1 gap-4 sm:grid-cols-3">
            <Input
              label="Anchor time"
              id="auto-ping-anchor-{row.id}"
              type="time"
              bind:value={row.anchor}
              error={errors.anchor}
              inputClass="ring-1 ring-black/10 dark:ring-white/15"
            />
            <Input
              label="Window (hours)"
              id="auto-ping-window-{row.id}"
              type="number"
              min="0.5"
              max="24"
              bind:value={row.windowHours}
              error={errors.windowHours}
              inputClass="ring-1 ring-black/10 dark:ring-white/15"
            />
            <Input
              label="Pings per day"
              id="auto-ping-slots-{row.id}"
              type="number"
              min="1"
              max={String(slotsMax)}
              bind:value={row.slotsPerDay}
              error={errors.slotsPerDay}
              hint={errors.slotsPerDay ? '' : `Max ${slotsMax}`}
              inputClass="ring-1 ring-black/10 dark:ring-white/15"
            />
          </div>

          {#if previewSlots.length > 0}
            <div class="rounded-[10px] bg-surface-2 px-3 py-2.5">
              <p class="text-xs font-medium uppercase tracking-wide text-text-muted">
                Daily slots ({row.timezone})
              </p>
              <p class="mt-1 text-sm font-medium text-text-main">{previewSlots.join('  →  ')}</p>
              <p class="mt-1 text-xs text-text-muted">
                Covers {previewSlots[0]} – {coverageEndLabel(timing)}, then pauses until {previewSlots[0]} next day.
              </p>
            </div>
          {/if}
        {/if}
        </fieldset>
      {/each}
      {#if duplicate}<p role="alert" class="text-sm text-red-500">Remove or change duplicate rules.</p>{/if}
      <button type="button" class="self-start text-sm text-primary disabled:opacity-50" disabled={rows.length >= 32} onclick={() => rows.push(draft())}>+ Add</button>
    {/if}
  </div>

  {#snippet footer()}
    <div class="flex justify-end gap-2">
      <button
        type="button"
        onclick={onClose}
        class="rounded-lg border border-border-subtle px-3 py-1.5 text-sm font-medium text-text-main transition-colors hover:bg-surface-2 cursor-pointer"
      >
        Cancel
      </button>
      <button
        type="button"
        onclick={() => { if (canSave) onSave(result) }}
        disabled={!canSave}
        class="rounded-lg bg-primary px-3 py-1.5 text-sm font-medium text-white transition-opacity hover:opacity-90 disabled:cursor-not-allowed disabled:opacity-50 cursor-pointer"
      >
        Save
      </button>
    </div>
  {/snippet}
</Modal>

<ModelPickerModal
  isOpen={pickerRowIndex !== null}
  target="autoping"
  {providerScope}
  addedModelValues={pickerAddedModels}
  onSelect={selectPingModel}
  onClose={() => (pickerRowIndex = null)}
/>
