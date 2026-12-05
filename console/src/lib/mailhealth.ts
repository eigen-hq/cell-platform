// The own mail server in plain states (E-342): whether receivers trust its
// mail, whether mail for the domain comes to it, its name, the blocklists,
// the domain's MTA-STS policy and its certificate. The records and the
// lists' answers stay one look deeper.
import type { components } from "./api/schema";
import type { IconName } from "./ui/icons";
import { ago } from "./time.ts";

type MailServer = components["schemas"]["MailServer"];
type Listing = NonNullable<MailServer["health"]>["blocklists"][number];

export type MailState = { key: string; tone: "ok" | "warn" | "neutral"; icon: IconName; text: string; link?: { href: string; label: string } };

const and = (xs: string[]) => (xs.length < 2 ? xs.join("") : `${xs.slice(0, -1).join(", ")} and ${xs[xs.length - 1]}`);

/** Where a list says why it lists and takes requests to stop. */
export const delist = (l: Listing) =>
  l.zone === "bl.spamcop.net" ? `https://www.spamcop.net/bl.shtml?${l.of}` : `https://check.spamhaus.org/results/?query=${l.of}`;

export function mailStates(s: MailServer, now = Date.now()): MailState[] {
  const out: MailState[] = [];
  const kind = (name: string) => (name.startsWith("_dmarc.") ? "DMARC" : name.includes("._domainkey.") ? "DKIM" : "SPF");
  const untrusted = s.records.filter((r) => r.type === "TXT" && !r.set).map((r) => kind(r.name));
  out.push(
    untrusted.length
      ? { key: "trust", tone: "warn", icon: "shield", text: `Receivers may file mail from ${s.domain} as spam: ${and(untrusted)} ${untrusted.length > 1 ? "do" : "does"} not answer yet.` }
      : { key: "trust", tone: "ok", icon: "shield", text: `Receivers trust mail from ${s.domain}: SPF, DKIM and DMARC answer.` },
  );
  const mx = s.records.find((r) => r.type === "MX");
  out.push(
    mx?.set
      ? { key: "mx", tone: "ok", icon: "mail", text: `Mail to ${s.domain} comes to the cell.` }
      : { key: "mx", tone: "neutral", icon: "mail", text: `Mail to ${s.domain} goes elsewhere until its MX record names ${s.host}.` },
  );
  const name = s.records.filter((r) => r.type === "A" || r.type === "AAAA" || r.type === "PTR");
  out.push(
    name.every((r) => r.set)
      ? { key: "name", tone: "ok", icon: "server", text: `The server's name ${s.host} and its address lead to each other, as receivers check.` }
      : { key: "name", tone: "warn", icon: "server", text: `Receivers check that the server's name and address lead to each other: set ${and(name.filter((r) => !r.set).map((r) => (r.type === "PTR" ? "PTR at the hosting provider" : r.type)))}.` },
  );
  const h = s.health;
  if (!h) {
    out.push({ key: "check", tone: "neutral", icon: "clock", text: `The daily check of blocklists and MTA-STS has not looked at ${s.domain} yet; it does within the hour.` });
    return out;
  }
  const listed = h.blocklists.filter((l) => l.state === "listed");
  for (const l of listed)
    out.push({ key: `list-${l.zone}`, tone: "warn", icon: "alert", text: `${l.list} lists ${l.of}, so many receivers refuse or bin the cell's mail. Find what sent spam from it, then ask ${l.list} to remove it.`, link: { href: delist(l), label: `${l.list} lookup` } });
  if (!listed.length) {
    const clear = h.blocklists.filter((l) => l.state === "clear").map((l) => l.list);
    const unknown = h.blocklists.filter((l) => l.state === "unknown");
    const first = unknown[0];
    const silent = first ? ` ${and(unknown.map((l) => l.list))} did not answer the cell's DNS resolver; look the address up there.` : "";
    out.push({
      key: "lists",
      tone: clear.length ? "ok" : "neutral",
      icon: "check",
      text: clear.length ? `Not on ${and([...new Set(clear)])}.${silent}` : `The blocklists did not answer.${silent}`,
      link: first ? { href: delist(first), label: `${first.list} lookup` } : undefined,
    });
  }
  const p = h.policy;
  const sts: Record<typeof p.state, MailState> = {
    none: { key: "sts", tone: "neutral", icon: "lock", text: `${s.domain} has no MTA-STS policy. It is optional: it makes senders deliver to the cell only over checked TLS.` },
    ok: { key: "sts", tone: "ok", icon: "lock", text: `The MTA-STS policy of ${s.domain} names ${s.host}: senders deliver only over checked TLS.` },
    elsewhere: {
      key: "sts",
      tone: mx?.set ? "warn" : "neutral",
      icon: "lock",
      text: `The MTA-STS policy of ${s.domain} names ${and(p.mx ?? [])}, not ${s.host}. ${mx?.set ? "Senders that follow it refuse mail to the domain now" : "Once MX names the cell, senders that follow it refuse mail"}: change its mx lines or remove it.`,
    },
    unreadable: { key: "sts", tone: "neutral", icon: "lock", text: `${s.domain} has an MTA-STS record, but its policy could not be read${p.detail ? `: ${p.detail}` : "."}` },
  };
  out.push(sts[p.state]);
  if (h.certificate) {
    const days = Math.floor((Date.parse(h.certificate) - now) / 86_400_000);
    out.push({ key: "cert", tone: days < 15 ? "warn" : "ok", icon: "key", text: `Mail apps see a certificate valid until ${new Date(h.certificate).toLocaleDateString([], { day: "numeric", month: "short", year: "numeric" })}${days < 15 ? `, in ${days} days, and it is not renewed yet` : ""}.` });
  }
  out.push({ key: "check", tone: "neutral", icon: "clock", text: `Checked ${ago(h.checked, now)}, again each day. The admins get a mail when something here changes.` });
  return out;
}
