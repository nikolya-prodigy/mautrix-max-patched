// The two Web Audio graphs have disjoint sources. The browser neither
// captures its own microphone nor plays a remote track on its speakers.
export async function openAudioLink(ac, signal, failed) {
  const pc = new RTCPeerConnection({ iceServers: [] });
  const toBrowser = ac.createMediaStreamDestination();
  const toGo = ac.createMediaStreamDestination();
  let incoming, source, current, sink;
  const remoteSink = new Audio();
  remoteSink.muted = true;
  const close = () => {
    source?.disconnect();
    incoming?.disconnect();
    remoteSink.srcObject = null;
    if (sink) sink.srcObject = null;
    pc.close();
    for (const d of [toBrowser, toGo])
      d.stream.getTracks().forEach((t) => t.stop());
  };
  signal.addEventListener("abort", close, { once: true });
  pc.onconnectionstatechange = () => {
    if (["failed", "disconnected"].includes(pc.connectionState)) failed();
  };
  pc.ontrack = ({ track }) => {
    if (track.kind !== "audio" || incoming) return failed();
    const input = new MediaStream([track]);
    sink = new Audio();
    sink.muted = true;
    sink.srcObject = input;
    void sink.play().catch(failed);
    incoming = ac.createMediaStreamSource(input);
    incoming.connect(toBrowser);
  };
  try {
    signal.throwIfAborted();
    const offer = await window.linkOffer();
    signal.throwIfAborted();
    await pc.setRemoteDescription(offer);
    pc.addTrack(toGo.stream.getAudioTracks()[0], toGo.stream);
    const answer = await pc.createAnswer();
    await pc.setLocalDescription(answer);
    await window.linkAnswer(answer.sdp);
    signal.throwIfAborted();
    if (!incoming) throw Error("no incoming audio");
    return {
      track: toBrowser.stream.getAudioTracks()[0],
      setSource(track) {
        if (signal.aborted || current === track) return;
        source?.disconnect();
        source = undefined;
        remoteSink.srcObject = null;
        current = track;
        if (!track) return;
        if (track.kind !== "audio" || track.readyState !== "live")
          return failed();
        const remote = new MediaStream([track]);
        remoteSink.srcObject = remote;
        void remoteSink.play().catch(() => {
          if (!signal.aborted && current === track) failed();
        });
        source = ac.createMediaStreamSource(remote);
        source.connect(toGo);
      },
    };
  } catch (e) {
    close();
    throw e;
  }
}
