// Unit checks of plain helpers, run by node (npm run check).
import { test } from "node:test";
import assert from "node:assert/strict";
import { askedPorts, portRows, portsChange } from "../src/lib/ports.ts";

const media = { name: "media", port: 7882, protocol: "UDP" } as const;
const ssh = { name: "ssh", port: 2222 };
const app = (ports: object[], states: object[] = []) => ({ spec: { access: { ports } }, ports: states }) as never;
const change = (ports: object[], phase = "WaitingForApproval") => ({ action: "update", phase, patch: { access: { ports } } }) as never;

test("rows join declared ports with their states; an unhandled one opens next", () => {
  const rows = portRows(app([media, ssh], [{ name: "media", state: "Open", address: "203.0.113.7" }]));
  assert.deepEqual(
    rows.map((r) => [r.name, r.protocol, r.state, r.address, r.closing]),
    [
      ["media", "UDP", "Open", "203.0.113.7", false],
      ["ssh", "TCP", "Waiting", undefined, false],
    ],
  );
  assert.equal(rows[1]!.message, "the cell opens it next");
});

test("an open change shows the ports it opens and closes", () => {
  const sip = { name: "sip", port: 5060, protocol: "UDP" };
  const asked = askedPorts([change([ssh], "Succeeded"), change([media, sip])]);
  const rows = portRows(app([media, ssh]), asked);
  assert.deepEqual(
    rows.map((r) => [r.name, r.state, r.closing]),
    [
      ["media", "Waiting", false],
      ["ssh", "Waiting", true],
      ["sip", "Asked", undefined],
    ],
  );
  assert.equal(askedPorts([change([ssh], "Succeeded")]), undefined);
});

test("the change in words names what opens and what closes; a moved port is both", () => {
  assert.equal(portsChange([ssh], [ssh, media]), "opens UDP 7882 (media)");
  assert.equal(portsChange([ssh, media], [media]), "closes TCP 2222 (ssh)");
  assert.equal(portsChange([media], [{ ...media, targetPort: 7883 }]), "opens UDP 7882 (media); closes UDP 7882 (media)");
  assert.equal(portsChange([media], [{ ...media }]), "");
});
