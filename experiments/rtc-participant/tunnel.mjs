import { spawn } from "node:child_process";
import { isAbsolute } from "node:path";

// A single private SSH process. Only R (offer) may arrive before the browser
// explicitly confirms the owner's encrypted MatrixRTC participation.
export function attach(path, stop) {
  if (!isAbsolute(path)) throw Error("Expected an absolute tunnel path");
  const child = spawn(path, [], {
    stdio: ["pipe", "pipe", "ignore"],
    env: { PATH: "/usr/bin:/bin", LANG: "C" },
  });
  let offered = false, answered = false, closed = false, media;
  function close() {
    if (closed) return;
    closed = true;
    media?.destroy();
    child.stdin.end();
    if (child.exitCode === null && child.signalCode === null) {
      const kill = setTimeout(() => child.kill("SIGKILL"), 1500);
      kill.unref();
      child.once("close", () => clearTimeout(kill));
    }
    stop();
  }
  for (const stream of [child, child.stdin, child.stdout])
    stream.on("error", close);
  child.once("exit", close);
  child.stdout.once("end", close);
  const ready = new Promise((resolve) => {
    child.stdout.once("data", (bytes) => {
      child.stdout.pause();
      if (closed || bytes.length !== 1 || bytes[0] !== 82) return close();
      offered = true;
      resolve(true);
    });
  });
  function answer(socket) {
    if (!offered || answered || closed || !socket || socket.destroyed)
      throw Error("No active offer");
    answered = true;
    media = socket;
    media.once("close", close);
    child.stdin.write("A");
    media.pipe(child.stdin);
    child.stdout.pipe(media);
  }
  return { ready, answer, close };
}
