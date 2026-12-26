import type { GatewayVoiceStateUpdate } from "discord-api-types/v10";

import { LinkDaveClient } from "../src/client.js";
import type { Node } from "../src/node.js";
import type { Player } from "../src/player.js";

export const CLIENT_ID = "123456789012345678";
// Base64 of CLIENT_ID; LinkDaveClient decodes the token to derive the client ID.
export const FAKE_TOKEN = "MTIzNDU2Nzg5MDEyMzQ1Njc4";
export const GUILD_ID = "234567890123456789";
export const CHANNEL_ID = "345678901234567890";

type MockEvent = Event | MessageEvent | CloseEvent | ErrorEvent;

type MockListener = (event: never) => void;

export class MockWebSocket {
    static readonly OPEN = 1;
    static readonly instances: MockWebSocket[] = [];

    readonly url: string;
    readyState = 0;
    readonly sent: string[] = [];

    #listeners = new Map<string, MockListener[]>();

    constructor(url: string) {
        this.url = url;
        MockWebSocket.instances.push(this);
    }

    addEventListener(type: string, listener: MockListener, _options?: { once?: boolean; }): void {
        const listeners = this.#listeners.getOrInsert(type, []);
        listeners.push(listener);
    }

    send(data: string): void {
        this.sent.push(data);
    }

    close(code = 1_000, reason = ""): void {
        this.readyState = 3;
        // Real sockets deliver close asynchronously; match that ordering.
        const listeners = this.#listeners.get("close") ?? [];
        this.#listeners.set("close", []);
        queueMicrotask(() => {
            this.#emit(listeners, new CloseEvent("close", { code, reason }));
        });
    }

    simulateOpen(): void {
        this.readyState = MockWebSocket.OPEN;
        this.#emit(this.#take("open"), new Event("open"));
    }

    simulateMessage(data: string): void {
        this.#emit(this.#listeners.get("message") ?? [], new MessageEvent("message", { data }));
    }

    simulateClose(code = 1_006, reason = ""): void {
        this.readyState = 3;
        this.#emit(this.#take("close"), new CloseEvent("close", { code, reason }));
    }

    simulateError(message = "mock error"): void {
        this.#emit(this.#take("error"), new ErrorEvent("error", { message }));
    }

    #take(type: string): MockListener[] {
        const listeners = this.#listeners.get(type) ?? [];
        this.#listeners.set(type, []);
        return listeners;
    }

    #emit(listeners: MockListener[], event: MockEvent): void {
        for (const listener of listeners) {
            (listener as (value: MockEvent) => void)(event);
        }
    }
}

export function installMockWebSocket(): void {
    Object.defineProperty(globalThis, "WebSocket", {
        value: MockWebSocket,
        configurable: true,
        writable: true
    });
}

export interface RecordedRequest {
    url: string;
    method: string;
    body: string | undefined;
}

export function installMockFetch(): RecordedRequest[] {
    const requests: RecordedRequest[] = [];

    Object.defineProperty(globalThis, "fetch", {
        value: (url: string | URL, init?: RequestInit) => {
            requests.push({
                url: String(url),
                method: init?.method ?? "GET",
                body: typeof init?.body === "string" ? init.body : undefined
            });
            return Promise.resolve(new Response(null, { status: 204 }));
        },
        configurable: true,
        writable: true
    });

    return requests;
}

export function lastSocket(): MockWebSocket {
    const socket = MockWebSocket.instances.at(-1);
    if (!socket) {
        throw new Error("no mock socket was created");
    }
    return socket;
}

export const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

export interface TestClient {
    client: LinkDaveClient;
    requests: RecordedRequest[];
    shardUpdates: GatewayVoiceStateUpdate[];
}

export function createTestClient(): TestClient {
    MockWebSocket.instances.length = 0;
    installMockWebSocket();
    const requests = installMockFetch();

    const shardUpdates: GatewayVoiceStateUpdate[] = [];
    const client = new LinkDaveClient({
        token: FAKE_TOKEN,
        sendToShard: (_guildId, payload) => {
            shardUpdates.push(payload);
        }
    });

    return { client, requests, shardUpdates };
}

export async function connectNode(client: LinkDaveClient, name: string, sessionId: string): Promise<{ node: Node; socket: MockWebSocket; }> {
    const node = client.nodes.add({ name, url: `ws://${name}.test` });
    const connecting = node.connect();
    const socket = lastSocket();
    socket.simulateOpen();
    await connecting;
    socket.simulateMessage(JSON.stringify({ op: 0, d: { session_id: sessionId, resumed: false } }));
    return { node, socket };
}

// connectPlayerVoice wires a player's voice connection end to end: Discord
// voice events in, node voice-update out, server confirmation back in.
export async function connectPlayerVoice(player: Player, nodeSocket: MockWebSocket, token = "tok1"): Promise<void> {
    const connecting = player.connect(CHANNEL_ID);

    await player.handleVoiceStateUpdate({
        user_id: CLIENT_ID,
        channel_id: CHANNEL_ID,
        session_id: "discord-session"
    });
    await player.handleVoiceServerUpdate({
        token,
        guild_id: player.guildId,
        endpoint: "vp.test"
    });

    nodeSocket.simulateMessage(JSON.stringify({ op: 1, d: { guild_id: player.guildId, channel_id: CHANNEL_ID } }));
    await connecting;
}