// Element may open separate publishing and subscribing sessions on one SFU.
// A transport with no tracks is not itself proof of a second human.
export function selectPeer(members, participants, { owner, userId, deviceId }) {
  const expected = members.filter((m) => m.userId === owner);
  const member = expected[0];
  const matches = participants.filter(
    (p) =>
      member &&
      (member.backendIdentities?.includes(p.identity) ||
        p.identity === owner + ":" + member.deviceId),
  );
  const unexpected = members.some(
    (m) =>
      m.userId !== owner && (m.userId !== userId || m.deviceId !== deviceId),
  );
  const unknownPublisher = participants.some(
    (p) => !matches.includes(p) && p.trackPublications.size > 0,
  );
  const allowed =
    !unexpected &&
    expected.length <= 1 &&
    matches.length <= 1 &&
    !(matches.length && unknownPublisher);
  return {
    allowed,
    member,
    peer: allowed ? matches[0] : undefined,
    count: matches.length,
  };
}

// The SDK indexes a decline by the exact outgoing notification, not the
// room or the membership event. A pre-existing decline must not end a new ring.
export function ownerDeclined(room, owner, notificationId) {
  if (!notificationId || !owner) return false;
  const type = "org.matrix.msc4310.rtc.decline";
  const indexed = room.getUnfilteredTimelineSet().relations
    .getChildEventsForEvent(notificationId, "m.reference", type);
  const matches = (event) => {
    const relation = event?.getContent()?.["m.relates_to"];
    return event?.getSender() === owner &&
      event.getRoomId() === room.roomId &&
      event.getType() === type &&
      relation?.rel_type === "m.reference" &&
      relation.event_id === notificationId;
  };
  if (indexed?.getRelations().some(matches)) return true;
  return matches(room._unstable_getKeyedStickyEvent?.(owner, type, notificationId));
}

// A MatrixRTC membership may precede the microphone subscription.
export function liveMicReady(mic) {
  const track = mic?.track?.mediaStreamTrack;
  return !!(mic?.isEncrypted && mic.isSubscribed && !mic.isMuted &&
    track?.kind === "audio" && track.readyState === "live" &&
    track.enabled && !track.muted);
}
