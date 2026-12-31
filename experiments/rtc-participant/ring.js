// Test-only timing hook for matrix-js-sdk 45.4.0. Keep the SDK's own
// notification format, relation, sticky fallback and single send path.
// Fail before joining if a future version no longer exposes this method.
export function delayRing(session, { wait, active, stopped }) {
  if (typeof session.sendNotificationEvent !== "function")
    throw Error("unsupported notification hook");
  const send = session.sendNotificationEvent.bind(session);
  let attempted = false;
  session.sendNotificationEvent = async (content) => {
    if (attempted) throw Error("duplicate notification");
    attempted = true;
    const link = content["m.relates_to"];
    if (content.notification_type !== "ring" ||
        link?.rel_type !== "m.reference" || !link.event_id) {
      stopped();
      throw Error("unexpected notification");
    }
    await wait();
    if (!active(link.event_id)) {
      stopped();
      throw Error("ring cancelled");
    }
    return send({ ...content, sender_ts: Date.now() });
  };
}
