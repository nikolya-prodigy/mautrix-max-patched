import { attach } from "./tunnel.mjs";
import { isIPv4 } from "node:net";
import { installLink } from "./link-host.mjs";
import { build } from "esbuild";
import { chromium } from "playwright-core";
import fs from "node:fs";
import http from "node:http";
import { once } from "node:events";
import { setTimeout as delay } from "node:timers/promises";
// Keep the device session and IndexedDB out of the source tree.
const path = process.env.RTC_CONFIG;
const profile = process.env.RTC_PROFILE;
if (!path || !profile || !profile.startsWith("/") || !path.startsWith("/"))
  throw Error("Set RTC_CONFIG and RTC_PROFILE to private absolute paths");
if ((fs.statSync(path).mode & 0o077) !== 0)
  throw Error("RTC_CONFIG must be private");
fs.mkdirSync(profile, { recursive: true, mode: 0o700 });
if ((fs.statSync(profile).mode & 0o077) !== 0)
  throw Error("RTC_PROFILE must be private");
const config = JSON.parse(fs.readFileSync(path, "utf8"));
for (const field of [
  "baseUrl",
  "service",
  "owner",
  "userId",
  "accessToken",
  "roomId",
  "deviceId",
]) {
  if (typeof config[field] !== "string" || !config[field])
    throw Error("Missing " + field);
}
for (const field of ["baseUrl", "service"]) {
  const url = new URL(config[field]);
  if (
    url.protocol !== "https:" ||
    url.username ||
    url.password ||
    url.search ||
    url.hash
  )
    throw Error("Expected an HTTPS endpoint");
}
if (
  config.owner === config.userId ||
  !config.owner.startsWith("@") ||
  !config.roomId.startsWith("!")
)
  throw Error("Check owner and roomId");
if (
  config.localRoute &&
  (!isIPv4(config.localRoute) ||
    !/^(?:10\.|172\.(?:1[6-9]|2[0-9]|3[01])\.|192\.168\.)/.test(
      config.localRoute,
    ))
)
  throw Error("localRoute must be a private IPv4 address");
let stopLink, tunnel;
config.audioLink = !!process.env.RTC_LINK;
config.ring = process.env.RTC_RING === "once";
config.delayRing = config.ring && process.env.RTC_DELAY_RING === "yes";
config.live = !!process.env.RTC_TUNNEL;
if (config.live && !(config.audioLink && config.delayRing))
  throw Error("Live audio requires a single delayed ring and a local link");
const result = await build({
  entryPoints: ["participant.js"],
  bundle: true,
  format: "esm",
  write: false,
  platform: "browser",
  define: { "process.env.NODE_ENV": '"production"', global: "globalThis" },
  logLevel: "silent",
});
const files = new Map([
  ["/", ["text/html", '<script type="module" src="/client.js"></script>']],
  ["/client.js", ["text/javascript", result.outputFiles[0].contents]],
  [
    "/worker.js",
    [
      "text/javascript",
      fs.readFileSync(
        "node_modules/livekit-client/dist/livekit-client.e2ee.worker.js",
      ),
    ],
  ],
  [
    "/pkg/matrix_sdk_crypto_wasm_bg.wasm",
    [
      "application/wasm",
      fs.readFileSync(
        "node_modules/@matrix-org/matrix-sdk-crypto-wasm/pkg/matrix_sdk_crypto_wasm_bg.wasm",
      ),
    ],
  ],
]);
const server = http.createServer((req, res) => {
  const file = files.get(req.url);
  if (!file || req.headers.host !== "127.0.0.1:" + server.address().port) {
    res.writeHead(404);
    res.end();
    return;
  }
  res.writeHead(200, {
    "content-type": file[0],
    "cache-control": "no-store",
    "permissions-policy": "microphone=(), camera=()",
  });
  res.end(file[1]);
});
server.listen(48193, "127.0.0.1");
await once(server, "listening");
let browser, page;
const stop = new AbortController();
const requestStop = () => stop.abort();
process.on("SIGTERM", requestStop);
process.on("SIGINT", requestStop);
const stopped = once(stop.signal, "abort").then(() => false);
try {
  browser = await chromium.launchPersistentContext(profile, {
    executablePath: process.env.CHROME_BIN || "/usr/bin/google-chrome-stable",
    chromiumSandbox: true,
    handleSIGINT: false,
    handleSIGTERM: false,
    args: [
      "--autoplay-policy=no-user-gesture-required",
      "--disable-background-networking",
    ],
  });
  page = await browser.newPage();
  page.on("pageerror", (err) => console.log("browser error", err.name));
  await page.exposeFunction("probeReport", (s) => {
    if (typeof s === "string" && /^[a-z0-9 ._-]{1,90}$/i.test(s))
      console.log(new Date().toISOString().slice(11, 19), s);
  });

  await page.goto("http://127.0.0.1:" + server.address().port);
  await page.waitForFunction(() => typeof window.run === "function", null, {
    timeout: 5000,
  });
  if (config.live) {
    tunnel = attach(process.env.RTC_TUNNEL, requestStop);
    page.once("close", tunnel.close);
    page.once("crash", tunnel.close);
    await page.exposeFunction("stopLive", tunnel.close);
  }
  if (config.audioLink) stopLink = await installLink(page, process.env.RTC_LINK, tunnel);
  if (tunnel) {
    console.log("waiting for MAX");
    await Promise.race([tunnel.ready, stopped]);
  }
  const ok = !stop.signal.aborted && await Promise.race([
    page.evaluate((opts) => window.run(opts), config),
    stopped,
  ]);
  if (!ok && !stop.signal.aborted) throw Error("not ready");
  const start = Date.now();
  while (
    !stop.signal.aborted &&
    Date.now() - start < 20 * 60000 &&
    !(await page.evaluate(() => window.finished))
  )
    await delay(500, undefined, { signal: stop.signal }).catch((e) => {
      if (e.name !== "AbortError") throw e;
    });
} finally {
  tunnel?.close();
  try {
    // Bound shutdown if a transport hangs. The SDK's leave timeout is 3.5 s.
    await Promise.race([
      page?.evaluate(() => {
        window.finished = true;
        return window.finish?.();
      }),
      delay(5500, undefined, { ref: false }),
    ]);
  } catch {}
  if (stopLink) {
    const counts = await stopLink().catch(() => undefined);
    console.log("audio counts",counts ? JSON.stringify(counts) : "unavailable");
  }
  await browser?.close();
  server.close();
}
