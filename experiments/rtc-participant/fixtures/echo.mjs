#!/usr/bin/env node
// Synthetic check-link audio only. No network or external account.
import { stdin, stdout } from "node:process";
stdout.write("R");
stdin.once("data", (data) => {
  if (data.toString() !== "A") process.exit(1);
  stdout.write("M");
  stdin.once("data", (reply) => {
    if (reply[0] !== 89) process.exit(1);
    stdout.write(reply.subarray(1));
    stdin.pipe(stdout);
  });
});
