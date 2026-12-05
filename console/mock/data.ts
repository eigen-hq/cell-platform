// A made-up cell for `npm run mock`: three machines, eight apps, agents at
// work and a change that waits. Typed from the API description, so a change
// to the API that the fixtures do not follow fails `npm run check`.
import type { components } from "../src/lib/api/schema";

type S = components["schemas"];

// The x-agent operations of api/openapi.yaml, as GET /v0/agents spells out "*".
const agentTools =
  "appEvents appLogs appUsage askAgent callAppTool callMCPTool cellHealth copyApp createNote deleteNote getAgentTask getApp getBackupTarget getCatalogEntry getChange getContextEntry getDeploy getModels getRemoteTask installApp listApps listAppTools listBackups listCatalog listChanges listDeployFiles listMCPServers listMCPTools listNodes listPods listRemoteAgents nodeUsage removeApp restartApp restoreApp searchContext sendRemoteMessage setBackupTarget setDeployManifest setMail setModels updateApp updateNote".split(
    " ",
  );

// A task keeps all its steps; the server shows them as the API does (E-245).
type MockTask = Omit<S["Task"], "stepCount" | "lastStep" | "steps"> & {
  steps: S["TaskStep"][];
};

export type Cell = {
  apps: S["App"][];
  catalog: S["CatalogEntry"][];
  changes: S["ChangeRequest"][];
  backups: S["Backup"][];
  nodes: S["Node"][];
  tasks: MockTask[];
  deploys: S["Deploy"][];
  items: Record<string, S["TranscriptEntry"][]>;
  notes: S["Note"][];
  users: S["User"][];
  groups: S["Group"][];
  pods: Record<string, S["Pod"][]>;
  events: Record<string, S["AppEvent"][]>;
  mail: S["Mail"];
  mailboxes: S["Mailboxes"];
  models: S["Models"];
  cellModels: S["CellModel"][];
  // What each machine offers pods, what they ask for, and the copies of each cell model there, in bytes (E-281).
  machineRoom: {
    name: string;
    memory: number;
    requested: number;
    open: boolean;
    models: Record<string, number>;
  }[];
  modelKeys: S["ModelKey"][];
  channels: S["Channel"][];
  ssoClients: S["SSOClient"][];
  modelsUsage: S["ModelsUsage"];
  modelsBudget: S["ModelsBudgetView"];
  modelPrices: S["ModelPriceList"];
  backupTarget: S["BackupTarget"];
  backupGaps: S["BackupGap"][];
  health: S["CellHealth"];
  backupSettings: S["BackupSettings"];
  mailBackup: S["MailBackup"];
  security: S["Security"];
  loginPolicy: S["LoginPolicy"];
  actions: S["Action"][];
  context: Omit<S["ContextEntry"], "mine">[];
  remoteAgents: S["RemoteAgent"][];
  mcpServers: S["MCPServer"][];
  // What each outside MCP server's tools/list answers.
  mcpTools: Record<
    string,
    {
      name: string;
      description?: string;
      annotations?: { readOnlyHint?: boolean };
    }[]
  >;
  agents: S["Agent"][];
  // The files people sent to agents (E-209), with the task that has each.
  files: Record<
    string,
    S["TaskAttachment"] & { task?: string; data: Uint8Array }
  >;
};

const GB = 1024 ** 3;
const MIN = 60_000;
const HOUR = 60 * MIN;
const DAY = 24 * HOUR;

// A screenshot of a wiki page with a table, 320 x 200.
const wikiShot = Uint8Array.from(
  atob(
    "iVBORw0KGgoAAAANSUhEUgAAAUAAAADICAIAAAAWZq/8AAADMUlEQVR42u3csa3CMBRAUe9DwRQskzpFdmCILMMAqVgCKgokqDIAAhmBsc070umRnt/9kfAPabPdAZ1KRgACBgQMCBgEDAgYEDAgYIgX8Pl0aZDDAwGDgAUMAhYwCBgELGAQsIBBwAIG/8gBAgYEDAgYBAwIGBAwIGAQMNBwwPfbFeiUgEHAgIABAYOAAQEDAgYEDAIGBAwIGAQMCBgQMCBgEPAr0zjwA9YUAQsYAQtYwAgYASNgASNgAQsYASNgBIyAEbCAEbCABYyAETACFjB4mQEEDAgYEDAIGBAwIGBAwCDg547LAZoiYAEjYAGDgAUMAhYwAhYwIGBAwICAQcCAb6HxbTACRsACFjACFjACRsAIGN9Cg4ABAQMCBgEDAgYEDAgYBAwIGBAwIGAQMCBgQMAg4Hd56xXqvj79acD+BJoGFTdHwAJGwJgGAhYwNkfAAkbAVtY0iBnwNA7dKX0MPc6k5WkLWMACFrCABSxgAQtYwAIWsIAFLGABC1jAAnaN5BhAwALG5ghYwAjYypoGAnYMIGABI2ArK2DiBgz4TSxPYGyOgAWMgK2saSBgxwACFjA2R8ACRsC5Hxzqe/zMY3BT8t1pC1jAAhawgAUsYAELWMACFrCABSxgAQtYwAJ2jeQYQMACxuYIWMAI2MqaBgJ2DCBgASNgKytg4gYM+E0sT2BsjoAFjICtrGkgYMcAAhYwNkfAAkbAuR/sdcJH8375M8ITsIAFjIAFLGABC1jAAhawgAWMgAUsYAG7RnKNhICtrGkgYMcAAhYwNkfAAkbAVtY0ELBjwObUCRjwm1iewNgcAQsYAVtZ00DAjgEELGBsjoAFjIBzP9jrhK7cSk9bwAIWsIAFLGABC1jAAhawgAUsYAELWMACFrBrJMcAAhYwNkfAAkbAVtY0ELBjAAELGAFbWQETN2DAb2J5AmNzBCxgBGxlTQMBOwYQsICxOQIWMALO/WCvE7py8zqhgAUsYAELWMACFrCABSxgAQsYAQtYwAIWsGsk10gI2AGYBgIWMDZHwAJGwFbWNBCwYwABCxibUypgoOKtePL3D/olYBAwIGBAwCBgQMBAOSsWASAMqb9ZGgAAAABJRU5ErkJggg==",
  ),
  (c) => c.charCodeAt(0),
);
const rota = new TextEncoder().encode(
  "Week 49: Dana (backup: Sam)\nWeek 50: Sam (backup: Dana)\nWeek 51: Ivo (backup: Dana)\nWeek 52: no one, the office is closed\n",
);

/** The cell as it stands at `now`, for the domain the console was opened on. */
export function cell(now: number, domain: string): Cell {
  const at = (ago: number) => new Date(now - ago).toISOString();
  // A day from today, as a review-by date.
  const day = (n: number) => new Date(now + n * DAY).toISOString().slice(0, 10);
  const ready: S["Condition"][] = [
    { type: "Ready", status: "True", reason: "Healthy" },
  ];

  const app = (
    name: string,
    title: string,
    version: string,
    source: object,
    groups: string[] = [],
    more: Partial<S["App"]> = {},
  ): S["App"] => ({
    name,
    uid: `uid-${name}`,
    title,
    version,
    runningVersion: version,
    phase: "Ready",
    url: `https://${name}.${domain}`,
    groups,
    lastBackup: { name: `${name}-nightly-0`, at: at(5 * HOUR) },
    restoreTest: {
      at: at(2 * DAY),
      backup: `${name}-nightly-2`,
      passed: true,
      message: "the copy came up healthy",
    },
    conditions: ready,
    ports: [],
    hosts: [],
    clients: [],
    data: { size: "8Gi", volumes: 2, copied: 0, secondCopy: "Off" },
    spec: {
      title,
      version,
      source,
      access: { subdomain: name, auth: { mode: "oidc" } },
    },
    ...more,
  });

  // Ports besides the web address (E-214), one of each state; forgejo's
  // ssh port is declared but not yet handled by the operator.
  const meetSource = {
    image: { repository: "docker.io/livekit/livekit-server" },
  };
  const meetPorts = [
    {
      name: "media",
      description: "Calls from browsers and phones",
      port: 7882,
      protocol: "UDP",
    },
    {
      name: "rtc-tcp",
      description: "Calls where a network blocks UDP",
      port: 7881,
      protocol: "TCP",
    },
    {
      name: "turns",
      description: "TURN over TLS for strict networks",
      port: 5349,
      protocol: "TCP",
    },
    {
      name: "whip",
      description: "Streams from OBS and other encoders",
      port: 8085,
      protocol: "TCP",
      targetPort: 8080,
      service: "{{ .app.name }}-ingress",
    },
  ];
  const nextcloudSource = {
    helm: {
      repo: "https://nextcloud.github.io/helm",
      chart: "nextcloud",
      version: "9.1.4",
    },
  };
  const forgejoSource = {
    helm: {
      repo: "oci://code.forgejo.org/forgejo-helm",
      chart: "forgejo",
      version: "17.3.2",
    },
  };

  const apps = [
    app("forgejo", "Forgejo", "15.0.11", forgejoSource, ["engineering"], {
      spec: {
        title: "Forgejo",
        version: "15.0.11",
        source: forgejoSource,
        access: {
          subdomain: "forgejo",
          auth: { mode: "oidc" },
          ports: [
            {
              name: "ssh",
              description: "Git over SSH",
              port: 2222,
              protocol: "TCP",
              service: "{{ .app.name }}-ssh",
            },
          ],
        },
      },
    }),
    app("meet", "Meet", "1.9.4", meetSource, [], {
      // TURN over TLS rides port 443 on a name of its own (E-228).
      spec: {
        title: "Meet",
        version: "1.9.4",
        source: meetSource,
        access: {
          subdomain: "meet",
          auth: { mode: "oidc" },
          ports: meetPorts,
          hosts: [
            { name: "turn", subdomain: "meet-turn", kind: "tcp", port: 5349 },
          ],
        },
      },
      hosts: [{ name: "turn", address: `meet-turn.${domain}:443` }],
      ports: [
        { name: "media", state: "Open", address: "203.0.113.7" },
        { name: "rtc-tcp", state: "Open", address: "203.0.113.7" },
        {
          name: "turns",
          state: "Blocked",
          message:
            "the cell's machine listens on port 5349/tcp itself: opened, the app would take its traffic; pick another port",
        },
        {
          name: "whip",
          state: "Waiting",
          message: "waiting for service meet-ingress",
        },
      ],
    }),
    // A second copy of its data on another machine (E-244).
    // On the company's own domain (E-330): live, issuing, waiting for DNS.
    app("nextcloud", "Nextcloud", "33.0.2", nextcloudSource, [], {
      url: "https://files.example.com",
      spec: {
        title: "Nextcloud",
        version: "33.0.2",
        source: nextcloudSource,
        secondCopy: true,
        access: {
          subdomain: "nextcloud",
          auth: { mode: "oidc" },
          domain: "files.example.com",
        },
      },
      // Its copies in two sites (E-350).
      data: {
        size: "40Gi",
        volumes: 3,
        copied: 3,
        secondCopy: "On",
        machines: ["m2", "m3"],
      },
      domain: {
        name: "files.example.com",
        state: "Live",
        record: { type: "A", name: "files.example.com", value: "203.0.113.7" },
      },
      // Its phone and desktop apps sign in with clients of their own (E-331).
      clients: [
        {
          name: "mobile",
          clientId: "nextcloud_mobile",
          issuer: `https://auth.${domain}/realms/cell`,
        },
        {
          name: "desktop",
          clientId: "nextcloud_desktop",
          issuer: `https://auth.${domain}/realms/cell`,
        },
      ],
    }),
    app(
      "memos",
      "Memos",
      "0.28.1",
      { image: { repository: "ghcr.io/usememos/memos" } },
      [],
      {
        restoreTest: {
          at: at(26 * HOUR),
          backup: "memos-nightly-1",
          passed: false,
          message:
            "the copy was not healthy within 1h0m0s: NeedsAttention, migration 0042 failed",
        },
        spec: {
          title: "Memos",
          version: "0.28.1",
          source: { image: { repository: "ghcr.io/usememos/memos" } },
          access: {
            subdomain: "memos",
            auth: { mode: "oidc" },
            domain: "notes.example.com",
          },
        },
        domain: {
          name: "notes.example.com",
          state: "Issuing",
          message: "Issuing certificate as Secret does not exist",
          record: {
            type: "A",
            name: "notes.example.com",
            value: "203.0.113.7",
          },
        },
      },
    ),
    app(
      "paperless",
      "Paperless-ngx",
      "2.21.0",
      { image: { repository: "ghcr.io/paperless-ngx/paperless-ngx" } },
      ["finance"],
      {
        spec: {
          title: "Paperless-ngx",
          version: "2.21.0",
          source: {
            image: { repository: "ghcr.io/paperless-ngx/paperless-ngx" },
          },
          placement: { site: "helsinki", sensitive: true },
          access: {
            subdomain: "paperless",
            auth: { mode: "oidc" },
            domain: "docs.example.com",
          },
        },
        domain: {
          name: "docs.example.com",
          state: "Waiting",
          message: "DNS does not point docs.example.com at the cell yet",
          record: { type: "A", name: "docs.example.com", value: "203.0.113.7" },
        },
        // Stays in Helsinki, on trusted machines (E-350).
        data: {
          size: "8Gi",
          volumes: 2,
          copied: 0,
          secondCopy: "Off",
          machines: ["m3"],
        },
      },
    ),
    app(
      "vaultwarden",
      "Vaultwarden",
      "1.36.0",
      { image: { repository: "ghcr.io/dani-garcia/vaultwarden" } },
      [],
      {
        phase: "NeedsAttention",
        conditions: [
          {
            type: "Ready",
            status: "False",
            reason: "Unhealthy",
            message:
              "The health check fails: GET /alive answers 500 since the container restarted.",
          },
        ],
      },
    ),
    app(
      "outline",
      "Outline",
      "1.4.0",
      { image: { repository: "docker.io/outlinewiki/outline" } },
      [],
      {
        phase: "Updating",
        runningVersion: "1.3.2",
        conditions: [
          { type: "Ready", status: "True", reason: "Healthy" },
          { type: "Progressing", status: "True", reason: "Updating" },
        ],
      },
    ),
    // A personal app: its owner's alone, removed when nobody opens it (E-189, E-192).
    app(
      "standup",
      "standup",
      "a41f9c2",
      { image: { repository: `registry.cell-system/apps/standup` } },
      [],
      { owner: "lea", expiresAt: at(-12 * DAY), lastBackup: null },
    ),
  ];

  const catalog: S["CatalogEntry"][] = [
    {
      name: "forgejo",
      title: "Forgejo",
      version: "15.0.11",
      source: "helm",
      auth: "oidc",
      subdomain: "forgejo",
    },
    {
      name: "memos",
      title: "Memos",
      version: "0.28.1",
      source: "image",
      auth: "oidc",
      subdomain: "memos",
    },
    {
      name: "nextcloud",
      title: "Nextcloud",
      version: "33.0.2",
      source: "helm",
      auth: "oidc",
      subdomain: "nextcloud",
    },
    {
      name: "whoami",
      title: "Whoami",
      version: "1.11.0",
      source: "image",
      auth: "proxy",
      subdomain: "whoami",
    },
  ];

  const change = (
    name: string,
    a: string,
    action: S["ChangeRequest"]["action"],
    phase: S["ChangeRequest"]["phase"],
    ago: number,
    more: Partial<S["ChangeRequest"]> = {},
  ): S["ChangeRequest"] => {
    const open =
      phase === "WaitingForApproval" ||
      phase === "Running" ||
      phase === "Pending";
    return {
      name,
      app: a,
      action,
      requester: { kind: "Human", name: "anna" },
      reason: "",
      risk: "low",
      patch: null,
      approval: { required: false, at: null },
      phase,
      createdAt: at(ago),
      startedAt: phase === "WaitingForApproval" ? null : at(ago - MIN),
      finishedAt: open ? null : at(ago - 4 * MIN),
      checks: [],
      mayDecide: phase === "WaitingForApproval",
      ...(phase === "WaitingForApproval" && action !== "install"
        ? { revision: `${a}-uid/1` }
        : {}),
      checkedFrom: null,
      rollback:
        action === "update"
          ? { kind: "restore", loses: ["database", "volume:data"] }
          : { kind: "none" },
      ...more,
    };
  };

  const changes = [
    change(
      "nextcloud-memory-7k2p",
      "nextcloud",
      "update",
      "WaitingForApproval",
      18 * MIN,
      {
        requester: { kind: "Agent", name: "ops" },
        reason:
          "Nextcloud was ended four times in 24 hours for using more than its 512 MiB (OOMKilled, step 4). The preview generator peaks near 700 MiB. This raises the limit to 1 GiB; m2 has 9 GiB free.",
        patch: {
          source: {
            helm: {
              values: {
                resources: {
                  limits: { memory: "1Gi" },
                  requests: { memory: "640Mi" },
                },
              },
            },
          },
        },
        approval: { required: true, at: null },
        task: "diagnose-nextcloud-x4mq",
        rollback: { kind: "restore", loses: ["database", "chart"] },
        tried: {
          change: "nextcloud-copy-update-r2d4",
          phase: "Succeeded",
          checks: [
            {
              kind: "noRestarts",
              for: 3600,
              state: "Passed",
              observed: 0,
              before: 4,
              at: at(25 * MIN),
            },
            {
              kind: "memoryBelow",
              max: 900 * 1024 * 1024,
              for: 3600,
              state: "Passed",
              observed: 702 * 1024 * 1024,
              before: 512 * 1024 * 1024,
              at: at(25 * MIN),
            },
          ],
        },
      },
    ),
    change("meet-ports-4hd2", "meet", "update", "WaitingForApproval", 9 * MIN, {
      reason: "Opens UDP 5060 (sip), from the console",
      rollback: { kind: "spec" },
      patch: {
        access: {
          ports: [
            ...meetPorts,
            {
              name: "sip",
              description: "Phone calls through a SIP trunk",
              port: 5060,
              protocol: "UDP",
            },
          ],
        },
      },
      approval: { required: true, at: null },
    }),
    change(
      "n8n-install-2k8w",
      "n8n",
      "install",
      "WaitingForApproval",
      4 * MIN,
      {
        reason:
          "Finance asked for invoice workflows; n8n from the catalog, open to finance only.",
        patch: {
          title: "n8n",
          version: "1.82.1",
          source: { image: { repository: "n8nio/n8n" } },
          access: {
            subdomain: "n8n",
            port: 5678,
            auth: { mode: "proxy" },
            groups: ["finance"],
          },
          needs: {
            database: { engine: "postgres", size: "2Gi" },
            volumes: [{ name: "data", size: "5Gi" }],
            credentials: [{ name: "SMTP_PASSWORD" }],
            models: "default",
          },
        },
        approval: { required: true, at: null },
      },
    ),
    change("outline-update-9c1d", "outline", "update", "Running", 6 * MIN, {
      reason: "New release with the fix for shared links.",
      patch: { version: "1.4.0" },
      approval: {
        required: true,
        decision: "Approved",
        by: "anna",
        at: at(5 * MIN),
      },
      backup: "outline-pre-update-9c1d",
    }),
    change("forgejo-update-3fd8", "forgejo", "update", "Succeeded", 26 * HOUR, {
      patch: { version: "15.0.11" },
      reason: "Security release.",
      approval: {
        required: true,
        decision: "Approved",
        by: "anna",
        at: at(26 * HOUR - 30_000),
      },
      backup: "forgejo-pre-update-3fd8",
      checks: [
        {
          kind: "memoryBelow",
          max: GB,
          for: 900,
          state: "Passed",
          observed: 0.6 * GB,
          before: 0.58 * GB,
          at: at(26 * HOUR - 19 * MIN),
        },
        {
          kind: "noRestarts",
          for: 900,
          state: "Passed",
          observed: 0,
          before: 0,
          at: at(26 * HOUR - 19 * MIN),
        },
      ],
      checkedFrom: at(26 * HOUR - 4 * MIN),
    }),
    change(
      "nextcloud-update-3f8a",
      "nextcloud",
      "update",
      "Succeeded",
      4 * DAY,
      {
        patch: { version: "33.0.2" },
        reason: "Maintenance release.",
        approval: {
          required: true,
          decision: "Approved",
          by: "anna",
          at: at(4 * DAY - 30_000),
        },
        backup: "nextcloud-pre-update-3f8a",
      },
    ),
    change(
      "paperless-restart-b7aa",
      "paperless",
      "restart",
      "Succeeded",
      2 * DAY,
      {
        requester: { kind: "Operator", name: "operator" },
        reason: "The consumer stopped taking files; a restart clears it.",
      },
    ),
    change("memos-restart-9d2e", "memos", "restart", "Succeeded", DAY, {
      requester: { kind: "Agent", name: "ops" },
      reason: "Memos stopped answering; a restart clears it.",
      approval: {
        required: true,
        decision: "Approved",
        by: "policy:autonomy",
        at: at(DAY - 10_000),
      },
    }),
    change("memos-access-51ce", "memos", "update", "Rejected", 3 * DAY, {
      requester: { kind: "Agent", name: "ops" },
      risk: "medium",
      reason: "An ask wanted Memos open to everyone without sign-in.",
      patch: { access: { auth: { mode: "none" } } },
      approval: {
        required: true,
        decision: "Rejected",
        by: "anna",
        at: at(3 * DAY - 20 * MIN),
        reason: "Memos holds private notes: it stays behind sign-in.",
      },
      startedAt: null,
    }),
    change(
      "vaultwarden-update-0e4b",
      "vaultwarden",
      "update",
      "RolledBack",
      5 * DAY,
      {
        patch: { version: "1.36.1" },
        message:
          "The health check failed after the update; the state from before is back.",
        approval: {
          required: true,
          decision: "Approved",
          by: "jonas",
          at: at(5 * DAY - MIN),
        },
        backup: "vaultwarden-pre-update-0e4b",
        restore: "vaultwarden-rollback-0e4b",
      },
    ),
    change("outline-install-77a0", "outline", "install", "Succeeded", 9 * DAY, {
      requester: { kind: "Agent", name: "packer" },
      reason: "Packaged from the project's Compose file.",
      approval: {
        required: true,
        decision: "Approved",
        by: "anna",
        at: at(9 * DAY - 5 * MIN),
      },
    }),
    change(
      "paperless-access-2d19",
      "paperless",
      "update",
      "Succeeded",
      12 * DAY,
      {
        patch: { access: { groups: ["finance"] } },
        reason: "Only finance reads the invoices.",
      },
    ),
    change(
      "nextcloud-restore-c0de",
      "nextcloud",
      "restore",
      "Succeeded",
      17 * DAY,
      {
        restores: "nextcloud-nightly-3",
        reason: "A folder was removed by mistake.",
        approval: {
          required: true,
          decision: "Approved",
          by: "anna",
          at: at(17 * DAY - 2 * MIN),
        },
      },
    ),
    change("memos-install-a1f3", "memos", "install", "Succeeded", 24 * DAY),
    // A busy day: the agents tuned every app at once, so the chart must scale.
    ...Array.from({ length: 48 }, (_, i) =>
      change(
        `tune-${i}`,
        apps[i % apps.length]!.name,
        "update",
        i % 9 === 4 ? "RolledBack" : i % 13 === 7 ? "Rejected" : "Succeeded",
        6 * DAY + i * 7 * MIN,
        {
          requester: { kind: "Agent", name: "ops" },
          reason: "Resource limits follow the last week of use.",
        },
      ),
    ),
    ...Array.from({ length: 14 }, (_, i) =>
      change(
        `restart-${i}`,
        apps[i % apps.length]!.name,
        "restart",
        i === 5 ? "Failed" : "Succeeded",
        2 * DAY + 3 * HOUR + i * 11 * MIN,
        { requester: { kind: "Operator", name: "operator" } },
      ),
    ),
  ];

  const backups = apps.flatMap((a) =>
    // A night each for two weeks; Outline came nine days ago.
    Array.from(
      { length: a.name === "outline" ? 9 : 14 },
      (_, d): S["Backup"] => ({
        name: `${a.name}-nightly-${d}`,
        app: a.name,
        reason: "nightly",
        phase:
          (a.name === "paperless" && d === 2) || (a.name === "memos" && d === 0)
            ? "Failed"
            : "Completed",
        message:
          a.name === "paperless" && d === 2
            ? "The target did not answer in time."
            : a.name === "memos" && d === 0
              ? "volumes: restic: unable to create lock in backend: context deadline exceeded"
              : undefined,
        createdAt: at(5 * HOUR + d * DAY + 4 * MIN),
        completedAt: at(5 * HOUR + d * DAY),
      }),
    ),
  );

  const node = (name: string, more: Partial<S["Node"]>): S["Node"] => ({
    name,
    role: "agent",
    ready: true,
    since: at(21 * DAY),
    address: "10.0.0.1",
    cpu: 8,
    memory: 32 * GB,
    disk: 480 * GB,
    cpuUsed: 1.4,
    memoryUsed: 13 * GB,
    diskUsed: 168 * GB,
    apps: [],
    system: false,
    os: "Ubuntu 24.04.3 LTS",
    arch: "amd64",
    version: "v1.34.2+k3s1",
    joined: at(40 * DAY),
    ...more,
  });
  const nodes = [
    node("m1", {
      role: "server",
      site: "frankfurt",
      trusted: true,
      system: true,
      address: "10.0.0.11",
      apps: ["forgejo", "memos"],
      cpuUsed: 2.1,
      memoryUsed: 17 * GB,
      diskUsed: 202 * GB,
      diskGrowth: 180 * 1024 ** 2,
    }),
    node("m2", {
      site: "frankfurt",
      address: "10.0.0.12",
      apps: ["nextcloud", "outline"],
      cpuUsed: 3.3,
      memoryUsed: 23 * GB,
      diskUsed: 317 * GB,
      diskGrowth: 1.4 * GB,
    }),
    node("m3", {
      site: "helsinki",
      trusted: true,
      arch: "arm64",
      address: "10.0.0.13",
      apps: ["paperless", "vaultwarden"],
      cpu: 4,
      memory: 16 * GB,
      disk: 240 * GB,
      cpuUsed: 0.6,
      memoryUsed: 6 * GB,
      diskUsed: 209 * GB,
      joined: at(12 * DAY),
      since: at(12 * DAY),
    }),
    // Away for two hours: an admin may declare it gone (E-229).
    node("m4", {
      address: "10.0.0.14",
      ready: false,
      apps: [],
      cpuUsed: undefined,
      memoryUsed: undefined,
      diskUsed: undefined,
      cpu: 4,
      memory: 16 * GB,
      disk: 240 * GB,
      joined: at(20 * DAY),
      since: at(2 * 3600_000),
    }),
  ];

  const task = (
    name: string,
    kind: S["Task"]["kind"],
    a: string,
    phase: S["Task"]["phase"],
    ago: number,
    more: Partial<Cell["tasks"][number]> = {},
  ): Cell["tasks"][number] => ({
    name,
    kind,
    app: a,
    input: "",
    requester: { kind: "Human", name: "anna" },
    phase,
    assignee: kind === "package" ? "packer" : "ops",
    createdAt: at(ago),
    startedAt: at(ago - 5_000),
    finishedAt:
      phase === "Running" || phase === "Pending" ? null : at(ago - 3 * MIN),
    result: "",
    answer: null,
    reply: null,
    queued: [],
    proposal: null,
    stopped: null,
    steps: [],
    attempt: 0,
    ...more,
  });
  const tasks = [
    task("diagnose-cell-1764756000", "diagnose", "", "Running", 4 * MIN, {
      requester: { kind: "Operator", name: "cell-operator" },
      input:
        "Cause: the cell is degraded since 2026-12-03T10:00:00Z: m3: app-paperless/paperless-7d9f4 does not stop\n\nThe findings of the cell's health checks then (cellHealth has them as they are now):\nfail runtime/m3 (machine, m3 since 2026-12-03T09:50:00Z): app-paperless/paperless-7d9f4 does not stop",
      steps: [{ at: at(3 * MIN), call: "GET /v0/health" }],
    }),
    task("ask-m3-disk-p9wn", "ask", "", "Running", 2 * MIN, {
      input: "What fills m3?",
      steps: [
        { at: at(110_000), call: "GET /v0/nodes" },
        { at: at(95_000), call: "GET /v0/nodes/m3/usage?range=7d" },
        { at: at(70_000), call: "GET /v0/apps/paperless/pods" },
        { at: at(20_000), call: "GET /v0/apps/paperless/backups" },
      ],
    }),
    // Ops asked another agent, which asks Ops back (E-170): not a question for a person.
    task(
      "ask-paperless-backups-r2kd",
      "ask",
      "paperless",
      "WaitingForInput",
      MIN,
      {
        input: "Which Paperless backups can go to free disk on m3?",
        requester: { kind: "Human", name: "anna" },
        assignee: "backups",
        agent: "backups",
        parent: "ask-m3-disk-p9wn",
        result: "Keep the last 7 nights or the last 14?",
      },
    ),
    // Ops proposes a setting only a person applies, with its password (E-202).
    task("ask-mail-setup-k7vb", "ask", "", "WaitingForInput", 6 * MIN, {
      input:
        "Set up mail so the apps can send invites. Our server is smtp.mailbox.org.",
      result:
        "I propose mailbox.org as the cell's mail server. Approve it and enter the password of cell@example.com.",
      steps: [
        { at: at(5 * MIN), call: "GET /v0/mail" },
        { at: at(4 * MIN), call: "PUT /v0/mail" },
      ],
      proposal: {
        operation: "setMail",
        values: {
          host: "smtp.mailbox.org",
          port: 465,
          username: "cell@example.com",
          from: "cell@example.com",
          tls: true,
        },
        credentials: ["password"],
        step: 2,
        at: at(4 * MIN),
      },
    }),
    // Ops proposes a model the cell runs for an app; an admin approves it (E-282).
    task("ask-wiki-model-m8qe", "ask", "wiki", "WaitingForInput", 3 * MIN, {
      input:
        "Wiki should summarize pages with a model of our own, not a provider's.",
      result:
        "I propose to run Qwen3 8B in the cell as cell-qwen8, 7 GiB a copy, two copies so two summaries run at once. Wiki then names cell-qwen8 in needs.models.",
      steps: [
        { at: at(3 * MIN), call: "GET /v0/models/room" },
        { at: at(2 * MIN), call: "PUT /v0/models/cell/qwen8" },
      ],
      proposal: {
        operation: "setCellModel",
        values: {
          name: "qwen8",
          file: "https://huggingface.co/Qwen/Qwen3-8B-GGUF/resolve/7c41481f57cb95916b40956ab2f0b9ef8fc5a2fe/Qwen3-8B-Q4_K_M.gguf",
          memory: "7Gi",
          replicas: 2,
        },
        credentials: [],
        step: 2,
        at: at(2 * MIN),
      },
    }),
    // Ops proposes a call of a tool not marked read-only; it goes once (E-203).
    task("ask-wiki-edit-r2dn", "ask", "", "WaitingForInput", 9 * MIN, {
      input: "Put the new on-call rota on the wiki page On call.",
      attachments: [
        {
          id: "f-wiki-shot",
          name: "on-call-page.png",
          mediaType: "image/png",
          size: wikiShot.length,
        },
        {
          id: "f-rota",
          name: "rota-december.txt",
          mediaType: "text/plain",
          size: rota.length,
        },
      ],
      result:
        "I propose to replace the rota on the wiki page On call. Approve it and I check the page.",
      steps: [
        { at: at(8 * MIN), call: "POST /v0/mcp-servers/wiki/tools/read_page" },
        { at: at(7 * MIN), call: "POST /v0/mcp-servers/wiki/tools/edit_page" },
      ],
      proposal: {
        operation: "callMCPTool",
        values: {
          server: "wiki",
          tool: "edit_page",
          arguments: '{"page":"On call","text":"Week 49: Dana. Week 50: Sam."}',
          endpoint: "k3v9q2",
        },
        credentials: [],
        step: 2,
        at: at(7 * MIN),
      },
    }),
    task(
      "package-plane-h3tz",
      "package",
      "plane",
      "WaitingForInput",
      40 * MIN,
      {
        input:
          "services:\n  web:\n    image: makeplane/plane-frontend:v1.2.0\n  api:\n    image: makeplane/plane-backend:v1.2.0\n  redis:\n    image: valkey/valkey:8\n",
        result:
          "The Compose file brings its own Valkey. Shall Plane use the one the platform runs, which is backed up with the cell, or keep its own?",
        steps: [
          { at: at(39 * MIN), call: "GET /v0/catalog" },
          { at: at(38 * MIN), call: "GET /v0/catalog/outline" },
        ],
      },
    ),
    task(
      "diagnose-nextcloud-x4mq",
      "diagnose",
      "nextcloud",
      "Succeeded",
      22 * MIN,
      {
        requester: { kind: "Operator", name: "operator" },
        input: "nextcloud restarted 4 times in 24 hours",
        result:
          "Nextcloud runs out of memory when it makes previews. I propose to raise its limit to 1 GiB.",
        answer: {
          summary:
            "Nextcloud was ended four times because it needed more memory than its **512 MiB** limit. Raising the limit to **1 GiB** stops this; the machine has the room.",
          understood:
            "Find out why Nextcloud restarted four times since yesterday and what stops it.",
          findings: [
            {
              claim:
                "The container was ended for using more than its 512 MiB limit (OOMKilled), each time while the preview generator ran.",
              status: "confirmed",
              steps: [2, 4],
              quote:
                "Last State: Terminated, Reason: OOMKilled, Exit Code: 137",
            },
            {
              claim:
                "The database is not the cause: it answered in under 5 ms during all four restarts.",
              status: "ruledOut",
              steps: [5],
            },
            {
              claim:
                "The last update is not the cause: the restarts began two days after it.",
              status: "ruledOut",
              steps: [3],
            },
            {
              claim:
                "A user uploaded a few thousand photos on Monday, which the previews are still working through.",
              status: "suspected",
            },
          ],
          affected: ["Nextcloud", "Previews of new photos"],
          healthy: [
            { what: "Machine m2, with 9 GiB of memory free", steps: [6] },
            { what: "The other apps on m2" },
          ],
          unchecked: ["The sync clients on people's phones"],
          options: [
            {
              title: "Raise the memory limit to 1 GiB",
              why: "Covers the measured peak of 700 MiB with room to spare. m2 has 9 GiB free. Rolls back by itself if the health check fails.",
              change: "nextcloud-memory-7k2p",
              recommended: true,
              risk: "low",
              effort: "About 2 minutes, Nextcloud restarts once",
              done: "No restart for a day while previews run",
            },
            {
              title: "Make previews at night only",
              why: "Keeps the limit, but people see no previews of new files until the next morning.",
              risk: "low",
              effort: "A minute, no restart",
              done: "The preview job runs only between 1 and 5 at night",
            },
          ],
          // The API adds read to each block from its step (E-126).
          blocks: [
            {
              id: "state",
              component: "AppState",
              step: 1,
              read: {
                operation: "getApp",
                params: { name: "nextcloud" },
                at: at(21 * MIN + 50_000),
              },
            },
            {
              id: "memory",
              component: "UsageChart",
              step: 5,
              figure: "memory",
              title: "Memory this week",
              read: {
                operation: "appUsage",
                params: { name: "nextcloud", range: "7d" },
                at: at(20 * MIN + 30_000),
              },
            },
            {
              id: "crash",
              component: "LogExcerpt",
              step: 4,
              find: "SIGKILL",
              title: "The end of the run before",
              read: {
                operation: "appLogs",
                params: { name: "nextcloud", previous: "true" },
                at: at(21 * MIN),
              },
            },
            {
              id: "oom",
              component: "Events",
              step: 8,
              find: "out of memory",
              read: {
                operation: "appEvents",
                params: { name: "nextcloud" },
                at: at(19 * MIN),
              },
            },
            {
              id: "box",
              component: "Containers",
              step: 2,
              container: "nextcloud",
              read: {
                operation: "listPods",
                params: { name: "nextcloud" },
                at: at(21 * MIN + 40_000),
              },
            },
          ],
        },
        steps: [
          { at: at(21 * MIN + 50_000), call: "GET /v0/apps/nextcloud" },
          { at: at(21 * MIN + 40_000), call: "GET /v0/apps/nextcloud/pods" },
          { at: at(21 * MIN + 25_000), call: "GET /v0/changes?app=nextcloud" },
          {
            at: at(21 * MIN),
            call: "GET /v0/apps/nextcloud/logs?previous=true",
          },
          {
            at: at(20 * MIN + 30_000),
            call: "GET /v0/apps/nextcloud/usage?range=7d",
          },
          { at: at(20 * MIN), call: "GET /v0/nodes" },
          { at: at(19 * MIN + 30_000), call: "PATCH /v0/apps/nextcloud" },
          { at: at(19 * MIN), call: "GET /v0/apps/nextcloud/events" },
        ],
        changes: ["nextcloud-memory-7k2p"],
      },
    ),
    task("ask-week-b2rs", "ask", "", "Succeeded", 7 * HOUR, {
      input: "What changed this week?",
      result:
        "Five changes ran this week. Four went through; the Vaultwarden update rolled back by itself.",
      answer: {
        summary:
          "Five changes ran this week and four went through. The Vaultwarden update to `1.36.1` **failed its health check and rolled back by itself**; nothing was lost.\n\n- Forgejo: updated to `15.0.11`, healthy since [step 4]\n- Paperless-ngx: restarted once, healthy\n- vaultwarden-update-0e4b: rolled back, `1.36.0` runs again [step 3]",
        understood:
          "List the changes of the last seven days and say which need a look.",
        findings: [
          {
            claim:
              "Forgejo was updated to 15.0.11 and Paperless-ngx restarted; both passed their health checks.",
            status: "confirmed",
            steps: [1, 4],
          },
          {
            claim:
              "Vaultwarden 1.36.1 did not pass its health check; version 1.36.0 is back.",
            status: "confirmed",
            steps: [1, 3],
          },
        ],
        blocks: [
          {
            id: "rollback",
            component: "Change",
            step: 3,
            title: "The update that rolled back",
            read: {
              operation: "getChange",
              params: { name: "vaultwarden-update-0e4b" },
              at: at(7 * HOUR - 40_000),
            },
          },
          {
            id: "forgejo",
            component: "Change",
            step: 4,
            read: {
              operation: "getChange",
              params: { name: "forgejo-update-3fd8" },
              at: at(7 * HOUR - 50_000),
            },
          },
        ],
      },
      steps: [
        { at: at(7 * HOUR - 10_000), call: "GET /v0/changes" },
        { at: at(7 * HOUR - 25_000), call: "GET /v0/apps/vaultwarden" },
        {
          at: at(7 * HOUR - 40_000),
          call: "GET /v0/changes/vaultwarden-update-0e4b",
        },
        {
          at: at(7 * HOUR - 50_000),
          call: "GET /v0/changes/forgejo-update-3fd8",
        },
      ],
    }),
    task(
      "diagnose-paperless-m0vc",
      "diagnose",
      "paperless",
      "Failed",
      2 * DAY,
      {
        requester: { kind: "Operator", name: "operator" },
        input: "paperless does not take new files",
        result: "",
        stopped: { by: "jonas", at: at(2 * DAY - 2 * MIN) },
        steps: [
          { at: at(2 * DAY - 30_000), call: "GET /v0/apps/paperless/pods" },
        ],
      },
    ),
  ];

  const text = (t: string) => [{ mediaType: "text/plain" as const, text: t }];
  const items: Cell["items"] = {
    "diagnose-nextcloud-x4mq": (
      [
        {
          type: "message",
          role: "user",
          parts: text(
            "Diagnose the app nextcloud. The operator saw: nextcloud restarted 4 times in 24 hours.",
          ),
        },
        {
          type: "reasoning",
          text: "Restarts without a change usually mean a failing probe or the memory limit. The pods say which.",
        },
        {
          type: "function_call",
          callId: "c1",
          name: "get_app",
          arguments: '{"name":"nextcloud"}',
        },
        {
          type: "function_call_output",
          callId: "c1",
          output:
            '[step 1] {"name":"nextcloud","phase":"Ready","version":"33.0.2"}',
        },
        {
          type: "function_call",
          callId: "c2",
          name: "list_pods",
          arguments: '{"name":"nextcloud"}',
        },
        {
          type: "function_call_output",
          callId: "c2",
          output:
            '[step 2] [{"name":"nextcloud-6d9f7c5b8-xk2lp","containers":[{"name":"nextcloud","restarts":4,"lastExit":{"reason":"OOMKilled","exitCode":137}}]}]',
        },
        {
          type: "function_call",
          callId: "c3",
          name: "list_changes",
          arguments: '{"app":"nextcloud"}',
        },
        {
          type: "function_call_output",
          callId: "c3",
          output: "[step 3] [] in the last 14 days",
        },
        {
          type: "function_call",
          callId: "c4",
          name: "get_logs",
          arguments: '{"name":"nextcloud","previous":true}',
        },
        {
          type: "function_call_output",
          callId: "c4",
          output:
            "[step 4] ... preview:generate-all: 1840 of 3912 files\nKilled",
        },
        {
          type: "message",
          role: "assistant",
          parts: text(
            "Nextcloud runs out of memory when it makes previews. I propose to raise its limit to 1 GiB.",
          ),
        },
      ] satisfies S["TranscriptItem"][]
    ).map((item, seq) => ({ seq, at: at(21 * MIN - seq * 9_000), item })),
    "ask-wiki-edit-r2dn": (
      [
        {
          type: "message",
          role: "user",
          parts: [
            ...text("Put the new on-call rota on the wiki page On call."),
            {
              mediaType: "image/png",
              text: "",
              attachment: "f-wiki-shot",
              name: "on-call-page.png",
            },
            {
              mediaType: "text/plain",
              text: "",
              attachment: "f-rota",
              name: "rota-december.txt",
            },
          ],
        },
        {
          type: "function_call",
          callId: "w1",
          name: "read_page",
          arguments: '{"server":"wiki","page":"On call"}',
        },
        {
          type: "function_call_output",
          callId: "w1",
          output:
            "[step 1] On call: a table of weeks and names, last edited in October.",
        },
        {
          type: "message",
          role: "assistant",
          parts: text(
            "I propose to replace the rota on the wiki page On call. Approve it and I check the page.",
          ),
        },
      ] satisfies S["TranscriptItem"][]
    ).map((item, seq) => ({ seq, at: at(9 * MIN - seq * 20_000), item })),
    // Two turns: a question answered with one click, then the next question.
    "package-plane-h3tz": (
      [
        {
          type: "message",
          role: "user",
          parts: text("Package this Compose file as an app named plane."),
        },
        {
          type: "reasoning",
          text: "Plane needs Postgres, Valkey and object storage. The catalog may already have a package to start from.",
        },
        {
          type: "function_call",
          callId: "p1",
          name: "list_catalog",
          arguments: "{}",
        },
        {
          type: "function_call_output",
          callId: "p1",
          output:
            '[step 1] [{"name":"outline"},{"name":"nextcloud"},{"name":"forgejo"}]',
        },
        {
          type: "function_call",
          callId: "p2",
          name: "ask",
          arguments: JSON.stringify({
            question:
              "Plane stores its files in object storage. Shall it use the cell's storage, which is backed up, or a folder on its machine?",
            options: ["The cell's storage", "A folder on its machine"],
          }),
        },
        {
          type: "function_call_output",
          callId: "p2",
          output: "Asked. The task waits for the reply.",
        },
        {
          type: "message",
          role: "user",
          name: "anna",
          parts: text("The cell's storage"),
        },
        {
          type: "function_call",
          callId: "p3",
          name: "get_catalog_app",
          arguments: '{"name":"outline"}',
        },
        {
          type: "function_call_output",
          callId: "p3",
          output:
            '[step 2] {"name":"outline","uses":["postgres","valkey","s3"]}',
        },
        {
          type: "function_call",
          callId: "p4",
          name: "ask",
          arguments: JSON.stringify({
            question:
              "The Compose file brings its own Valkey. Shall Plane use the one the platform runs, which is backed up with the cell, or keep its own?",
            options: ["Use the platform's Valkey", "Keep its own"],
          }),
        },
        {
          type: "function_call_output",
          callId: "p4",
          output: "Asked. The task waits for the reply.",
        },
      ] satisfies S["TranscriptItem"][]
    ).map((item, seq) => ({ seq, at: at(40 * MIN - seq * 25_000), item })),
    // A follow-up the agent works on now.
    "ask-m3-disk-p9wn": (
      [
        { type: "message", role: "user", parts: text("What fills m3?") },
        {
          type: "function_call",
          callId: "m1",
          name: "list_nodes",
          arguments: "{}",
        },
        {
          type: "function_call_output",
          callId: "m1",
          output: '[step 1] [{"name":"m3","disk":"91% used"}]',
        },
        {
          type: "function_call",
          callId: "m2",
          name: "get_node_usage",
          arguments: '{"node":"m3","range":"7d"}',
        },
        {
          type: "function_call_output",
          callId: "m2",
          output: "[step 2] app-paperless 38 GiB, growing 2 GiB a day",
        },
        {
          type: "function_call",
          callId: "m3",
          name: "answer",
          arguments: JSON.stringify({
            summary:
              "Paperless fills m3: its local backups take 38 GiB and grow by 2 GiB a day.",
          }),
        },
        { type: "function_call_output", callId: "m3", output: "Answered." },
        {
          type: "message",
          role: "user",
          name: "anna",
          parts: text("Can you keep only the last 7 backups?"),
        },
        {
          type: "reasoning",
          text: "The backup schedule lives on the app. Read it before proposing a retention.",
        },
        {
          type: "function_call",
          callId: "m4",
          name: "get_app",
          arguments: '{"name":"paperless"}',
        },
        {
          type: "function_call_output",
          callId: "m4",
          output:
            '[step 3] {"name":"paperless","backup":{"schedule":"0 2 * * *","keep":0}}',
        },
        {
          type: "function_call",
          callId: "m5",
          name: "list_backups",
          arguments: '{"name":"paperless"}',
        },
      ] satisfies S["TranscriptItem"][]
    ).map((item, seq) => ({ seq, at: at(110_000 - seq * 8_000), item })),
  };

  const notes: S["Note"][] = [
    {
      id: "n-01",
      scope: { kind: "cell", name: "" },
      text: "Updates run after 18:00 only; the team works in the apps until then (anna, 2026-11-20).",
      writerKind: "person",
      writer: "anna",
      createdAt: at(9 * DAY),
    },
    {
      id: "n-02",
      scope: { kind: "app", name: "nextcloud" },
      text: "The preview generator peaks near 700 MiB (usage of 7 days, step 5 of diagnose-nextcloud-x4mq).",
      writerKind: "agent",
      writer: "ops",
      task: "diagnose-nextcloud-x4mq",
      createdAt: at(20 * MIN),
    },
    {
      id: "n-03",
      scope: { kind: "app", name: "vaultwarden" },
      text: "1.36.1 fails its health check on this cell: the admin page answers 500 until the config is migrated.",
      writerKind: "agent",
      writer: "ops",
      createdAt: at(5 * DAY),
    },
    {
      id: "n-04",
      scope: { kind: "cell", name: "" },
      text: "m3 is the small machine; do not place new apps there.",
      writerKind: "person",
      writer: "jonas",
      createdAt: at(11 * DAY),
      retiredAt: at(2 * DAY),
      retiredBy: "anna",
    },
  ];

  // What people shared (E-147), newest first; anna is the one signed in.
  const context: Cell["context"] = [
    {
      id: "7",
      title: "Restarting Nextcloud during work hours",
      app: "nextcloud",
      owner: "anna",
      readers: ["*"],
      body: "Restarts only after 18:00: the team edits documents in Nextcloud all day.\nIf it must restart earlier, say so in the team chat ten minutes before.",
      createdAt: at(2 * HOUR),
      updatedAt: at(2 * HOUR),
    },
    {
      id: "6",
      title: "Onboarding a new colleague",
      owner: "jonas",
      readers: ["*"],
      reviewBy: day(60),
      body: "Create the account in Organization, add the department, then send the welcome mail from the template.",
      ref: `https://outline.${domain}/doc/onboarding`,
      createdAt: at(3 * DAY),
      updatedAt: at(DAY),
    },
    {
      id: "5",
      title: "Release checklist for Forgejo",
      app: "forgejo",
      owner: "mira",
      readers: ["group:engineering"],
      reviewBy: day(-3),
      body: "Tag from main only. Wait for the backup of the night before. Announce the release in #engineering.",
      createdAt: at(4 * DAY),
      updatedAt: at(4 * DAY),
    },
    {
      id: "4",
      title: "Restoring a Paperless document",
      app: "paperless",
      owner: "anna",
      readers: ["group:cell-admins", "user:id-jonas"],
      body: "Restore the nightly backup next to the app, copy the one document over, then delete the copy.",
      createdAt: at(6 * DAY),
      updatedAt: at(6 * DAY),
    },
    {
      id: "3",
      title: "Brand guidelines",
      owner: "lea",
      readers: ["*"],
      ref: `https://outline.${domain}/doc/brand`,
      createdAt: at(12 * DAY),
      updatedAt: at(12 * DAY),
    },
    {
      id: "2",
      title: "My notes on the office VPN",
      owner: "anna",
      readers: [],
      body: "The VPN profile lives in Vaultwarden under Office VPN.",
      createdAt: at(20 * DAY),
      updatedAt: at(20 * DAY),
    },
    {
      id: "1",
      title: "Travel expenses",
      app: "outline",
      owner: "anna",
      readers: ["*"],
      externalId: "doc-91",
      kind: "document",
      body: "Book trains over flights below 600 km. Hand in receipts within 30 days.",
      ref: `https://outline.${domain}/doc/travel`,
      createdAt: at(25 * DAY),
      updatedAt: at(25 * DAY),
    },
  ];

  const users: S["User"][] = [
    {
      username: "anna",
      name: "Anna Weber",
      email: "anna@example.com",
      groups: ["cell-admins", "engineering"],
      active: true,
      lastLogin: at(2 * HOUR),
    },
    {
      username: "jonas",
      name: "Jonas Keller",
      email: "jonas@example.com",
      groups: ["cell-admins", "finance"],
      active: true,
      lastLogin: at(DAY),
    },
    {
      username: "mira",
      name: "Mira Schulz",
      email: "mira@example.com",
      groups: ["engineering"],
      active: true,
      lastLogin: at(3 * HOUR),
    },
    {
      username: "tom",
      name: "Tom Brandt",
      email: "tom@example.com",
      groups: ["engineering"],
      active: false,
      lastLogin: at(40 * DAY),
      deleteAt: at(-12 * DAY),
    },
    {
      username: "lea",
      name: "Lea Hoffmann",
      email: "lea@example.com",
      groups: ["finance"],
      active: true,
      lastLogin: at(5 * HOUR),
    },
    {
      username: "paul",
      name: "Paul Richter",
      groups: ["cell-viewers"],
      active: true,
    },
  ];
  const groups: S["Group"][] = [
    "cell-admins",
    "cell-viewers",
    "engineering",
    "finance",
  ].map((name) => ({
    name,
    members: users
      .filter((u) => u.groups.includes(name))
      .map((u) => u.username),
    kind: name.startsWith("cell-") ? "group" : "department",
  }));

  // One healthy pod per app; Nextcloud runs close to its memory limit,
  // Vaultwarden crashes in a loop, Forgejo has two pods, one with a sidecar.
  type Box = S["Pod"]["containers"][number];
  const box = (name: string, image: string, more: Partial<Box> = {}): Box => ({
    name,
    image,
    ready: true,
    restarts: 0,
    state: "running",
    lastExit: null,
    cpuUsed: 0.06,
    memoryUsed: 180 * 1024 ** 2,
    cpuRequest: 0.1,
    cpuLimit: 1,
    memoryRequest: 256 * 1024 ** 2,
    memoryLimit: 512 * 1024 ** 2,
    ...more,
  });
  const pod = (
    name: string,
    age: number,
    containers: Box[],
    more: Partial<S["Pod"]> = {},
  ): S["Pod"] => ({
    name,
    phase: "Running",
    createdAt: at(age),
    containers,
    ...more,
  });
  const pods: Cell["pods"] = Object.fromEntries(
    apps.map((a) => [
      a.name,
      [
        pod(`${a.name}-6d9f7c5b8-xk2lp`, 6 * DAY, [
          box(a.name, `registry.example/${a.name}:${a.version}`),
        ]),
      ],
    ]),
  );
  pods.nextcloud = [
    pod("nextcloud-6d9f7c5b8-xk2lp", 3 * HOUR, [
      box("nextcloud", "registry.example/nextcloud:33.0.2", {
        restarts: 4,
        lastExit: { reason: "OOMKilled", exitCode: 137, at: at(3 * HOUR) },
        cpuUsed: 0.42,
        memoryUsed: 470 * 1024 ** 2,
      }),
    ]),
  ];
  pods.vaultwarden = [
    pod("vaultwarden-5c8b9d7f4-q7wzn", 2 * HOUR, [
      box("vaultwarden", "ghcr.io/dani-garcia/vaultwarden:1.36.0", {
        ready: false,
        restarts: 12,
        state: "waiting",
        reason: "CrashLoopBackOff",
        message:
          "back-off 5m0s restarting failed container=vaultwarden pod=vaultwarden-5c8b9d7f4-q7wzn",
        lastExit: {
          reason: "Error",
          exitCode: 1,
          message: "Error loading config: ADMIN_TOKEN is plain text",
          at: at(4 * MIN),
        },
        cpuUsed: undefined,
        memoryUsed: undefined,
      }),
    ]),
  ];
  pods.forgejo = [
    pod("forgejo-7f6d8c9b5-m4trs", 6 * DAY, [
      box("forgejo", "code.forgejo.org/forgejo/forgejo:15.0.11", {
        cpuUsed: 0.18,
        memoryUsed: 310 * 1024 ** 2,
        memoryLimit: 1024 ** 3,
      }),
      box("metrics", "registry.example/forgejo-exporter:0.4.2", {
        cpuUsed: 0.004,
        memoryUsed: 22 * 1024 ** 2,
        cpuLimit: 0.1,
        memoryLimit: 64 * 1024 ** 2,
        memoryRequest: 32 * 1024 ** 2,
      }),
    ]),
    pod("forgejo-postgresql-0", 6 * DAY, [
      box("postgresql", "docker.io/bitnami/postgresql:17.6.0", {
        cpuUsed: 0.03,
        memoryUsed: 96 * 1024 ** 2,
        memoryLimit: 256 * 1024 ** 2,
      }),
    ]),
  ];

  const events: Cell["events"] = {
    vaultwarden: [
      {
        type: "Warning",
        reason: "BackOff",
        object: "Pod/vaultwarden-5c8b9d7f4-q7wzn",
        message:
          "Back-off restarting failed container vaultwarden in pod vaultwarden-5c8b9d7f4-q7wzn_app-vaultwarden(3f1c2b7e-9a41-4c55-8d2f-6b0e1a7c9d33)",
        count: 48,
        last: at(40_000),
      },
      {
        type: "Warning",
        reason: "Unhealthy",
        object: "Pod/vaultwarden-5c8b9d7f4-q7wzn",
        message:
          "Readiness probe failed: HTTP probe failed with statuscode: 500",
        count: 31,
        last: at(4 * MIN),
      },
      {
        type: "Normal",
        reason: "Pulled",
        object: "Pod/vaultwarden-5c8b9d7f4-q7wzn",
        message:
          'Container image "ghcr.io/dani-garcia/vaultwarden:1.36.0" already present on machine',
        count: 13,
        last: at(4 * MIN + 5_000),
      },
      {
        type: "Normal",
        reason: "Scheduled",
        object: "Pod/vaultwarden-5c8b9d7f4-q7wzn",
        message:
          "Successfully assigned app-vaultwarden/vaultwarden-5c8b9d7f4-q7wzn to m2",
        count: 1,
        last: at(2 * HOUR),
      },
    ],
    forgejo: [
      {
        type: "Normal",
        reason: "Pulled",
        object: "Pod/forgejo-7f6d8c9b5-m4trs",
        message:
          'Container image "code.forgejo.org/forgejo/forgejo:15.0.11" already present on machine',
        count: 1,
        last: at(6 * DAY),
      },
    ],
    nextcloud: [
      {
        type: "Warning",
        reason: "OOMKilling",
        object: "Pod/nextcloud-6d9f7c5b8-xk2lp",
        message: "Memory cgroup out of memory: killed process 2211 (php-fpm)",
        count: 4,
        last: at(3 * HOUR),
      },
      {
        type: "Normal",
        reason: "Started",
        object: "Pod/nextcloud-6d9f7c5b8-xk2lp",
        message: "Started container nextcloud",
        count: 5,
        last: at(3 * HOUR - 20_000),
      },
    ],
  };

  // Deploys, newest first: one at each point a person meets (E-186).
  const deploy = (
    name: string,
    input: S["Deploy"]["input"],
    stage: S["Deploy"]["stage"],
    ago: number,
    steps: [S["Deploy"]["stage"], number, string?][],
    more: Partial<S["Deploy"]> = {},
  ): S["Deploy"] => ({
    name,
    input,
    requester: { kind: "Human", name: "anna" },
    cancelled: stage === "Cancelled",
    revision: 0,
    stage,
    summary: "",
    manifest: null,
    history: steps.map(([s, a, note]) => ({
      stage: s,
      at: at(a),
      ...(note ? { note } : {}),
    })),
    createdAt: at(ago),
    credentials: [],
    ...more,
  });
  const started = (
    name: string,
    ago: number,
    mode: "company" | "personal" = "company",
  ) => ({
    by: "anna",
    at: at(ago),
    name,
    mode,
    ...(mode === "personal" ? { owner: "lea" } : {}),
  });
  const deploys = [
    deploy(
      "crm-p4d9",
      { kind: "upload", file: "crm.zip" },
      "Understood",
      3 * MIN,
      [
        ["Reading", 3 * MIN],
        ["Understood", 2 * MIN],
      ],
      {
        summary: "A Node.js app with a Dockerfile that listens on port 3000.",
        proposedName: "crm",
        detected: {
          kind: "dockerfile",
          path: "Dockerfile",
          port: 3000,
          platforms: ["linux/amd64", "linux/arm64"],
          scan: {
            files: [
              { path: ".env.example", kind: "env" },
              { path: "AGENTS.md", kind: "docs" },
              { path: "Dockerfile", kind: "dockerfile" },
              { path: "README.md", kind: "docs" },
              { path: "apps/api/package.json", kind: "language" },
              { path: "deploy/docker-compose.yml", kind: "compose" },
            ],
            services: [
              {
                file: "deploy/docker-compose.yml",
                name: "crm",
                build: ".",
                ports: ["3000"],
                volumes: ["crm-data:/data"],
                dependsOn: ["postgres"],
              },
              {
                file: "deploy/docker-compose.yml",
                name: "livekit",
                image: "livekit/livekit-server:v1.13.11",
                ports: ["7881", "7882/udp"],
              },
              {
                file: "deploy/docker-compose.yml",
                name: "postgres",
                image: "postgres:17-bookworm",
                volumes: ["postgres-data:/var/lib/postgresql/data"],
              },
            ],
            variables: [
              { name: "CRM_SECRET", class: "secret", from: [".env.example"] },
              {
                name: "CRM_URL",
                class: "url",
                example: "http://localhost:3000",
                from: [".env.example"],
              },
              {
                name: "DATA_DIR",
                class: "setting",
                example: "/data",
                from: [".env.example"],
              },
              {
                name: "GOOGLE_CLIENT_ID",
                class: "credential",
                from: [".env.example"],
              },
              {
                name: "GOOGLE_CLIENT_SECRET",
                class: "credential",
                from: [".env.example"],
              },
              { name: "OIDC_ISSUER", class: "login", from: [".env.example"] },
              {
                name: "PORT",
                class: "port",
                example: "3000",
                from: [".env.example"],
              },
              {
                name: "DATABASE_URL",
                class: "database",
                from: ["deploy/docker-compose.yml"],
              },
              {
                name: "LIVEKIT_API_KEY",
                class: "secret",
                from: ["deploy/docker-compose.yml"],
              },
              {
                name: "POSTGRES_PASSWORD",
                class: "database",
                required: true,
                from: ["deploy/docker-compose.yml"],
              },
            ],
            needs: ["oidc", "postgres"],
          },
        },
        source: "sources/crm-p4d9@sha256:5e1a",
      },
    ),
    deploy(
      "huddle-c3n8",
      { kind: "image", url: "ghcr.io/example/huddle:3.1" },
      "Understood",
      6 * MIN,
      [
        ["Reading", 6 * MIN],
        ["Understood", 5 * MIN],
      ],
      {
        summary:
          "An image for video calls that listens on port 8080 and on UDP 3478 for its media.",
        proposedName: "huddle",
        detected: {
          kind: "image",
          port: 8080,
          platforms: ["linux/amd64", "linux/arm64"],
        },
        image: "ghcr.io/example/huddle@sha256:3c1e",
        found: {
          database: { use: true },
          cache: { use: false },
          turn: { use: true },
          models: { use: false },
          login: "proxy",
          ports: [
            { port: 7882, protocol: "UDP", description: "Media of the calls" },
          ],
          storage: [{ path: "/data", size: "5Gi" }],
          settings: [{ name: "TZ", value: "Europe/Berlin" }],
        },
      },
    ),
    deploy(
      "wiki-x7k2",
      { kind: "git", url: "https://codeberg.org/team/wiki", ref: "main" },
      "WaitingForYou",
      25 * MIN,
      [
        ["Reading", 25 * MIN],
        ["Understood", 24 * MIN],
        ["Build", 22 * MIN],
        ["WaitingForYou", 14 * MIN, "The manifest asks for 2 credentials."],
      ],
      {
        summary:
          "A Go wiki with a manifest in the repository; it sends mail and reads an issue tracker.",
        question:
          "Enter the credentials app wiki needs: MAIL_PASSWORD, TRACKER_TOKEN.",
        proposedName: "wiki",
        detected: { kind: "manifest", path: "deploy/app.yaml", port: 8080 },
        commit: "9c4e2a1f7b",
        image: "registry.cell-system/apps/wiki@sha256:0b7d",
        start: started("wiki", 23 * MIN),
        revision: 1,
        credentials: [
          {
            name: "MAIL_PASSWORD",
            description: "Password of the mailbox the wiki sends from.",
            set: false,
          },
          {
            name: "TRACKER_TOKEN",
            description: "API token of the issue tracker, read only.",
            set: false,
          },
          { name: "SIGNING_KEY", set: true },
        ],
      },
    ),
    deploy(
      "shop-k1w5",
      {
        kind: "compose",
        text: "services:\n  shop:\n    image: ghcr.io/example/shop:1.9\n  db:\n    image: postgres:17\n  worker:\n    image: ghcr.io/example/shop:1.9\n",
      },
      "Understood",
      9 * MIN,
      [
        ["Reading", 9 * MIN],
        ["Understood", 8 * MIN],
      ],
      {
        summary:
          "A Compose file with a web service, a worker and its own Postgres; Packer turns it into a manifest.",
        proposedName: "shop",
        detected: {
          kind: "compose",
          path: "compose.yaml",
          services: ["shop", "db", "worker"],
        },
      },
    ),
    deploy(
      "board-q8r1",
      {
        kind: "compose",
        text: 'services:\n  board:\n    image: ghcr.io/example/board:2.4\n    ports: ["8080:8080"]\n',
      },
      "Build",
      40 * MIN,
      [
        ["Reading", 40 * MIN],
        ["Understood", 39 * MIN],
        ["Build", 35 * MIN],
      ],
      {
        summary:
          "A Compose file with one service; Packer turns it into a manifest.",
        detected: {
          kind: "compose",
          path: "compose.yaml",
          services: ["board"],
        },
        start: started("board", 36 * MIN),
        task: "package-board-k2m1",
      },
    ),
    deploy(
      "notes-z9v3",
      { kind: "git", url: "https://github.com/example/notes" },
      "Failed",
      3 * HOUR,
      [
        ["Reading", 3 * HOUR],
        ["Understood", 3 * HOUR - MIN],
        ["Build", 3 * HOUR - 2 * MIN],
        [
          "Failed",
          3 * HOUR - 6 * MIN,
          "npm ci needs a package-lock.json; the repository has none.",
        ],
      ],
      {
        summary:
          "The build failed: npm ci needs a package-lock.json; the repository has none.",
        detected: { kind: "language", path: "package.json" },
        commit: "51b0d3e2aa",
        start: started("notes", 3 * HOUR - MIN),
      },
    ),
    deploy(
      "standup-a1b2",
      { kind: "image", url: "ghcr.io/lea/standup:latest" },
      "Ready",
      2 * DAY,
      [
        ["Reading", 2 * DAY],
        ["Understood", 2 * DAY - MIN],
        ["Start", 2 * DAY - 2 * MIN],
        ["Check", 2 * DAY - 3 * MIN],
        ["Ready", 2 * DAY - 4 * MIN],
      ],
      {
        summary:
          "An image for linux/arm64 and linux/amd64 that listens on port 8000.",
        detected: {
          kind: "image",
          port: 8000,
          platforms: ["linux/amd64", "linux/arm64"],
        },
        image: "ghcr.io/lea/standup@sha256:a41f9c2",
        start: started("standup", 2 * DAY - MIN, "personal"),
        app: "standup",
        appUID: "uid-standup",
        url: `https://standup.${domain}`,
        revision: 1,
      },
    ),
    deploy(
      "outline-r5t1",
      { kind: "image", url: "docker.io/outlinewiki/outline:1.4.0" },
      "Ready",
      9 * DAY,
      [
        ["Reading", 9 * DAY],
        ["Understood", 9 * DAY - MIN],
        ["WaitingForApproval", 9 * DAY - 2 * MIN],
        ["Start", 8 * DAY],
        ["Check", 8 * DAY - MIN],
        ["Ready", 8 * DAY - 2 * MIN],
      ],
      {
        summary: "An image that listens on port 3000.",
        detected: {
          kind: "image",
          port: 3000,
          platforms: ["linux/amd64", "linux/arm64"],
        },
        image: "docker.io/outlinewiki/outline@sha256:77c2",
        start: started("outline", 9 * DAY - MIN),
        app: "outline",
        appUID: "uid-outline",
        url: `https://outline.${domain}`,
        revision: 1,
      },
    ),
  ];

  return {
    files: {
      "f-wiki-shot": {
        id: "f-wiki-shot",
        name: "on-call-page.png",
        mediaType: "image/png",
        size: wikiShot.length,
        task: "ask-wiki-edit-r2dn",
        data: wikiShot,
      },
      "f-rota": {
        id: "f-rota",
        name: "rota-december.txt",
        mediaType: "text/plain",
        size: rota.length,
        task: "ask-wiki-edit-r2dn",
        data: rota,
      },
    },
    agents: [
      {
        name: "ops",
        kinds: ["diagnose", "ask"],
        apps: ["*"],
        tools: ["*"],
        allTools: agentTools,
        withoutTools: ["removeApp", "setModels"],
        instructions: "",
        card: `https://api.${domain}/v0/agents/ops/a2a/.well-known/agent-card.json`,
      },
      {
        name: "packer",
        kinds: ["package"],
        apps: ["*"],
        tools: ["*"],
        allTools: agentTools,
        instructions: "",
        maxTasks: 3,
        model: "claude-sonnet-5-5",
      },
      {
        name: "backups",
        kinds: ["ask"],
        apps: ["*"],
        tools: ["*"],
        allTools: agentTools,
        withoutKinds: [],
        instructions: "",
        askFirst: ["restart"],
      },
    ],
    mcpServers: [
      {
        name: "wiki",
        url: "https://wiki.example.com/mcp",
        description: "The company wiki: search and read pages.",
        agents: ["ops"],
        readOnly: ["search", "read_page"],
        credential: true,
        version: "1",
        lastCall: { ok: true, at: at(7 * MIN) },
      },
      {
        name: "tickets",
        url: "https://help.example.com/mcp",
        description: "",
        agents: ["*"],
        readOnly: [],
        credential: false,
        version: "1",
        lastCall: {
          ok: false,
          at: at(42 * MIN),
          error: "MCP server tickets answered HTTP 401: check its token",
        },
      },
    ],
    mcpTools: {
      wiki: [
        {
          name: "search",
          description: "Finds pages by words in them.",
          annotations: { readOnlyHint: true },
        },
        { name: "read_page", description: "Reads one page." },
        {
          name: "edit_page",
          description: "Changes a page and keeps its history.",
        },
      ],
      tickets: [
        {
          name: "list_tickets",
          description: "Open tickets, newest first.",
          annotations: { readOnlyHint: true },
        },
        { name: "close_ticket", description: "Closes a ticket with a note." },
      ],
    },
    remoteAgents: [
      {
        name: "supplier-desk",
        url: "https://agents.supplier.example/a2a",
        description:
          "The supplier's order desk: stock, delivery dates and order status.",
        agents: ["ops"],
        credential: true,
      },
    ],
    apps,
    catalog,
    changes,
    backups,
    nodes,
    tasks,
    deploys,
    items,
    notes,
    context,
    users,
    groups,
    pods,
    events,
    security: {
      dormantAfterDays: 30,
      admins: ["anna", "jonas"],
      noSecondFactor: ["lea", "paul"],
      dormant: ["tom"],
    },
    loginPolicy: { secondFactorRequired: true, passwordMinLength: 12 },
    actions: [
      // A change made in the identity's own console, imported and mailed (E-264).
      {
        id: "19",
        actorKind: "person",
        actor: "admin",
        action: "grantIdentityRights",
        targets: ["user/jonas"],
        detail: "realm-admin, in the identity's own admin console",
        outcome: "succeeded",
        startedAt: at(12 * MIN),
        endedAt: at(12 * MIN),
        security:
          "Rights to administer the identity granted to jonas by a person",
      },
      // A security event and the mail that told the admins (E-261).
      {
        id: "9",
        actorKind: "operator",
        actor: "cell-operator",
        action: "warnAdmins",
        targets: ["user/jonas", "group/cell-admins"],
        detail: "mailed 2 admins: Admin role changed by an agent (added jonas)",
        outcome: "succeeded",
        startedAt: at(40 * MIN),
        endedAt: at(40 * MIN),
      },
      {
        id: "8",
        actorKind: "agent",
        actor: "ops",
        action: "changeGroupMembers",
        targets: ["group/cell-admins", "user/jonas"],
        task: "people-onboard-r2k8",
        detail: "added jonas",
        outcome: "succeeded",
        startedAt: at(41 * MIN),
        endedAt: at(41 * MIN),
        security: "Admin role changed by an agent (added jonas)",
      },
      {
        id: "6",
        actorKind: "agent",
        actor: "ops",
        action: "restartApp",
        targets: ["app/nextcloud"],
        task: "diagnose-nextcloud-x4mq",
        outcome: "succeeded",
        startedAt: at(40 * MIN),
        endedAt: at(39 * MIN),
      },
      {
        id: "5",
        actorKind: "operator",
        actor: "cell-operator",
        action: "update",
        targets: ["app/nextcloud", "change/nextcloud-update-3f8a"],
        outcome: "succeeded",
        startedAt: at(3 * HOUR - 2 * MIN),
        endedAt: at(3 * HOUR - 6 * MIN),
      },
      {
        id: "7",
        actorKind: "machine",
        actor: "m3",
        action: "join",
        targets: ["node/m3"],
        outcome: "succeeded",
        startedAt: at(5 * HOUR),
        endedAt: at(5 * HOUR),
      },
      {
        id: "4",
        actorKind: "person",
        actor: "anna",
        action: "approveChange",
        targets: ["change/nextcloud-update-3f8a", "app/nextcloud"],
        outcome: "succeeded",
        startedAt: at(3 * HOUR),
        endedAt: at(3 * HOUR),
      },
      {
        id: "3",
        actorKind: "operator",
        actor: "cell-operator",
        action: "backup",
        targets: ["app/nextcloud"],
        outcome: "succeeded",
        startedAt: at(9 * HOUR),
        endedAt: at(9 * HOUR - 4 * MIN),
      },
      {
        id: "2",
        actorKind: "agent",
        actor: "ops",
        action: "createChange",
        targets: ["change/nextcloud-memory-7k2p", "app/nextcloud"],
        task: "diagnose-nextcloud-x4mq",
        outcome: "accepted",
        startedAt: at(18 * MIN),
        endedAt: at(18 * MIN),
      },
      {
        id: "1",
        actorKind: "person",
        actor: "paul",
        action: "restartApp",
        targets: ["app/outline"],
        detail: "viewers read only",
        outcome: "failed",
        startedAt: at(DAY),
        endedAt: at(DAY),
      },
    ],
    mail: {
      configured: true,
      own: true,
      tls: false,
      from: `cell@${domain}`,
      ownServer: {
        from: `cell@${domain}`,
        records: [
          {
            type: "A",
            name: `mail.${domain}`,
            value: "203.0.113.11",
            set: true,
          },
          { type: "MX", name: domain, value: `10 mail.${domain}`, set: true },
          {
            type: "TXT",
            name: domain,
            value: "v=spf1 a:mail." + domain + " -all",
            set: true,
          },
          {
            type: "TXT",
            name: `cell._domainkey.${domain}`,
            value: "v=DKIM1; k=rsa; p=MIIBIjANBgkq...",
            set: true,
          },
          {
            type: "PTR",
            name: "203.0.113.11",
            value: `mail.${domain}`,
            set: false,
          },
        ],
      },
    },
    mailboxes: {
      domain,
      host: `mail.${domain}`,
      imapPort: 993,
      smtpPort: 465,
      mailboxes: [
        {
          name: "anna",
          address: `anna@${domain}`,
          description: "Anna Weber",
          created: at(60 * DAY),
          used: 412 * 1024 ** 2,
          person: "active",
          passwords: [
            { id: "1", description: "Phone", created: at(60 * DAY) },
            { id: "2", description: "Laptop", created: at(12 * DAY) },
          ],
        },
        {
          name: "mira",
          address: `mira@${domain}`,
          description: "Mira Schulz",
          created: at(2 * DAY),
          used: 0,
          person: "active",
          passwords: [],
        },
        {
          name: "tom",
          address: `tom@${domain}`,
          description: "Tom Brandt",
          created: at(90 * DAY),
          used: 1.7 * GB,
          person: "locked",
          passwords: [],
        },
      ],
      adminMail: {
        postmaster: [`anna@${domain}`],
        abuse: [`anna@${domain}`, "jonas@example.com"],
      },
    },
    models: {
      configured: true,
      model: "anthropic/claude-opus-5-5",
      providers: [
        {
          name: "anthropic",
          provider: "anthropic",
          baseUrl: "https://api.anthropic.com",
          model: "claude-opus-5-5",
        },
        {
          name: "openrouter",
          provider: "openai",
          baseUrl: "https://openrouter.ai/api/v1",
          model: "openai/gpt-6-sol",
        },
      ],
      tokensPerHour: 2_000_000,
      longContext: {
        model: "openrouter/google/gemini-3-pro",
        tokens: 1_000_000,
      },
    },
    cellModels: [
      {
        name: "qwen",
        model: "cell-qwen",
        file: "https://huggingface.co/Qwen/Qwen3-4B-Instruct-2507-GGUF/resolve/main/Qwen3-4B-Instruct-2507-Q4_K_M.gguf",
        replicas: 1,
        memory: "6Gi",
        storage: "8Gi",
        ready: 1,
        apps: ["wiki"],
        agents: [],
      },
      {
        name: "coder",
        model: "cell-coder",
        file: "https://huggingface.co/Qwen/Qwen3-Coder-30B-A3B-Instruct-GGUF/resolve/main/Qwen3-Coder-30B-A3B-Instruct-Q4_K_M.gguf",
        replicas: 1,
        memory: "24Gi",
        storage: "24Gi",
        ready: 0,
        waiting: "0/3 nodes are available: 3 Insufficient memory.",
        room: "a copy needs 24.0 GiB; the most a machine has free is 9.4 GiB (worker-1)",
        apps: [],
        agents: [],
      },
    ],
    machineRoom: [
      {
        name: "cell-1",
        memory: 15.6 * 2 ** 30,
        requested: 11.2 * 2 ** 30,
        open: true,
        models: { "cell-qwen": 6 * 2 ** 30 },
      },
      {
        name: "worker-1",
        memory: 31.2 * 2 ** 30,
        requested: 21.8 * 2 ** 30,
        open: true,
        models: {},
      },
      {
        name: "worker-2",
        memory: 7.6 * 2 ** 30,
        requested: 1.4 * 2 ** 30,
        open: false,
        models: {},
      },
    ],
    ssoClients: [
      {
        name: "crm",
        title: "CRM",
        clientId: "cell-sso-crm",
        issuer: `https://auth.${domain}/realms/cell`,
        redirectUris: ["https://acme.crm.example.com/oidc/callback"],
        groups: ["engineering"],
        everyone: false,
      },
      {
        name: "chat",
        title: "Team chat",
        clientId: "cell-sso-chat",
        issuer: `https://auth.${domain}/realms/cell`,
        redirectUris: ["https://acme.chat.example.com/auth/oidc/callback"],
        groups: [],
        everyone: true,
      },
    ],
    channels: [
      { name: "on-call", service: "pagerduty" },
      { name: "ops-chat", service: "slack" },
      { name: "phones", service: "ntfy" },
    ],
    modelKeys: [
      { name: "ci", created: at(9 * DAY), by: "anna", stopped: true },
      { name: "laptop", created: at(5 * DAY), by: "anna", stopped: false },
    ],
    modelsUsage: {
      accounts: [
        { account: "ops", inputTokens: 412_300, outputTokens: 38_900 },
        { account: "packer", inputTokens: 96_100, outputTokens: 21_400 },
        { account: "client-laptop", inputTokens: 58_200, outputTokens: 12_700 },
      ],
    },
    modelPrices: {
      source: "https://github.com/BerriAI/litellm",
      commit: "07cea9e2d4a1ef5b7bd9c981be824a7133718280",
      prices: {
        anthropic: {
          "claude-opus-5-5": {
            input: 5,
            output: 25,
            cacheRead: 0.5,
            cacheWrite: 6.25,
          },
          "claude-haiku-4-5": {
            input: 1,
            output: 5,
            cacheRead: 0.1,
            cacheWrite: 1.25,
          },
        },
        openai: { "gpt-4o": { input: 2.5, output: 10, cacheRead: 1.25 } },
      },
    },
    modelsBudget: {
      currency: "USD",
      monthly: 200,
      agents: { ops: 120, packer: 40 },
      keys: { ci: 20, laptop: 50 },
      apps: { nextcloud: 15 },
      departments: { finance: 60 },
      prices: { "claude-opus-5-5": { input: 5, output: 25 } },
      spent: {
        since: new Date(
          Date.UTC(
            new Date(now).getUTCFullYear(),
            new Date(now).getUTCMonth(),
            1,
          ),
        ).toISOString(),
        all: 131.42,
        agents: { ops: 92.18, packer: 39.24 },
        keys: { ci: 20.04, laptop: 12.6 },
        apps: { nextcloud: 12.9 },
        departments: { finance: 31.7 },
        unpriced: [],
        reached: false,
        agentsReached: [],
        nearly: false,
        agentsNearly: ["packer"],
        keysReached: ["ci"],
        keysNearly: ["ci"],
        appsReached: [],
        appsNearly: ["nextcloud"],
        departmentsReached: [],
        departmentsNearly: [],
      },
    },
    backupSettings: { retentionDays: 30, keepCopies: 3 },
    mailBackup: (() => {
      const night = (d: number) =>
        new Date(
          Math.floor((now - 3.5 * HOUR) / DAY) * DAY - d * DAY + 2.5 * HOUR,
        );
      const copies = [0, 1, 2, 3, 4, 5, 6].map((d) => ({
        name: `backup-${night(d).toISOString().replace(/[-:]/g, "").slice(0, 15)}Z`,
        taken: night(d).toISOString(),
      }));
      return {
        at: at(now - Date.parse(copies[0]!.taken) - HOUR),
        copy: copies[0]!.name,
        tried: at(now - Date.parse(copies[0]!.taken) - HOUR),
        copies,
      };
    })(),
    health: {
      state: "degraded",
      checked: at(20_000),
      since: at(4 * MIN),
      findings: [
        {
          id: "runtime/m3",
          layer: "machine",
          component: "m3",
          severity: "fail",
          detail: "app-paperless/paperless-7d9f4 does not stop",
          since: at(14 * MIN),
          confirmed: true,
        },
        {
          id: "workloads/longhorn-system/longhorn-manager",
          layer: "platform",
          component: "longhorn-system",
          severity: "fail",
          detail: "longhorn-manager 2/3 available",
          since: at(3 * MIN),
          confirmed: false,
        },
        // The default warnings (E-260).
        {
          id: "disk/m2",
          layer: "machine",
          component: "m2",
          severity: "warn",
          detail:
            "66% of 480 GiB used, Longhorn places no volume past 75%; volumes 214 GiB, images 21.4 GiB packed, the rest 81.6 GiB (unpacked images, logs, the system, files outside the cell)",
          since: at(52 * MIN),
          confirmed: false,
          warned: at(37 * MIN),
        },
        {
          id: "memory/app-nextcloud",
          layer: "app",
          component: "nextcloud",
          severity: "warn",
          detail: "nextcloud-6f7c9d-x2k4p/nextcloud at 470 MiB of 512 MiB",
          since: at(25 * MIN),
          confirmed: false,
          warned:
            "with the diagnose task nextcloud-diagnose-5e1f0c2a: " +
            at(20 * MIN),
        },
        {
          id: "restarts/app-vaultwarden",
          layer: "app",
          component: "vaultwarden",
          severity: "warn",
          detail: "vaultwarden-5c8b9d7f4-q7wzn/vaultwarden, 31 restarts",
          since: at(9 * MIN),
          confirmed: false,
          warned: "with the diagnose task vaultwarden-diagnose-9b33d1e0",
        },
        {
          id: "backup/app-memos",
          layer: "app",
          component: "memos",
          severity: "warn",
          detail:
            "the last backup failed: volumes: restic: unable to create lock in backend: context deadline exceeded",
          since: at(5 * HOUR),
          confirmed: false,
          warned: at(5 * HOUR),
        },
        {
          id: "cert/app-outline/outline-tls",
          layer: "app",
          component: "outline",
          severity: "warn",
          detail:
            "outline-tls expires 19 Dec 2026 08:12 UTC, in 13 days; cert-manager has not renewed it",
          since: at(3 * DAY),
          confirmed: false,
          warned: at(3 * DAY),
        },
      ],
    },
    backupGaps: [
      {
        app: "memos",
        state: "failed",
        schedule: "daily",
        lastCopy: at(DAY + 5 * HOUR),
        failedAt: at(5 * HOUR),
        message:
          "volumes: restic: unable to create lock in backend: context deadline exceeded",
        running: false,
      },
    ],
    backupTarget: {
      configured: true,
      kind: "s3",
      where: "bucket cell-backups at fsn1.your-objectstorage.com",
      endpoint: "https://fsn1.your-objectstorage.com",
      region: "fsn1",
      bucket: "cell-backups",
      prefix: domain,
      accessKey: "MOCKACCESSKEY",
      check: {
        state: "passed",
        target: "bucket cell-backups at fsn1.your-objectstorage.com",
        at: at(30 * DAY),
        by: "anna",
      },
      recheck: {
        state: "passed",
        target: "bucket cell-backups at fsn1.your-objectstorage.com",
        at: at(14 * MIN),
        by: "the cell",
      },
    },
  };
}

/** A load curve for the usage charts: a daily wave with a little noise. */
export function usage(
  now: number,
  range: string,
  cores: number,
  bytes: number,
): S["Usage"] {
  const span = range === "1h" ? HOUR : range === "7d" ? 7 * DAY : DAY;
  const n = 72;
  const step = span / n / 1000;
  const points = Array.from({ length: n }, (_, i) => {
    const t = now - span + (i + 1) * (span / n);
    const wave =
      0.55 + 0.3 * Math.sin((t / DAY) * 2 * Math.PI) + 0.12 * Math.sin(i * 1.7);
    return {
      at: new Date(t).toISOString(),
      cpu: +(cores * wave).toFixed(3),
      memory: Math.round(bytes * (0.8 + 0.15 * wave)),
    };
  });
  return { step, points };
}

/** A machine's disk over the span (E-266): it grows by growth a day, a
 * little more by day, and ends at used. */
export function disk(
  u: S["Usage"],
  used: number,
  size: number,
  growth: number,
): S["Usage"] {
  const last = Date.parse(u.points[u.points.length - 1]!.at);
  return {
    ...u,
    points: u.points.map((p) => ({
      ...p,
      disk: Math.round(used - (growth * (last - Date.parse(p.at))) / DAY),
      diskSize: size,
    })),
  };
}

/** What the probes and the ingress saw of an app (E-310): reached all the
 * time but for one dip at the public address, slower and busier by day. */
export function reach(u: S["Usage"]): S["Usage"] {
  const n = u.points.length;
  return {
    ...u,
    points: u.points.map((p, i) => {
      const day = 0.5 + 0.5 * Math.sin((Date.parse(p.at) / DAY) * 2 * Math.PI);
      const dip = Math.abs(i - Math.round(n * 0.62)) <= 1;
      return {
        ...p,
        available: dip ? 0.75 : 1,
        availableInside: 1,
        responseTime: +(0.18 + 0.12 * day + 0.02 * Math.sin(i * 2.3)).toFixed(
          3,
        ),
        responseTimeInside: +(0.04 + 0.03 * day).toFixed(3),
        requests: +(0.2 + 1.4 * day).toFixed(3),
        errors: dip ? 0.08 : i % 17 === 0 ? 0.01 : 0,
        requestTime: +(0.06 + 0.05 * day).toFixed(3),
      };
    }),
  };
}
