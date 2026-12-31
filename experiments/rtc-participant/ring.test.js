import test from "node:test";
import assert from "node:assert/strict";
import { delayRing } from "./ring.js";

const content = {
  notification_type: "ring",
  sender_ts: 1,
  "m.relates_to": { rel_type: "m.reference", event_id: "$membership" },
};

test("issue the SDK ring once, only after the delay", async () => {
  const calls = [];
  const session = { sendNotificationEvent: (c) => calls.push(c) };
  const gate = Promise.withResolvers();
  delayRing(session, {
    wait: () => gate.promise,
    active: (id) => id === "$membership",
    stopped: assert.fail,
  });
  const result = session.sendNotificationEvent(content);
  assert.equal(calls.length, 0);
  gate.resolve();
  await result;
  await assert.rejects(session.sendNotificationEvent(content));
  assert.equal(calls.length, 1);
  assert.ok(calls[0].sender_ts > 1);
  assert.deepEqual(calls[0]["m.relates_to"], content["m.relates_to"]);
});

test("cancel while waiting, without a late notification", async () => {
  let stopped = 0;
  let active = true;
  const session = { sendNotificationEvent: assert.fail };
  delayRing(session, {
    wait: async () => { active = false; },
    active: () => active,
    stopped: () => stopped++,
  });
  await assert.rejects(session.sendNotificationEvent(content), /cancelled/);
  assert.equal(stopped, 1);
});
