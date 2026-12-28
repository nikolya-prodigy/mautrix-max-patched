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
