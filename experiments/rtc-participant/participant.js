import { openAudioLink } from "./audio-link.js";
import { delayRing } from "./ring.js";
import { ownerDeclined, selectPeer } from "./scope.js";
import { createClient } from "matrix-js-sdk";
import { Room, RoomEvent, BaseKeyProvider, Track } from "livekit-client";
const pause = (ms) => new Promise((r) => setTimeout(r, ms));
const report = window.probeReport;
window.run = async (opts) => {
  if (window.finished) return false;
  const { accessToken, baseUrl, deviceId, userId, owner, service, roomId } =
    opts;
  let step = "matrix",
    session,
    lk,
    ac,
    link,
    linkPeer,
    linkDeadline,
    ring,
    monitor,
    deadline,
    closing,
    notificationId,
    done = false,
    seen = false,
    ready = false,
    remoteKey = "",
    ownKey = false,
    started = false;
  const client = createClient({
    accessToken,
    baseUrl,
    deviceId,
    userId,
    disableVoip: true,
  });
  const abort = new AbortController();
  const checkpoint = () => {
    if (done || window.finished) throw Error("cancelled");
  };
  // Signal the page immediately, even while the runner awaits window.run().
  // Every caller waits for the same leave operation before closing Chromium.
  window.finish = () => {
    if (closing) return closing;
    window.finished = done = true;
    ready = false;
    clearTimeout(deadline);
    clearTimeout(linkDeadline);
    clearInterval(monitor);
    clearInterval(ring);
    abort.abort();
    if (opts.live) void window.stopLive();
    closing = (async () => {
      const tasks = [];
      if (session?.isJoined()) {
        tasks.push(session.leave(3500).then(
          (ok) => report(ok ? "left rtc" : "leave unconfirmed"),
          () => report("leave unconfirmed"),
        ));
      }
      if (ac) tasks.push(ac.close());
      if (lk) tasks.push(lk.disconnect());
      await Promise.allSettled(tasks);
      client.stopClient();
      await report("stopped");
    })();
    return closing;
  };
  try {
    await client.initRustCrypto({ useIndexedDB: true });
    checkpoint();
    await client.startClient({ initialSyncLimit: 0 });
    for (let i = 0; i < 150 && !done && !client.isInitialSyncComplete(); i++)
      await pause(150);
    checkpoint();
    const room = client.getRoom(roomId);
    if (!room || !room.currentState.getStateEvents("m.room.encryption", ""))
      throw Error("room");
    const check = () =>
      room
        .getJoinedMembers()
        .every((m) => m.userId === owner || m.userId === userId);
    if (
      !check() ||
      room.getMyMembership() !== "join" ||
      room.getJoinRule() !== "invite"
    )
      throw Error("members");
    await report("encrypted room ready");
    checkpoint();
    session = client.matrixRTC.getRoomSession(room);
    const identity = userId + ":" + deviceId;
    class Keys extends BaseKeyProvider {
      constructor() {
        super({ ratchetWindowSize: 10, keyringSize: 256 });
      }
      async accept(bytes, index, member, id) {
        if (![userId, owner].includes(member.userId) || !id || done) return;
        if (member.userId === userId && member.deviceId !== deviceId) return;
        const material = await crypto.subtle.importKey(
          "raw",
          bytes,
          "HKDF",
          false,
          ["deriveBits", "deriveKey"],
        );
        this.onSetEncryptionKey(material, id, index);
        if (member.userId === userId) ownKey = id === identity;
        else remoteKey = id;
        await report(
          member.userId === owner ? "peer key ready" : "own key ready",
        );
      }
    }
    const provider = new Keys();
    session.on("encryption_key_changed", (...args) =>
      provider.accept(...args).catch(() => report("key error")),
    );
    session.on("membership_manager_error", () => {
      report("membership failed");
      window.finished = true;
    });
    step = "openid";
    const openid_token = await client.getOpenIdToken();
    checkpoint();
    step = "jwt";
    const res = await fetch(service + "/sfu/get", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ room: roomId, openid_token, device_id: deviceId }),
      redirect: "error",
      signal: abort.signal,
    });
    await report("jwt status " + res.status);
    if (!res.ok) throw Error("jwt");
    const { url, jwt } = await res.json();
    checkpoint();
    if (new URL(url).protocol !== "wss:") throw Error("transport");
    step = "livekit";
    // Optional local route to a self-hosted LiveKit server behind the same NAT.
    const rtcHost = opts.localRoute;
    if (rtcHost && new URL(url).hostname === new URL(service).hostname) {
      const original = RTCPeerConnection.prototype.addIceCandidate;
      const routed = new WeakSet();
      RTCPeerConnection.prototype.addIceCandidate = async function (
        c,
        ...extra
      ) {
        const res = await original.call(this, c, ...extra);
        const f = c?.candidate?.split(" ");
        if (
          f &&
          !routed.has(this) &&
          f[7] === "host" &&
          f[5] === "7882" &&
          f[2].toLowerCase() === "udp"
        ) {
          routed.add(this);
          f[4] = rtcHost;
          const clean = c.toJSON?.() || c;
          await original.call(this, { ...clean, candidate: f.join(" ") });
          await report("added local route");
        }
        return res;
      };
    }
    lk = new Room({
      e2ee: { keyProvider: provider, worker: new Worker("/worker.js") },
      adaptiveStream: false,
      dynacast: false,
    });
    lk.on(RoomEvent.EncryptionError, () => {
      ready = false;
      report("encryption error");
      window.finished = true;
    });
    lk.on(RoomEvent.Disconnected, () => {
      if (!done) {
        report("disconnected");
        window.finished = true;
      }
    });
    lk.on(RoomEvent.TrackSubscribed, (track, pub) => {
      if (track.kind === "audio")
        report("remote audio encrypted " + Boolean(pub.isEncrypted));
    });
    await lk.setE2EEEnabled(true);
    checkpoint();
    await lk.connect(url, jwt, {
      autoSubscribe: false,
      peerConnectionTimeout: 18000,
    });
    if (lk.localParticipant.identity !== identity) throw Error("identity");
    await report("livekit connected");
    checkpoint();
    step = "membership";
    if (opts.ring) {
      if (
        !check() ||
        !room.getJoinedMembers().some((m) => m.userId === owner) ||
        session.memberships.length ||
        lk.remoteParticipants.size
      )
        throw Error("busy");
      if (opts.delayRing) {
        delayRing(session, {
          wait: () => pause(4000),
          active: (eventId) => {
            const members = session.memberships;
            return !done && !window.finished && !seen && check() &&
              room.getJoinedMembers().some((m) => m.userId === owner) &&
              room.getJoinRule() === "invite" &&
              session.isJoined() && members.length === 1 &&
              members[0].userId === userId && members[0].deviceId === deviceId &&
              members[0].eventId === eventId && !lk.remoteParticipants.size;
          },
          stopped: () => { if (!done) void window.finish(); },
        });
      }
      session.once("did_send_call_notification", ({ event_id }) => {
        if (done) return;
        notificationId = event_id;
        report("ring sent");
      });
      deadline = setTimeout(() => {
        if (!seen) void window.finish();
      }, 55000);
    }
    session.join(
      { userId, deviceId, memberId: identity },
      [
        {
          type: "livekit",
          livekit_service_url: service,
          livekit_alias: roomId,
        },
      ],
      {
        manageMediaKeys: true,
        callIntent: "m.audio",
        notificationType: opts.ring ? "ring" : undefined,
        notificationLifetimeMs: 45000,
        unstableSendStickyEvents: false,
        delayedLeaveEventDelayMs: 8000,
        delayedLeaveEventRestartMs: 4000,
      },
    );
    for (
      let i = 0;
      i < 120 && !done && !session.memberships.some((m) => m.userId === userId);
      i++
    )
      await pause(150);
    checkpoint();
    if (!session.memberships.some((m) => m.userId === userId))
      throw Error("membership");
    await report("membership published");
    checkpoint();
    let prev = "",
      leaves = 0;
    async function publish() {
      if (started) return;
      started = true;
      ac = new AudioContext({ sampleRate: 48000 });
      await ac.resume();
      checkpoint();
      if (opts.audioLink) {
        linkDeadline = setTimeout(() => void window.finish(), 40000);
        link = await openAudioLink(ac, abort.signal, () => void window.finish());
        checkpoint();
        if (!ready) return void window.finish();
        const pub = await lk.localParticipant.publishTrack(
          link.track, { source: Track.Source.Microphone, dtx: false },
        );
        checkpoint();
        if (!pub.isEncrypted) return void window.finish();
        if (opts.live) {
          const { allowed, peer } = selectPeer(
            session.memberships, [...lk.remoteParticipants.values()],
            { owner, userId, deviceId },
          );
          if (!notificationId || !ready || !check() || !session.isJoined() ||
              room.getJoinRule() !== "invite" || !lk.isE2EEEnabled ||
              !allowed || !peer || peer.identity !== linkPeer ||
              !room.getJoinedMembers().some((m) => m.userId === owner) ||
              ownerDeclined(room, owner, notificationId))
            return void window.finish();
          await window.linkLive();
        }
        await report("audio link encrypted");
        return;
      }
      const dest = ac.createMediaStreamDestination();
      const tone = () => {
        if (!ready || done) return;
        const at = ac.currentTime;
        for (const [delta, hz] of [
          [0, 500],
          [0.35, 750],
        ]) {
          const osc = ac.createOscillator(),
            gain = ac.createGain(),
            t = at + delta;
          osc.frequency.value = hz;
          gain.gain
            .setValueAtTime(0, t)
            .linearRampToValueAtTime(0.055, t + 0.02)
            .linearRampToValueAtTime(0, t + 0.19);
          osc.connect(gain).connect(dest);
          osc.start(t);
          osc.stop(t + 0.21);
        }
      };
      const pub = await lk.localParticipant.publishTrack(
        dest.stream.getAudioTracks()[0],
        { source: Track.Source.Microphone, dtx: false },
      );
      checkpoint();
      if (!pub.isEncrypted) {
        window.finished = true;
        return;
      }
      await report("synthetic track encrypted");
      checkpoint();
      tone();
      ring = setInterval(tone, 6000);
    }
    monitor = setInterval(() => {
      if (done || window.finished) return;
      const members = session.memberships;
      const {
        allowed,
        peer: p,
        member: other,
        count,
      } = selectPeer(members, [...lk.remoteParticipants.values()], {
        owner,
        userId,
        deviceId,
      });
      if (!check() || !allowed || (opts.audioLink && room.getJoinRule() !== "invite")) {
        report("outside test scope");
        ready = false;
        window.finished = true;
        return;
      }
      const state =
        "members " +
        members.length +
        " peers " +
        count +
        " keys " +
        Number(ownKey) +
        Number(Boolean(remoteKey)) +
        " e2ee " +
        Boolean(lk.isE2EEEnabled);
      if (state !== prev) {
        report(state);
        prev = state;
      }
      if (other || p) seen = true;
      if (!seen && ownerDeclined(room, owner, notificationId)) {
        report("owner declined");
        void window.finish();
        return;
      }
      if (seen && !other && !p) {
        if (++leaves > 5) window.finished = true;
      } else leaves = 0;
      ready = !!(
        p &&
        other &&
        ownKey &&
        remoteKey === p.identity &&
        lk.isE2EEEnabled
      );
      if (opts.audioLink && linkPeer &&
          (!ready || p.identity !== linkPeer || !session.isJoined() ||
            !room.getJoinedMembers().some((m) => m.userId === owner))) {
        void window.finish();
        return;
      }
      if (!ready) return;
      if (opts.audioLink) {
        if (!session.isJoined() || !room.getJoinedMembers().some((m) => m.userId === owner))
          return void window.finish();
        linkPeer = p.identity;
        const mics = [...p.audioTrackPublications.values()].filter(
          (pub) => pub.source === Track.Source.Microphone,
        );
        if (mics.length > 1 || mics.some((pub) => !pub.isEncrypted))
          return void window.finish();
        const mic = mics[0];
        if (mic && !mic.isSubscribed) mic.setSubscribed(true);
        link?.setSource(mic?.isMuted ? null : mic?.track?.mediaStreamTrack);
      } else {
        for (const pub of p.audioTrackPublications.values())
          if (pub.isEncrypted && !pub.isSubscribed) pub.setSubscribed(true);
      }
      publish().catch(() => {
        report("publish failed");
        window.finished = true;
      });
    }, opts.audioLink ? 250 : 1000);
    return true;
  } catch (e) {
    if (done) return false;
    await report(
      "failed " +
        step +
        " " +
        e.name +
        " " +
        (e.reasonName || "other") +
        " " +
        (e.httpStatus || 0),
    );
    return false;
  }
};
