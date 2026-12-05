<script lang="ts">
  // Web access for agents (E-359), for admins: off until someone turns it
  // on. On, the cell runs its own search engine and agents search the web
  // and read pages; nothing goes through an account anywhere.
  import { api, must } from "../lib/api/client";
  import Icon from "../lib/ui/Icon.svelte";
  import Segmented from "../lib/ui/Segmented.svelte";

  let on = $state<boolean | null>(null);
  let busy = $state(false);
  let failed = $state("");

  async function load() {
    try {
      on = must(await api.GET("/v0/web-access")).enabled;
    } catch (e) {
      failed = e instanceof Error ? e.message : String(e);
    }
  }
  async function pick(v: "on" | "off") {
    if (busy || (v === "on") === on) return;
    busy = true;
    failed = "";
    try {
      on = must(await api.PUT("/v0/web-access", { body: { enabled: v === "on" } })).enabled;
    } catch (e) {
      failed = e instanceof Error ? e.message : String(e);
    } finally {
      busy = false;
    }
  }
  $effect(() => {
    load();
  });
</script>

{#if on !== null}
  <section class="sec" aria-labelledby="h-web">
    <div class="sec-head"><h2 id="h-web">Web access</h2><span>{on ? "Agents search the web and read pages" : "Agents work with what the cell knows"}</span></div>
    <div class="web">
      <span class="tile" class:on aria-hidden="true"><Icon name="globe" size={20} /></span>
      <p>
        {#if on}
          Agents look up what the cell cannot tell them, such as an app's current version, its documentation or a known error, and say which pages they used.
          Searches run through the cell's own search engine, which asks public search engines without an account. What agents search for leaves the cell.
        {:else}
          Turned on, agents look up what the cell cannot tell them, such as an app's current version, its documentation or a known error. Searches run
          through the cell's own search engine, without an account anywhere; it runs only while this is on.
        {/if}
      </p>
      <Segmented label="Web access for agents" value={on ? "on" : "off"} options={[["off", "Off"], ["on", "On"]]} onpick={pick} />
    </div>
    {#if failed}<p class="fail" role="alert">{failed}</p>{/if}
  </section>
{/if}

<style>
  .web {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 14px 18px;
    padding: 18px 20px;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-panel);
    background: var(--color-surface);
  }
  .web p {
    flex: 1 1 320px;
    margin: 0;
    font-size: 13.5px;
    line-height: 1.55;
    color: var(--color-text);
    text-wrap: pretty;
  }
  .tile {
    display: grid;
    place-items: center;
    width: 40px;
    height: 40px;
    border-radius: 10px;
    border: 1px solid var(--color-line);
    color: var(--color-muted);
  }
  .tile.on {
    color: var(--color-agent);
    border-color: color-mix(in srgb, var(--color-agent) 40%, transparent);
  }
</style>
