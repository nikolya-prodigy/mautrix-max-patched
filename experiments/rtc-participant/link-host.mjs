import { spawn } from "node:child_process";
import { once } from "node:events";
import { createInterface } from "node:readline";
import { isAbsolute } from "node:path";

// No listening socket for signaling. Keep SDP and raw child output private.
export async function installLink(page, path, tunnel) {
  if (!isAbsolute(path)) throw Error("Expected an absolute local link path");
  let child,
    lines,
    result,
    answered = false;
  const fail = () => {
    throw Error("audio link unavailable");
  };
  const read = async () => {
    try {
      const { value } = await lines.next();
      if (!value || value.length > 131072) return fail();
      return JSON.parse(value);
    } catch {
      return fail();
    }
  };
  await page.exposeFunction("linkOffer", async () => {
    if (child) return fail();
    child = spawn(path, tunnel ? ["live"] : [], {
      stdio: ["pipe", "pipe", "ignore", tunnel ? "pipe" : "ignore"],
      env: { PATH: "/usr/bin:/bin", LANG: "C" },
    });
    if (tunnel) {
      child.once("exit", tunnel.close);
      child.stdio[3]?.on("error", tunnel.close);
    }
    child.on("error", () => tunnel?.close());
    child.stdin.on("error", () => {});
    lines = createInterface({ input: child.stdout })[Symbol.asyncIterator]();
    const offer = await read();
    if (offer.type !== "offer" || !offer.sdp.includes("127.0.0.1"))
      return fail();
    return offer;
  });
  await page.exposeFunction("linkAnswer", async (sdp) => {
    if (
      answered ||
      !child ||
      typeof sdp !== "string" ||
      sdp.length > 65536 ||
      sdp.includes("a=candidate:")
    )
      return fail();
    answered = true;
    child.stdin.write(JSON.stringify({ type: "answer", sdp }) + "\n");
    if (!(await read()).ready) return fail();
    result = read().catch(() => null);
    return true;
  });
  if (tunnel) {
    await page.exposeFunction("linkLive", () => {
      if (!result) return fail();
      tunnel.answer(child.stdio[3]);
    });
  }
  return async () => {
    if (!child) return;
    if (child.exitCode === null && child.signalCode === null) {
      const closed = once(child, "close").catch(() => {});
      const kill = setTimeout(() => child.kill("SIGKILL"), 2000);
      child.stdin.end();
      await closed;
      clearTimeout(kill);
    }
    const data = await result;
    if (!data) return;
    const counts = {};
    for (const k of tunnel ? ["sent", "received"] : ["sent", "received", "active", "loop", "reference"]) {
      if (!Number.isSafeInteger(data[k]) || data[k] < 0) return fail();
      counts[k] = data[k];
    }
    return counts;
  };
}
