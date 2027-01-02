import test from "node:test";
import assert from "node:assert/strict";
import { selectPeer } from "./scope.js";
const cfg = {
  userId: "@probe:example.org",
  deviceId: "PROBE",
  owner: "@alice:example.org",
};
const own = { userId: cfg.userId, deviceId: cfg.deviceId };
const phone = {
  userId: cfg.owner,
  deviceId: "PHONE",
  backendIdentities: ["alice-rtc"],
};
const participant = (identity, size = 0) => ({
  identity,
  trackPublications: { size },
});
const run = (peers, members = [own, phone]) => selectPeer(members, peers, cfg);
test("match an attributed publisher alongside an idle subscriber connection", () => {
  const sender = participant("alice-rtc", 1);
  assert.equal(run([participant("subscriber"), sender]).peer, sender);
  const legacy = participant(cfg.owner + ":PHONE");
  assert.equal(run([legacy]).peer, legacy);
});
test("no publication before Matrix attribution, or with a third publisher", () => {
  const sender = participant("alice-rtc", 1);
  assert.equal(run([sender], [own]).peer, undefined);
  assert.equal(run([participant("unknown", 1)]).peer, undefined);
  assert.equal(run([sender, participant("unknown", 1)]).allowed, false);
  assert.equal(run([sender, participant(cfg.owner + ":PHONE")]).allowed, false);
});
test("stop on another member or device", () => {
  for (const extra of [
    { userId: "@third:example.org" },
    { ...phone, deviceId: "OTHER" },
    { ...own, deviceId: "OTHER" },
  ]) {
    assert.equal(
      run([participant("alice-rtc")], [own, phone, extra]).allowed,
      false,
    );
  }
});

test("live relay waits for an active, unmuted encrypted microphone", async () => {
  const { liveMicReady } = await import("./scope.js");
  const src = { kind: "audio", readyState: "live", enabled: true, muted: false };
  const pub = { isEncrypted: true, isSubscribed: true, isMuted: false,
    track: { mediaStreamTrack: src } };
  assert.ok(liveMicReady(pub));
  for (const patch of [{ isEncrypted: false }, { isSubscribed: false },
    { isMuted: true }, { track: null }])
    assert.equal(liveMicReady({ ...pub, ...patch }), false);
  for (const patch of [{ muted: true }, { enabled: false }, { readyState: "ended" }])
    assert.equal(liveMicReady({ ...pub, track: { mediaStreamTrack: { ...src, ...patch } } }), false);
});
