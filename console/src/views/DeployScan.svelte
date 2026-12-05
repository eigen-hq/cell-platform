<script lang="ts">
  // What the rules read in the whole source (E-316): the packer starts from it.
  import type { components } from "../lib/api/schema";
  import Tag from "../lib/ui/Tag.svelte";

  type Scan = components["schemas"]["DeployScan"];
  type Class = NonNullable<Scan["variables"]>[number]["class"];
  let { scan }: { scan: Scan } = $props();

  // Classes in the order a person acts on them: what they enter first.
  const CLASSES: [Class, string][] = [
    ["credential", "You enter"],
    ["secret", "Generated"],
    ["database", "Database"],
    ["cache", "Cache"],
    ["bucket", "Bucket"],
    ["login", "Login"],
    ["mail", "Mail"],
    ["url", "Address"],
    ["port", "Port"],
    ["setting", "Setting"],
  ];
  const NEEDS: Record<string, string> = { postgres: "Postgres", mysql: "MySQL", mariadb: "MariaDB", mongodb: "MongoDB", redis: "Redis", s3: "S3 bucket", mail: "Mail", oidc: "OpenID login" };
  const groups = $derived(
    CLASSES.map(([c, label]) => ({ c, label, vars: (scan.variables ?? []).filter((v) => v.class === c) })).filter((g) => g.vars.length),
  );
</script>

{#if scan.needs?.length || scan.partial}
  <p class="needs">
    {#each scan.needs ?? [] as n (n)}<Tag>{NEEDS[n] ?? n}</Tag>{/each}
    {#if scan.partial}<span class="hint">The scan stopped at a limit; the packer reads on.</span>{/if}
  </p>
{/if}

{#if groups.length}
  <h3>Variables</h3>
  <dl class="vars">
    {#each groups as g (g.c)}
      <div>
        <dt>{g.label}</dt>
        <dd>
          {#each g.vars as v (v.name)}
            <span class="var mono" class:req={v.required} title={[v.example ? `e.g. ${v.example}` : "", v.required ? "required" : "", `in ${(v.from ?? []).join(", ")}`].filter(Boolean).join("; ")}>{v.name}</span>
          {/each}
        </dd>
      </div>
    {/each}
  </dl>
{/if}

{#if scan.services?.length}
  <h3>Compose services</h3>
  <ul class="rows">
    {#each scan.services as s (s.file + s.name)}
      <li>
        <span class="mono name">{s.name}</span>
        <span class="mono">{s.image || (s.build ? `builds ${s.build}` : "")}</span>
        <span class="mono muted">{(s.ports ?? []).join(" ")}</span>
        <span class="mono muted">{s.file}</span>
      </li>
    {/each}
  </ul>
{/if}

{#if scan.files?.length}
  <h3>Files that say how it runs</h3>
  <ul class="rows files">
    {#each scan.files as f (f.path)}
      <li><Tag>{f.kind}</Tag><span class="mono">{f.path}</span></li>
    {/each}
  </ul>
{/if}

<style>
  h3 {
    margin: 20px 0 8px;
    font-size: 12px;
    font-weight: 500;
    color: var(--color-muted);
  }
  .needs {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px;
    margin: 16px 0 0;
  }
  .hint {
    font-size: 12.5px;
    color: var(--color-muted);
  }
  .vars {
    display: grid;
    grid-template-columns: max-content minmax(0, 1fr);
    gap: 10px 24px;
    margin: 0;
    font-size: 13px;
  }
  .vars div {
    display: contents;
  }
  .vars dt {
    color: var(--color-text);
    padding-top: 3px;
  }
  .vars dd {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    margin: 0;
  }
  .var {
    padding: 2px 8px;
    border-radius: var(--radius-chip);
    border: 1px solid var(--color-line);
    color: var(--color-ink);
    font-size: 12px;
  }
  .var.req {
    border-color: var(--color-ink);
  }
  .rows {
    margin: 0;
    padding: 0;
    list-style: none;
    border: 1px solid var(--color-line);
    border-radius: var(--radius-panel);
    overflow: hidden;
  }
  .rows li {
    display: grid;
    grid-template-columns: 140px minmax(0, 1fr) 160px minmax(0, 220px);
    gap: 16px;
    padding: 9px 14px;
    font-size: 12.5px;
    color: var(--color-ink);
    overflow-wrap: anywhere;
  }
  .rows li + li {
    border-top: 1px solid var(--color-hairline);
  }
  .files li {
    grid-template-columns: 96px minmax(0, 1fr);
    align-items: center;
  }
  .muted {
    color: var(--color-muted);
  }
  .name {
    font-weight: 500;
  }
  @media (max-width: 860px) {
    .rows li {
      grid-template-columns: minmax(0, 1fr) minmax(0, 1fr);
    }
  }
</style>
