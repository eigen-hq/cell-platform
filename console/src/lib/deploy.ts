// What a deploy's stage means to a person and what they can do at it
// (api/openapi.yaml, Deploy): start it, answer it, enter its credentials,
// cancel it or run it again.
import type { components } from "./api/schema";
import type { Tone } from "./phase";

export type Deploy = components["schemas"]["Deploy"];

const stages: Record<Deploy["stage"], [string, Tone]> = {
  Queued: ["Queued", "wait"],
  Reading: ["Reading", "wait"],
  Understood: ["Waits for its start", "wait"],
  WaitingForYou: ["Waits for you", "bad"],
  Build: ["Building", "wait"],
  Start: ["Installing", "wait"],
  Check: ["Checking", "wait"],
  Ready: ["Running", "ok"],
  WaitingForApproval: ["Waits for approval", "wait"],
  Failed: ["Failed", "bad"],
  Cancelled: ["Cancelled", "none"],
};

/** A stage of the deploy's history in words. */
export const stageLabel = (s: string) => stages[s as Deploy["stage"]]?.[0] ?? s;

export const deployState = (d: Deploy) => {
  const [label, tone] = stages[d.stage];
  return { label, tone };
};

/** The deploy ended: it neither runs nor waits for anyone. */
export const ended = (d: Deploy) => d.stage === "Ready" || d.stage === "Failed" || d.stage === "Cancelled";

/** Waits for a person to name it and say who it is for. */
export const startable = (d: Deploy) => d.stage === "Understood" && !d.start;

/** Credentials can be entered once it is started and until it is cancelled. */
export const takesCredentials = (d: Deploy) => !!d.start && !d.cancelled && d.credentials.length > 0;

/** The credentials the deploy still waits for. */
export const missing = (d: Deploy) => d.credentials.filter((c) => !c.set);

/**
 * How the deploy runs again (E-195): read anew, with a new version of its
 * file, with new files, or not at all (catalog apps update from the catalog).
 */
export function again(d: Deploy): "read" | "text" | "files" | "none" {
  if (!ended(d) || d.input.kind === "catalog") return "none";
  if (d.input.kind === "upload") return "files";
  if (d.input.kind === "compose" || d.input.kind === "manifest") return "text";
  return "read";
}

/** What was given, in a few words. */
export function given(d: Deploy): string {
  const i = d.input;
  switch (i.kind) {
    case "git":
      return [i.url?.replace(/^https:\/\//, ""), i.ref && `@ ${i.ref}`, i.path && `in ${i.path}`].filter(Boolean).join(" ");
    case "image":
      return i.url ?? "an image";
    case "upload":
      return i.file || "uploaded files";
    case "compose":
      return "a Compose file";
    case "manifest":
      return "a manifest";
    case "catalog":
      return `${i.catalog} from the catalog`;
    case "app":
      return `personal app ${i.app}`;
  }
}

/**
 * The app's latest deploy: the newest that made this app, by its uid, not
 * an earlier app of the name (deploys come newest first), then each that
 * ran it again since, also one that failed before it changed the app.
 */
// A deploy that put its app in place records its uid: Deploy and appUID
// reach main and the cells in one pull request, so no cell holds an older
// Ready deploy without one.
export function madeBy(deploys: Deploy[], uid: string) {
  let d = deploys.find((x) => (x.appUID || x.start?.appUID) === uid);
  for (let next; d && (next = deploys.find((x) => x.start?.follows === d!.name)); ) d = next;
  return d;
}

/** What a link in the box is: an https link is a repository, anything else an image. */
export const linkKind = (s: string): "git" | "image" => (/^https?:\/\//i.test(s.trim()) ? "git" : "image");

/** What is wrong with a file for the upload, or nothing: the API takes these archives up to 100 MB. */
export const uploadProblem = (f: { name: string; size: number }) =>
  !/\.(zip|tar\.gz|tgz)$/i.test(f.name) ? `${f.name} is no .zip, .tar.gz or .tgz archive.` : f.size > 100 * 1024 ** 2 ? `${f.name} is larger than 100 MB.` : "";

/** A pasted file is a Compose file when it has services at its top (an App manifest or its bare spec has none), else a manifest. */
export const fileKind = (text: string): "manifest" | "compose" => {
  // A document marker reads as blanks, so a mapping after it on its line counts.
  text = text.replace(/^---(?=\s|$)/gm, "   ");
  const first = /^([ \t]*)[^\s#-]/m.exec(text);
  if (!first) return "manifest";
  const pad = first[1] ?? "";
  if (text[first.index + pad.length] !== "{") {
    return new RegExp(`^${pad}["']?services["']?[ \\t]*:`, "m").test(text) ? "compose" : "manifest";
  }
  // ponytail: braces inside quoted strings count too; a YAML parser if that misleads.
  let depth = 0;
  for (let i = first.index; i < text.length; i++) {
    const ch = text[i];
    if (ch === "{" || ch === "[") depth++;
    else if (ch === "}" || ch === "]") depth--;
    if (depth === 1 && (ch === "{" || ch === ",") && /^\s*["']?services["']?\s*:/.test(text.slice(i + 1, i + 40))) return "compose";
  }
  return "manifest";
};
