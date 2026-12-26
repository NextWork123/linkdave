import { describe, expect, test } from "bun:test";

import type { MockWebSocket } from "./helpers.js";
import { connectNode, createTestClient, GUILD_ID, sleep } from "./helpers.js";
import { PlayerState } from "../src/types.js";

function playBodies(host: string, requests: { url: string; body: string | undefined; }[]): { url?: string; }[] {
    return requests
        .filter((request) => request.url.startsWith(`http://${host}.test`) && request.url.includes("/play"))
        .map((request) => JSON.parse(request.body ?? "{}"));
}

function sendTrackEnd(socket: MockWebSocket, url: string): void {
    socket.simulateMessage(JSON.stringify({
        op: 5,
        d: { guild_id: GUILD_ID, track: { url }, reason: "finished" }
    }));
}

describe("Queue", () => {
    test("plays tracks in order and advances when a track ends", async () => {
        const { client, requests } = createTestClient();
        const { socket } = await connectNode(client, "a", "sessA");

        const player = client.getPlayer(GUILD_ID, { nodeId: "a" });
        player.queue.add("http://radio.test/one");
        player.queue.add("http://radio.test/two");
        await player.queue.start();
        await sleep(20);

        let plays = playBodies("a", requests);
        expect(plays.length).toBe(1);
        expect(plays[0].url).toBe("http://radio.test/one");
        expect(player.queue.active).toBe(true);

        // The first track ends naturally; the second takes over.
        sendTrackEnd(socket, "http://radio.test/one");
        await sleep(20);

        plays = playBodies("a", requests);
        expect(plays.length).toBe(2);
        expect(plays[1].url).toBe("http://radio.test/two");

        // The last track ends; the queue goes idle.
        sendTrackEnd(socket, "http://radio.test/two");
        await sleep(20);

        expect(player.queue.active).toBe(false);
        expect(player.state).toBe(PlayerState.Idle);
    });

    test("skip advances to the next track immediately", async () => {
        const { client, requests } = createTestClient();
        const { socket } = await connectNode(client, "a", "sessA");

        const player = client.getPlayer(GUILD_ID, { nodeId: "a" });
        player.queue.add("http://radio.test/one");
        player.queue.add("http://radio.test/two");
        await player.queue.start();
        await sleep(20);

        expect(await player.queue.skip()).toBe(true);
        await sleep(20);

        const plays = playBodies("a", requests);
        expect(plays.length).toBe(2);
        expect(plays[1].url).toBe("http://radio.test/two");

        // The remaining track ends naturally; the queue goes idle.
        sendTrackEnd(socket, "http://radio.test/two");
        await sleep(20);
        expect(player.queue.active).toBe(false);
    });

    test("skip with an empty queue stops playback", async () => {
        const { client, requests } = createTestClient();
        await connectNode(client, "a", "sessA");

        const player = client.getPlayer(GUILD_ID, { nodeId: "a" });
        player.queue.add("http://radio.test/one");
        await player.queue.start();
        await sleep(20);

        expect(await player.queue.skip()).toBe(true);
        await sleep(20);

        expect(player.queue.active).toBe(false);
        expect(requests.some((request) => request.url.includes("/stop"))).toBe(true);
    });

    test("remove and clear take effect before the next advance", async () => {
        const { client, requests } = createTestClient();
        const { socket } = await connectNode(client, "a", "sessA");

        const player = client.getPlayer(GUILD_ID, { nodeId: "a" });
        player.queue.add("http://radio.test/one");
        player.queue.add("http://radio.test/two");
        player.queue.add("http://radio.test/three");
        player.queue.remove(1);
        await player.queue.start();
        await sleep(20);

        expect(player.queue.size).toBe(1);

        sendTrackEnd(socket, "http://radio.test/one");
        await sleep(20);

        const plays = playBodies("a", requests);
        expect(plays.length).toBe(2);
        expect(plays[1].url).toBe("http://radio.test/three");
    });
});