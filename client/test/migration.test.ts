import { afterEach, describe, expect, test } from "bun:test";

import type { MockWebSocket } from "./helpers.js";
import {
    CHANNEL_ID,
    CLIENT_ID,
    connectNode,
    connectPlayerVoice,
    createTestClient,
    GUILD_ID,
    sleep
} from "./helpers.js";
import { Player } from "../src/player.js";

const STREAM_URL = "http://radio.test/stream";

const ORIGINAL_TOKEN_AGE = Player.VOICE_TOKEN_MAX_AGE;
const ORIGINAL_TOKEN_TIMEOUT = Player.MIGRATION_TOKEN_TIMEOUT;

function setVoiceWindows(tokenAgeMs: number, tokenTimeoutMs: number): void {
    Object.defineProperty(Player, "VOICE_TOKEN_MAX_AGE", { value: tokenAgeMs, configurable: true, writable: true });
    Object.defineProperty(Player, "MIGRATION_TOKEN_TIMEOUT", { value: tokenTimeoutMs, configurable: true, writable: true });
}

async function setupMigration() {
    const { client, requests, shardUpdates } = createTestClient();
    const { node: nodeA, socket: socketA } = await connectNode(client, "a", "sessA");
    const { node: nodeB, socket: socketB } = await connectNode(client, "b", "sessB");

    const player = client.getPlayer(GUILD_ID, { nodeId: "a" });
    await connectPlayerVoice(player, socketA);

    return { requests, shardUpdates, player, nodeA, socketA, nodeB, socketB };
}

function sendMigrateReady(socket: MockWebSocket): void {
    socket.simulateMessage(JSON.stringify({
        op: 9,
        d: {
            guild_id: GUILD_ID,
            url: STREAM_URL,
            position: 1_234,
            state: "playing",
            requester_id: "user1"
        }
    }));
}

function sendVoiceConnect(socket: MockWebSocket): void {
    socket.simulateMessage(JSON.stringify({ op: 1, d: { guild_id: GUILD_ID, channel_id: CHANNEL_ID } }));
}

function playBodies(host: string, requests: { url: string; body: string | undefined; }[]): { url?: string; start_time?: number; }[] {
    return requests
        .filter((request) => request.url.startsWith(`http://${host}.test`) && request.url.includes("/play"))
        .map((request) => JSON.parse(request.body ?? "{}"));
}

describe("Player migration", () => {
    afterEach(() => {
        setVoiceWindows(ORIGINAL_TOKEN_AGE, ORIGINAL_TOKEN_TIMEOUT);
    });

    test("migrates a playing player and resumes on the new node", async () => {
        const { requests, player, socketA, socketB, nodeB } = await setupMigration();
        player._onTrackStart({ guild_id: GUILD_ID, track: { url: STREAM_URL } });

        const migration = player.moveNode(nodeB);

        // The migrate request went to the old node.
        expect(socketA.sent.some((raw) => (JSON.parse(raw) as { op: number; }).op === 1)).toBe(true);

        sendMigrateReady(socketA);
        await migration;
        expect(player.node).toBe(nodeB);

        // The new node got the voice update with the cached credentials.
        const voiceUpdate = JSON.parse(socketB.sent[0]) as { op: number; d: { event: { token: string; }; }; };
        expect(voiceUpdate.op).toBe(0);
        expect(voiceUpdate.d.event.token).toBe("tok1");

        // New node confirms voice connect; playback resumes at the position.
        sendVoiceConnect(socketB);
        await sleep(20);

        const plays = playBodies("b", requests);
        expect(plays.length).toBe(1);
        expect(plays[0].url).toBe(STREAM_URL);
        expect(plays[0].start_time).toBe(1_234);
    });

    test("waits for a fresh token when the cached one is stale", async () => {
        setVoiceWindows(1, 5_000);
        const { requests, shardUpdates, player, socketA, socketB, nodeB } = await setupMigration();
        player._onTrackStart({ guild_id: GUILD_ID, track: { url: STREAM_URL } });
        await sleep(5); // the cached voice state is now older than the shrunk max age

        const migration = player.moveNode(nodeB);
        sendMigrateReady(socketA);

        // Migration is parked waiting for fresh credentials; Discord was asked.
        let settled = false;
        void migration.then(() => {
            settled = true;
        });
        await sleep(10);
        expect(settled).toBe(false);
        expect(shardUpdates.length).toBe(2); // original join + refresh request

        // Fresh credentials land on the player.
        await player.handleVoiceStateUpdate({
            user_id: CLIENT_ID,
            channel_id: CHANNEL_ID,
            session_id: "discord-session-2"
        });
        await player.handleVoiceServerUpdate({ token: "tok2", guild_id: GUILD_ID, endpoint: "vp.test" });

        await migration;
        expect(settled).toBe(true);
        expect(player.node).toBe(nodeB);

        // The new node got the *fresh* token, not the stale one.
        const voiceUpdate = JSON.parse(socketB.sent[0]) as { op: number; d: { event: { token: string; }; }; };
        expect(voiceUpdate.d.event.token).toBe("tok2");

        sendVoiceConnect(socketB);
        await sleep(20);
        const plays = playBodies("b", requests);
        expect(plays.length).toBe(1);
        expect(plays[0].start_time).toBe(1_234);
    });

    test("falls back to the cached token after the migration timeout", async () => {
        setVoiceWindows(1, 50);
        const { requests, player, socketA, socketB, nodeB } = await setupMigration();
        player._onTrackStart({ guild_id: GUILD_ID, track: { url: STREAM_URL } });
        await sleep(5);

        const migration = player.moveNode(nodeB);
        sendMigrateReady(socketA);

        // No fresh token ever arrives; the timeout settles the migration.
        await migration;
        expect(player.node).toBe(nodeB);

        const voiceUpdate = JSON.parse(socketB.sent[0]) as { op: number; d: { event: { token: string; }; }; };
        expect(voiceUpdate.d.event.token).toBe("tok1"); // cached token as last resort

        sendVoiceConnect(socketB);
        await sleep(20);
        const plays = playBodies("b", requests);
        expect(plays.length).toBe(1);
        expect(plays[0].start_time).toBe(1_234);
    });
});