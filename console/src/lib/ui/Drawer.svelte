<script lang="ts">
  // A panel that slides in from the right over the view, on a native modal
  // dialog (focus trap, Escape). Closing goes through onclose, so the caller
  // decides (for example the URL). Knows nothing about the API.
  import type { Snippet } from "svelte";
  import Icon from "./Icon.svelte";

  let {
    title,
    subtitle = "",
    wide = false,
    onclose,
    lead,
    children,
  }: { title: string; subtitle?: string; wide?: boolean; onclose: () => void; lead?: Snippet; children: Snippet } = $props();
  let dialog: HTMLDialogElement;
  // Only a press that starts on the backdrop closes: a text selection
  // dragged out of the panel ends in a click on the dialog too.
  let pressed = false;

  $effect(() => {
    dialog.showModal();
  });
</script>

<!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_noninteractive_element_interactions -->
<dialog
  bind:this={dialog}
  class:wide
  aria-label={title}
  oncancel={(e) => { e.preventDefault(); onclose(); }}
  onpointerdown={(e) => (pressed = e.target === dialog)}
  onclick={(e) => pressed && e.target === dialog && onclose()}
>
  <div class="inner">
    <header>
      {#if lead}{@render lead()}{/if}
      <div class="titles">
        <h2>{title}</h2>
        {#if subtitle}<p>{subtitle}</p>{/if}
      </div>
      <button class="close" onclick={onclose} aria-label="Close">
        <Icon name="x" size={16} stroke={2} />
      </button>
    </header>
    {@render children()}
  </div>
</dialog>

<style>
  dialog {
    position: fixed;
    inset: 0 0 0 auto;
    width: min(600px, 100vw);
    height: 100vh;
    max-height: none;
    margin: 0;
    padding: 0;
    overflow-y: auto;
    overscroll-behavior: contain;
    border: 0;
    border-radius: var(--radius-panel) 0 0 var(--radius-panel);
    background: var(--color-surface);
    box-shadow: var(--shadow-menu);
    color: var(--color-ink);
    animation: slide 0.28s cubic-bezier(0.2, 0.8, 0.2, 1);
  }
  /* Room for what reads wide, such as a log. */
  dialog.wide {
    width: min(880px, 100vw);
  }
  dialog::backdrop {
    background: color-mix(in srgb, var(--color-ink) 28%, transparent);
  }
  /* One column no content can widen past the panel. It fills the panel, so
     a click below a short form lands here and not on the dialog. */
  .inner {
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    align-content: start;
    min-height: 100%;
    gap: 24px;
    padding: 26px 28px 40px;
  }
  header {
    display: flex;
    align-items: flex-start;
    gap: 16px;
  }
  .titles {
    flex: 1;
    min-width: 0;
  }
  h2 {
    margin: 0;
    font-size: 26px;
    line-height: 1.15;
    font-weight: 500;
    letter-spacing: -0.03em;
  }
  p {
    margin: 4px 0 0;
    color: var(--color-text);
    font-size: 14px;
    overflow-wrap: anywhere;
  }
  .close {
    display: grid;
    place-items: center;
    flex: none;
    width: 36px;
    height: 36px;
    border: 0;
    border-radius: var(--radius-control);
    background: var(--color-surface-2);
    box-shadow: 0 0 0 1px var(--color-line);
  }
  .close:hover {
    background: var(--color-hover);
  }
  @keyframes slide {
    from { transform: translateX(40px); opacity: 0; }
  }
</style>
