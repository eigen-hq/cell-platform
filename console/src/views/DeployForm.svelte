<script lang="ts">
  // Anything an app comes as becomes a deploy: a link to a repository or
  // an image, an archive of its files, or a Compose file or manifest. The
  // platform reads it, says what it found and waits for its start on the
  // deploy's page (E-186).
  import { api, must } from "../lib/api/client";
  import { fileKind, linkKind, made, uploadProblem, type Deploy } from "../lib/deploy";
  import { MAX_CHARS } from "../lib/package";
  import { itemPath } from "../lib/route";
  import Button from "../lib/ui/Button.svelte";
  import Segmented from "../lib/ui/Segmented.svelte";

  let { onnavigate }: { onnavigate: (href: string) => void } = $props();
  let what = $state<"link" | "archive" | "file">("link");
  let link = $state("");
  let ref = $state("");
  let folder = $state("");
  let archive = $state<File | null>(null);
  let text = $state("");
  let as = $state<"detect" | "compose" | "manifest">("detect");
  let busy = $state(false);
  let failed = $state("");

  const kind = $derived(linkKind(link));
  const problem = $derived(
    what === "archive" && archive ? uploadProblem(archive) : what === "file" && [...text].length > MAX_CHARS ? "The file is longer than 65,536 characters." : "",
  );
  const ready = $derived(!problem && (what === "link" ? !!link.trim() : what === "archive" ? !!archive : !!text.trim()));

  async function pick(e: Event) {
    const f = (e.currentTarget as HTMLInputElement).files?.[0];
    if (!f) return;
    try {
      text = await f.text();
      failed = "";
    } catch (err) {
      failed = err instanceof Error ? err.message : String(err);
    }
  }

  async function submit(e: SubmitEvent) {
    e.preventDefault();
    if (busy || !ready) return;
    busy = true;
    failed = "";
    try {
      let d: Deploy;
      const path = folder.trim() || undefined;
      if (what === "archive" && archive) {
        const file = archive;
        d = must(await api.POST("/v0/deploys/upload", { params: { query: { file: file.name, path } }, body: "", bodySerializer: () => file, headers: { "Content-Type": "application/octet-stream" } }));
      } else if (what === "link" && kind === "name") {
        // A name (E-319): the catalog's app of that name, else Ops finds it
        // and proposes its deploy for the person to approve.
        const wanted = link.trim();
        const hit = must(await api.GET("/v0/catalog")).find((e) => [e.name, e.title].some((x) => x?.toLowerCase() === wanted.toLowerCase()));
        if (hit) d = made(must(await api.POST("/v0/deploys", { body: { kind: "catalog", catalog: hit.name } })));
        else if (/^[a-z0-9][a-z0-9_-]*$/.test(wanted) && !must(await api.GET("/v0/models")).configured) {
          // No agent to ask: a lowercase word is an image of Docker Hub, as before.
          d = made(must(await api.POST("/v0/deploys", { body: { kind: "image", url: wanted } })));
        } else {
          const t = must(await api.POST("/v0/tasks", { body: { kind: "ask", input: `Install ${wanted}: find the app and propose its deploy.` } }));
          onnavigate(itemPath("/agents", t.name));
          return;
        }
      } else if (what === "link") {
        const url = link.trim();
        d = made(must(await api.POST("/v0/deploys", { body: kind === "git" ? { kind, url, ref: ref.trim() || undefined, path } : { kind: "image", url } })));
      } else {
        d = made(must(await api.POST("/v0/deploys", { body: { kind: as === "detect" ? fileKind(text) : as, text } })));
      }
      onnavigate(itemPath("/deploys", d.name));
    } catch (err) {
      failed = err instanceof Error ? err.message : String(err);
    } finally {
      busy = false;
    }
  }
</script>

<form class="deploy" onsubmit={submit}>
  <Segmented bind:value={what} label="What you have" options={[["link", "A link"], ["archive", "Its files"], ["file", "A file"]]} />
  {#if what === "link"}
    <label class="field">The app's name, its repository or its image
      <input bind:value={link} autocomplete="off" spellcheck="false" placeholder="Mattermost, https://codeberg.org/team/wiki or ghcr.io/team/wiki:2.1" /></label>
    {#if link.trim() && kind === "git"}
      <div class="pair">
        <label class="field">Branch, tag or commit<input class="mono" bind:value={ref} autocomplete="off" spellcheck="false" placeholder="the default branch" /></label>
        <label class="field">Folder of the app<input class="mono" bind:value={folder} autocomplete="off" spellcheck="false" placeholder="the top" /></label>
      </div>
    {/if}
  {:else if what === "archive"}
    <label class="field">A .zip, .tar.gz or .tgz of the app, up to 100 MB
      <input type="file" accept=".zip,.tar.gz,.tgz" onchange={(e) => (archive = e.currentTarget.files?.[0] ?? null)} /></label>
    <label class="field">Folder of the app<input class="mono" bind:value={folder} autocomplete="off" spellcheck="false" placeholder="the top" /></label>
  {:else}
    <label class="field">Compose file or App manifest
      <input type="file" accept=".yml,.yaml,text/yaml" onchange={pick} /></label>
    <label class="field">or paste it
      <textarea bind:value={text} rows="8" spellcheck="false" placeholder={"services:\n  wiki:\n    image: ..."}></textarea></label>
    {#if text.trim()}
      <Segmented
        bind:value={as}
        label="Read it as"
        options={[["detect", fileKind(text) === "compose" ? "Compose (detected)" : "App manifest (detected)"], ["compose", "Compose"], ["manifest", "App manifest"]]}
      />
    {/if}
  {/if}
  {#if problem}<p class="problem">{problem}</p>{/if}
  <p class="hint">The platform reads it and prepares the app. Nothing is installed before you say Install.</p>
  <div><Button type="submit" disabled={busy || !ready}>{busy ? "Sending" : what === "link" && kind === "name" ? "Find it" : "Read it"}</Button></div>
  {#if failed}<p class="fail" role="alert">{failed}</p>{/if}
</form>

<style>
  .deploy {
    display: grid;
    gap: 14px;
    justify-items: stretch;
  }
  .deploy > :global(.seg) {
    justify-self: start;
  }
  .pair {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 12px;
  }
  .hint {
    margin: 0;
    font-size: 13px;
    color: var(--color-text);
  }
  .problem {
    margin: 0;
    font-size: 13px;
    color: var(--color-warn-ink);
  }
  .fail {
    margin: 0;
  }
  @media (max-width: 860px) {
    .pair {
      grid-template-columns: minmax(0, 1fr);
    }
  }
</style>
