// Feed fresh Rust SDK receivers only synthetic, in-memory Matrix events.
const assert = require("node:assert/strict");
const { execFileSync } = require("node:child_process");
const sdk = require("@matrix-org/matrix-sdk-crypto-wasm");

const bot = "@bot:example.org";
const ghost = "@ghost:example.org";
const mark = (machine, request, response) =>
    machine.markRequestAsSent(request.id, request.type, JSON.stringify(response));

async function createReceiver(index) {
    const user = "@viewer" + index + ":example.org";
    const room = "!portal" + index + ":example.org";
    const machine = await sdk.OlmMachine.initialize(new sdk.UserId(user), new sdk.DeviceId("TEST"));
    const requests = await machine.outgoingRequests();
    const upload = requests.find(q => q.type === sdk.RequestType.KeysUpload);
    const keys = JSON.parse(upload.body);
    const otks = Object.entries(keys.one_time_keys);
    await mark(machine, upload, { one_time_key_counts: { signed_curve25519: otks.length } });
    return { machine, user, room, otks, device: keys.device_keys };
}

async function verify(receiver, directory, tracked, cases, exchanges) {
    const { machine, user, room } = receiver;
    await machine.updateTrackedUsers([...tracked].map(id => new sdk.UserId(id)));
    for (const q of await machine.outgoingRequests()) {
        if (q.type === sdk.RequestType.KeysQuery) await mark(machine, q, directory);
    }
    const toDevice = exchanges.map((exchange, i) => ({
        type: "m.room.encrypted", sender: cases[i].owner, content: exchange.Deliveries[user].ToDevice,
    }));
    await machine.receiveSyncChanges(JSON.stringify(toDevice), new sdk.DeviceLists(), new Map());

    for (const [i, { sender, expected }] of cases.entries()) {
        const event = JSON.stringify({
            event_id: "$fixture" + i, type: "m.room.encrypted", origin_server_ts: Date.now(),
            sender, content: exchanges[i].Deliveries[user].Message,
        });
        const result = await machine.decryptRoomEvent(event, new sdk.RoomId(room),
            new sdk.DecryptionSettings(sdk.TrustRequirement.Untrusted));
        assert.equal(JSON.parse(result.event).content.body, "test");
        assert.equal(result.sender.toString(), sender);
        // SchildiChat Next 0.11.11 uses strict=false for timeline shields.
        const shield = result.shieldState(false);
        assert.equal(sdk.ShieldStateCode[shield.code] ?? "None", expected);
        assert.equal(shield.color, expected === "None" ? sdk.ShieldColor.None : sdk.ShieldColor.Red);
    }
}

async function run(label, cases, numRooms = 1) {
    const receivers = [];
    try {
        const directory = { device_keys: {}, master_keys: {}, self_signing_keys: {}, failures: {} };
        for (let i = 0; i < numRooms; i++) {
            const receiver = await createReceiver(i);
            receivers.push(receiver);
            directory.device_keys[receiver.user] = { TEST: receiver.device };
        }
        const tracked = new Set();
        const sessions = new Set();
        const exchanges = [];
        for (const { owner, signed, sender } of cases) {
            assert.ok(!directory.device_keys[owner], "each machine owns a different account");
            tracked.add(owner);
            tracked.add(sender);
            const input = JSON.stringify({
                Owner: owner, Signed: signed,
                Receivers: receivers.map(r => ({
                    User: r.user, Room: r.room, Device: r.device, OTK: Object.fromEntries([r.otks.pop()]),
                })),
            });
            const exchange = JSON.parse(execFileSync(process.argv[2], [], { input, timeout: 20000 }));
            exchanges.push(exchange);
            directory.device_keys[owner] = { TEST: exchange.Device };
            if (signed) {
                directory.master_keys[owner] = exchange.Master;
                directory.self_signing_keys[owner] = exchange.SelfSigning;
            }
            for (const d of Object.values(exchange.Deliveries)) {
                assert.ok(d.Message.session_id);
                sessions.add(d.Message.session_id);
            }
        }
        assert.equal(sessions.size, cases.length * numRooms);
        for (const receiver of receivers) await verify(receiver, directory, tracked, cases, exchanges);
        console.log(label, "OK", sessions.size);
    } finally {
        for (const r of receivers) r.machine.close();
    }
}

(async () => {
    assert.equal(sdk.getVersions().matrix_sdk_crypto, "0.21.0");
    await run("Signed bot", [{ owner: bot, sender: bot, signed: true, expected: "None" }]);
    await run("MismatchedSender", [{ owner: bot, sender: ghost, signed: true, expected: "MismatchedSender" }]);
    await run("UnsignedDevice", [{ owner: ghost, sender: ghost, signed: false, expected: "UnsignedDevice" }]);
    const signedGhost = { owner: ghost, sender: ghost, signed: true, expected: "None" };
    await run("Signed ghost", [signedGhost]);
    await run("Signed group authors", Array.from({ length: 20 }, (_, i) => {
        const owner = "@author" + i + ":example.org";
        return { owner, sender: owner, signed: true, expected: "None" };
    }));
    await run("Same ghost in two rooms with different owners", [signedGhost], 2);
})().catch(err => {
    console.error(err.description ?? err.message?.split("\n")[0] ?? "SDK error");
    process.exitCode = 1;
});
