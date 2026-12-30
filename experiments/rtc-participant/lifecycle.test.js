import test from "node:test";
import assert from "node:assert/strict";
import { EventEmitter } from "node:events";
import vm from "node:vm";
import { build } from "esbuild";

// Execute the actual browser entry point with inert Matrix and LiveKit
// transports. No account, external requests, timers or audio devices.
const result = await build({
  entryPoints: ["participant.js"],
  bundle: true,
  format: "cjs",
  external: ["matrix-js-sdk", "livekit-client"],
  write: false,
});
const opts = {
  userId: "@probe:example.org",
  owner: "@alice:example.org",
  roomId: "!test:example.org",
  deviceId: "TEST",
  ring: true,
};
function decline(sender = opts.owner, id = "$ring", room = opts.roomId) {
  return {
    getSender: () => sender,
    getRoomId: () => room,
    getType: () => "org.matrix.msc4310.rtc.decline",
    getContent: () => ({
      "m.relates_to": { rel_type: "m.reference", event_id: id },
    }),
  };
}

function fixture() {
  const calls = [];
  const session = new EventEmitter();
  const me = { userId: opts.userId, deviceId: opts.deviceId };
  const ctx = { calls, session };
  session.memberships = [];
  session.isJoined = () => session.memberships.includes(me);
  session.join = (_, __, config) => {
    calls.push(config.notificationType);
    session.memberships = [me];
    session.emit("did_send_call_notification", { event_id: "$ring" });
  };
  session.leave = async () => {
    calls.push("leave");
    session.memberships = [];
    return true;
  };
  const room = {
    roomId: opts.roomId,
    currentState: { getStateEvents: () => ({}) },
    getJoinedMembers: () => [me, { userId: opts.owner }],
    getMyMembership: () => "join",
    getJoinRule: () => "invite",
    getUnfilteredTimelineSet: () => ({
      relations: {
        getChildEventsForEvent: () => ({ getRelations: () => ctx.events || [] }),
      },
    }),
    _unstable_getKeyedStickyEvent: () => ctx.sticky,
  };
  const client = {
    initRustCrypto() {},
    startClient() {},
    isInitialSyncComplete: () => true,
    getRoom: () => room,
    matrixRTC: { getRoomSession: () => session },
    getOpenIdToken: () => ({}),
    stopClient: () => calls.push("stop"),
  };
  class Room extends EventEmitter {
    remoteParticipants = new Map();
    localParticipant = { identity: opts.userId + ":" + opts.deviceId };
    setE2EEEnabled() {}
    async connect() {
      ctx.connecting?.resolve();
      await ctx.resume?.promise;
    }
    async disconnect() { calls.push("disconnect"); }
  }
  const modules = {
    "matrix-js-sdk": { createClient: () => client },
    "livekit-client": { Room, RoomEvent: {
      Disconnected: "disconnect",
      EncryptionError: "encryption-error",
      TrackSubscribed: "track",
    }, BaseKeyProvider: class {} },
  };
  ctx.window = { probeReport: (s) => calls.push(s) };
  vm.runInNewContext(result.outputFiles[0].text, {
    window: ctx.window,
    require: (name) => modules[name],
    Worker: class {},
    URL,
    AbortController,
    fetch: async () => ({
      ok: true, status: 200, json: () => ({ url: "wss://example.test" }),
    }),
    setInterval(fn) { ctx.tick = fn; return 1; },
    setTimeout(fn) { ctx.timeout = fn; return 2; },
    clearInterval() { ctx.tick = null; },
    clearTimeout() { ctx.timeout = null; },
  });
  return ctx;
}

test("cancellation during connection cannot send a late ring", async () => {
  const f = fixture();
  f.connecting = Promise.withResolvers();
  f.resume = Promise.withResolvers();
  const run = f.window.run(opts);
  await f.connecting.promise;
  await f.window.finish();
  f.resume.resolve();
  assert.equal(await run, false);
  assert.ok(!f.calls.includes("ring"));
  assert.ok(f.calls.includes("disconnect"));
});

test("cancel while ringing leaves once, even with repeated stops", async () => {
  const f = fixture();
  assert.equal(await f.window.run(opts), true);
  await Promise.all([f.window.finish(), f.window.finish()]);
  for (const name of ["ring", "leave", "left rtc", "disconnect", "stop"])
    assert.equal(f.calls.filter((s) => s === name).length, 1);
  assert.equal(f.tick, null);
  assert.equal(f.timeout, null);
});

test("a decline must reference this ring, room and owner", async () => {
  const f = fixture();
  await f.window.run(opts);
  f.events = [decline("@other:test"), decline(opts.owner, "$old"),
    decline(opts.owner, "$ring", "!else:test")];
  f.tick();
  assert.equal(f.window.finished, undefined);
  f.events.push(decline());
  f.tick();
  assert.equal(f.window.finished, true);
  await f.window.finish();
  assert.ok(f.calls.includes("owner declined"));
  assert.ok(f.calls.includes("leave"));
});

test("sticky decline is ignored once another owner device has joined", async () => {
  for (const answered of [false, true]) {
    const f = fixture();
    await f.window.run(opts);
    if (answered) f.session.memberships.push({ userId: opts.owner, deviceId: "PHONE" });
    f.sticky = decline();
    f.tick();
    assert.equal(f.calls.includes("owner declined"), !answered);
    await f.window.finish();
  }
});

test("unanswered timeout releases the RTC membership", async () => {
  const f = fixture();
  await f.window.run(opts);
  f.timeout();
  assert.equal(f.window.finished, true);
  await f.window.finish();
  assert.ok(f.calls.includes("leave"));
});

test("a failed leave still disconnects and never claims a confirmed exit", async () => {
  const f = fixture();
  await f.window.run(opts);
  f.session.leave = async () => false;
  await f.window.finish();
  assert.ok(f.calls.includes("leave unconfirmed"));
  assert.ok(!f.calls.includes("left rtc"));
  assert.ok(f.calls.includes("disconnect"));
  assert.ok(f.calls.includes("stop"));
});
