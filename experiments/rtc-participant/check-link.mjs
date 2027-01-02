import { attach } from "./tunnel.mjs";
import { resolve } from "node:path";
import { chromium } from "playwright-core";
import { build } from "esbuild";
import assert from "node:assert/strict";
import { installLink } from "./link-host.mjs";

const { outputFiles } = await build({
  entryPoints: ["audio-link.js"],
  bundle: true,
  format: "iife",
  globalName: "AudioLink",
  write: false,
});
const browser = await chromium.launch({
  executablePath: process.env.CHROME_BIN || "/usr/bin/google-chrome-stable",
  chromiumSandbox: true,
  args: [
    "--autoplay-policy=no-user-gesture-required",
    "--disable-background-networking",
  ],
});
let stop, counts, outcome, tunnel;
const echo = process.argv[2] === "--echo";
const timeout = setTimeout(() => browser.close(), 18000);
try {
  const page = await browser.newPage();
  if (echo) {
    tunnel = attach(resolve("fixtures/echo.mjs"), () => {});
    await tunnel.ready;
  }
  stop = await installLink(page, process.env.RTC_LINK, tunnel);
  await page.addScriptTag({ content: outputFiles[0].text });
  outcome = await page.evaluate(async () => {
    const ac = new AudioContext({ sampleRate: 48000 });
    await ac.resume();
    const controller = new AbortController();
    const link = await AudioLink.openAudioLink(ac, controller.signal, () =>
      controller.abort(),
    );
    if (window.linkLive) await window.linkLive();
    const osc = ac.createOscillator(),
      gain = ac.createGain(),
      local = ac.createMediaStreamDestination();
    osc.frequency.value = 930;
    gain.gain.value = 0.07;
    osc.connect(gain).connect(local);
    osc.start();
    link.setSource(local.stream.getAudioTracks()[0]);
    const analyser = ac.createAnalyser();
    analyser.fftSize = 4096;
    analyser.smoothingTimeConstant = 0;
    ac.createMediaStreamSource(new MediaStream([link.track])).connect(analyser);
    const data = new Float32Array(analyser.frequencyBinCount);
    let voice = 0,
      echo = 0,
      peak = -999;
    const sink = ac.createGain();
    sink.gain.value = 0;
    analyser.connect(sink).connect(ac.destination);
    for (let i = 0; i < (window.linkLive ? 240 : 60); i++) {
      if (i === (window.linkLive ? 210 : 40)) link.setSource(null);
      await new Promise((r) => setTimeout(r, 50));
      analyser.getFloatFrequencyData(data);
      peak = Math.max(peak, ...data);
      if (data[53] > -52) voice++;
      if (data[79] > -52) echo++;
    }
    const failed = controller.signal.aborted;
    controller.abort();
    await ac.close();
    return { voice, echo, failed, peak };
  });
} finally {
  clearTimeout(timeout);
  try {
    counts = await stop?.();
  } finally {
    tunnel?.close();
    await browser.close();
  }
}
console.log(outcome, counts);
if (echo) {
  assert.ok(!outcome.failed && outcome.echo >= 2 && outcome.voice === 0);
  assert.ok(counts?.sent > 450 && counts.received > 450);
} else {
  assert.ok(!outcome.failed && outcome.voice >= 2 && outcome.echo === 0);
  assert.ok(counts?.reference > 60 && counts.loop === 0 && counts.active < 250);
}
