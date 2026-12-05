// Logos of open source projects, for apps and their containers: our own SVG
// in logos/ first, then the project's mark from simple-icons (CC0) in its
// brand color. Found by Helm chart, image or name; without one the caller
// shows initials or an icon (Logo.svelte).
import {
  siAdguard,
  siApache,
  siAuthentik,
  siBitwarden,
  siBookstack,
  siCaddy,
  siClickhouse,
  siCollaboraonline,
  siDirectus,
  siDiscord,
  siDiscourse,
  siElasticsearch,
  siExcalidraw,
  siForgejo,
  siFreshrss,
  siGhost,
  siGitea,
  siGitlab,
  siGooglechat,
  siGrafana,
  siHaproxy,
  siHedgedoc,
  siHomeassistant,
  siIfttt,
  siImmich,
  siInfluxdb,
  siJellyfin,
  siKeycloak,
  siMariadb,
  siMastodon,
  siMatomo,
  siMatrix,
  siMattermost,
  siMetabase,
  siMinio,
  siMongodb,
  siMysql,
  siN8n,
  siNextcloud,
  siNginx,
  siNodedotjs,
  siNtfy,
  siOdoo,
  siOnlyoffice,
  siOpensearch,
  siOpsgenie,
  siOutline,
  siPagerduty,
  siPaperlessngx,
  siPenpot,
  siPhp,
  siPihole,
  siPlausibleanalytics,
  siPostgresql,
  siPrometheus,
  siPushbullet,
  siPython,
  siRabbitmq,
  siRedis,
  siRocketdotchat,
  siSeafile,
  siSignal,
  siSyncthing,
  siTelegram,
  siTraefikproxy,
  siUmami,
  siUptimekuma,
  siVaultwarden,
  siWikidotjs,
  siWordpress,
  siZulip,
} from "simple-icons";

const files = import.meta.glob("./logos/*.svg", { eager: true, query: "?url", import: "default" }) as Record<string, string>;
const urls = new Map(Object.entries(files).map(([path, url]) => [path.slice("./logos/".length, -".svg".length), url]));

const brands = new Map(
  [
    siAdguard, siApache, siAuthentik, siBitwarden, siBookstack, siCaddy, siClickhouse, siCollaboraonline, siDirectus, siDiscourse,
    siElasticsearch, siExcalidraw, siForgejo, siFreshrss, siGhost, siGitea, siGitlab, siGrafana, siHaproxy, siHedgedoc,
    siHomeassistant, siImmich, siInfluxdb, siJellyfin, siKeycloak, siMariadb, siMastodon, siMatomo, siMatrix, siMattermost,
    siMetabase, siMinio, siMongodb, siMysql, siN8n, siNextcloud, siNginx, siNodedotjs, siOdoo, siOnlyoffice, siOpensearch,
    siOutline, siPaperlessngx, siPenpot, siPhp, siPihole, siPlausibleanalytics, siPostgresql, siPrometheus, siPython,
    siRabbitmq, siRedis, siRocketdotchat, siSeafile, siSyncthing, siTraefikproxy, siUmami, siUptimekuma, siVaultwarden,
    siWikidotjs, siWordpress,
    // Services the cell's warnings go to (E-267).
    siDiscord, siGooglechat, siIfttt, siNtfy, siOpsgenie, siPagerduty, siPushbullet, siSignal, siTelegram, siZulip,
  ].map((i) => [i.slug, { path: i.path, hex: i.hex }]),
);

// Names images and charts use for a project whose mark is filed otherwise.
const alias: Record<string, string> = {
  postgres: "postgresql",
  traefik: "traefikproxy",
  node: "nodedotjs",
  httpd: "apache",
  wikijs: "wikidotjs",
  plausible: "plausibleanalytics",
  rocketchat: "rocketdotchat",
};

export type Mark = { url: string } | { path: string; hex: string };

/** One name as logos are filed: lowercase letters and digits only. */
const norm = (k: string) => {
  const n = k.toLowerCase().replace(/[^a-z0-9]/g, "");
  return alias[n] ?? n;
};

/** The project an image is of: its last path segment without tag or digest. */
export const imageKey = (ref: string) => ref.split("/").pop()?.split(/[:@]/)[0] ?? "";

type Source = { helm?: { chart?: string }; image?: { repository?: string } };

/** The names an app's logo may be filed under, most specific first. */
export function logoKeys(app: { name: string; spec?: unknown }): string[] {
  const source = (app.spec as { source?: Source } | undefined)?.source;
  return [source?.helm?.chart, source?.image?.repository && imageKey(source.image.repository), app.name].filter((k): k is string => !!k);
}

/** The first logo filed under one of the names, if the console has one. */
export function mark(keys: string[]): Mark | undefined {
  for (const k of keys.map(norm)) {
    const url = urls.get(k);
    if (url) return { url };
    const brand = brands.get(k);
    if (brand) return brand;
  }
}
