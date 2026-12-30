<script lang="ts">
  import type { FleetHostTelemetry, HostHardwarePrefs } from './types';

  interface Props {
    name: string;
    host?: FleetHostTelemetry;
    loading: boolean;
    prefs?: HostHardwarePrefs;
    disabled: boolean;
    save: (prefs: HostHardwarePrefs) => Promise<void>;
  }

  let { name, host, loading, prefs, disabled, save }: Props = $props();
  let profile = $derived(host?.hardware);
  let live = $derived(host?.watchdog);
  let last = $derived(host?.lastSeenAt || live?.timestamp);
  let platform = $derived(profile?.os === 'linux' ? 'Linux' : profile?.os === 'windows' ? 'Windows' : profile?.os);

  // Save responses replace the entire preferences map. Keep unrelated host drafts intact.
  let tagsValue = $derived(prefs?.tags?.join(', ') ?? '');
  let weightValue = $derived(prefs?.cpuWeight);
  let cpuValue = $derived(prefs?.maxCpuHeavySlots);
  let agentsValue = $derived(prefs?.maxAgentSlots);
  let autoValue = $derived(!prefs?.autoRouteDisabled);

  function metric(value?: number, unit = '') {
    return value == null ? '—' : Math.round(value * 10) / 10 + unit;
  }

  function vram(mb?: number) {
    return mb == null ? '—' : metric(mb / 1024);
  }

  function submit(event: SubmitEvent & { currentTarget: HTMLFormElement }) {
    event.preventDefault();
    const data = new FormData(event.currentTarget);
    const tags = String(data.get('tags')).split(',').map(t => t.trim()).filter(Boolean);
    void save({
      autoRouteDisabled: !data.has('auto'),
      tags: [...new Set(tags)],
      cpuWeight: Number(data.get('weight')) || undefined,
      maxCpuHeavySlots: Number(data.get('cpu')) || undefined,
      maxAgentSlots: Number(data.get('agents')) || undefined,
    });
  }
</script>

<div class="hardware" role="group" aria-label={`Hardware and capacity for ${name}`}>
  <div class="line">
    <strong>Hardware &amp; Capacity</strong>
    {#if profile}
      <span class="pill">{platform || 'Unknown OS'} · {profile.shell || '—'}</span>
    {/if}
    {#if !host}
      <span>{loading ? 'Loading…' : 'Telemetry unavailable'}</span>
    {:else if !host.reachable}
      <span class="warn">Unreachable · Last data {last && Number.isFinite(Date.parse(last)) ? new Date(last).toLocaleString() : 'unknown'}</span>
    {:else if !profile}
      <span>Hardware unavailable · Update this host</span>
    {:else if !live}
      <span>Live readings unavailable</span>
    {/if}
  </div>
  {#if profile}
    <div class="line">
      <span>{profile.cpuModel || 'Unknown CPU'} · {profile.cpuCores ?? live?.cpuCount ?? '—'} cores</span>
      <span>CPU {metric(live?.cpuPercent, '%')} · score {metric(profile.cpuScore)}</span>
      <span>RAM {metric(live?.ramFreeGb)}/{metric(live?.ramTotalGb ?? profile.ramTotalGb)} GB free</span>
      <span>Disk {metric(live ? live.diskFreeGb : profile.diskFreeGb)} GB free</span>
    </div>
    <div class="line">
      {#each live?.gpus ?? [] as gpu}
        <span class="pill">{gpu.name || 'GPU'} · {vram(gpu.vramFreeMb)}/{vram(gpu.vramTotalMb)} GB VRAM free · {metric(gpu.utilPct, '%')} · {metric(gpu.tempC, '°C')}</span>
      {:else}
        {#each profile.gpus ?? [] as gpu}
          <span class="pill">{gpu.name || 'GPU'} · {vram(gpu.vramTotalMb)} GB VRAM · Live readings unavailable</span>
        {:else}
          <span>No GPU reported</span>
        {/each}
      {/each}
    </div>
    <div class="line">
      {#each live?.slots ?? [] as slot}
        <span class="pill" class:warn={slot.pressure === 'throttled'}
          title={[slot.pressure, slot.reason].filter(Boolean).join(' · ')}>
          {slot.class} <b>{slot.available ?? '—'}/{slot.max ?? '—'}</b>
        </span>
      {:else}
        <span>Slots unavailable</span>
      {/each}
    </div>
    {#if live?.slots?.length}
      <span>Available/max slots share capacity across classes. Never add them together.</span>
    {/if}
  {/if}
  <details>
    <summary>Capacity preferences</summary>
    <form onsubmit={submit}>
      <fieldset {disabled}>
        <label class="auto"><input type="checkbox" name="auto" checked={autoValue} /> Auto-route</label>
        <span>Only affects advertised capacity. Off advertises zero available slots and zero scores. No work is routed.</span>
        <div class="fields">
          <label>Tags (comma-separated)<input name="tags" value={tagsValue} /></label>
          <label>CPU weight<input type="number" name="weight" min="0" step="any" value={weightValue} placeholder="Auto" /></label>
          <label>Max CPU-heavy<input type="number" name="cpu" min="0" value={cpuValue} placeholder="Auto" /></label>
          <label>Max agent slots<input type="number" name="agents" min="0" value={agentsValue} placeholder="Auto" /></label>
        </div>
        <span>Blank or zero uses defaults. CPU-heavy caps cpu_heavy. Agent slots cap General and Linux Dev individually. Linux Only requires Linux capacity.</span>
        <button type="submit">Save host preferences</button>
      </fieldset>
    </form>
  </details>
</div>

<style>
  .hardware, fieldset, label { display: grid; gap: 6px; min-width: 0; }
  .hardware {
    grid-template-columns: minmax(0, 1fr);
    margin-top: 8px;
    padding: 10px;
    background: var(--bg-subtle);
    color: var(--fg-muted);
    border-radius: var(--radius-sm);
    font-size: 12px;
    font-variant-numeric: tabular-nums;
  }
  .line, .auto { display: flex; gap: 4px 10px; flex-wrap: wrap; align-items: center; }
  strong, b, input { color: var(--fg); }
  .pill { background: var(--bg-active); border-radius: 8px; padding: 2px 6px; }
  .warn { color: var(--warn); }
  summary { cursor: pointer; color: var(--accent); width: fit-content; padding: 3px 0; }
  fieldset { margin: 0; padding: 6px 0 0; border: none; gap: 8px; }
  .fields { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(120px, 100%), 1fr)); gap: 8px; }
  input { min-width: 0; font: inherit; }
  button { justify-self: start; }
</style>
