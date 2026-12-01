<script lang="ts">
  // A project's tile: its logo on a light tile in both tones, else an icon
  // or the initials. Takes an app, or the names a logo may be filed under
  // (a container: its image and its name). An agent at work on the app
  // turns its edge into the moving ring.
  import { logoKeys, mark } from "../logos";
  import Icon from "./Icon.svelte";
  import type { IconName } from "./icons";
  let {
    app,
    keys,
    title = "",
    icon,
    size = 36,
    busy = false,
  }: { app?: { name: string; spec?: unknown }; keys?: string[]; title?: string; icon?: IconName; size?: number; busy?: boolean } = $props();
  const m = $derived(mark(keys ?? (app ? logoKeys(app) : [])));
  const initials = $derived((title || app?.name || keys?.[0] || "").replace(/[^\p{L}\p{N} ]/gu, " ").trim().split(/\s+/).map((w) => w[0]).join("").slice(0, 2).toUpperCase());
</script>

<span class="logo" class:ring={busy} class:ring-fast={busy} style:--s="{size}px">
  {#if busy}<span class="ring-spin" aria-hidden="true"></span>{/if}
  <span class="face">
    {#if m && "url" in m}
      <img src={m.url} alt="" />
    {:else if m}
      <svg viewBox="0 0 24 24" aria-hidden="true"><path d={m.path} fill="#{m.hex}" /></svg>
    {:else if icon}
      <span class="icon"><Icon name={icon} size={Math.round(size * 0.5)} stroke={1.7} /></span>
    {:else}
      <span class="ini" aria-hidden="true">{initials}</span>
    {/if}
  </span>
</span>

<style>
  .logo {
    flex: none;
    display: inline-flex;
    width: var(--s);
    height: var(--s);
    padding: 0;
    border-radius: calc(var(--s) * 0.28);
    box-shadow: 0 0 0 1px var(--color-line);
  }
  .logo.ring {
    padding: 1.5px;
    box-shadow: none;
    background: var(--color-agent-edge);
  }
  .face {
    position: relative;
    z-index: 1;
    flex: 1;
    display: flex;
    align-items: center;
    justify-content: center;
    border-radius: inherit;
    background: var(--color-logo);
  }
  img {
    width: 61%;
    height: 61%;
    object-fit: contain;
  }
  svg {
    width: 54%;
    height: 54%;
  }
  .icon {
    display: flex;
    color: #6b6658;
  }
  .ini {
    font-size: calc(var(--s) * 0.33);
    font-weight: 600;
    letter-spacing: -0.02em;
    color: #6b6658;
  }
</style>
