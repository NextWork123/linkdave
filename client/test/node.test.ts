import { beforeEach, describe, expect, test } from "bun:test";

import { installMockWebSocket, MockWebSocket, sleep } from "./helpers.js";
import { Node, NodeState } from "../src/node.js";

describe("Node reconnect", () => {
    beforeEach(() => {
        MockWebSocket.instances.length = 0;
        installMockWebSocket();
    });

    test("abnormal close reconnects", async () => {
        const node = new Node({ name: "test", url: "ws://localhost:8080", reconnectDelay: 5, maxReconnectAttempts: 5 });
        const connecting = node.connect();
        MockWebSocket.instances[0].simulateOpen();
        await connecting;
        expect(node.state).toBe(NodeState.Connected);

        MockWebSocket.instances[0].simulateClose(1_006, "boom");
        await sleep(30);

        expect(MockWebSocket.instances.length).toBe(2);
        expect(node.state).not.toBe(NodeState.Connected);
    });

    test("normal close does not reconnect", async () => {
        const node = new Node({ name: "test", url: "ws://localhost:8080", reconnectDelay: 5 });
        const connecting = node.connect();
        MockWebSocket.instances[0].simulateOpen();
        await connecting;

        MockWebSocket.instances[0].simulateClose(1_000, "bye");
        await sleep(30);

        expect(MockWebSocket.instances.length).toBe(1);
        expect(node.state).toBe(NodeState.Disconnected);
    });

    test("a replaced socket does not schedule a reconnect", async () => {
        const node = new Node({ name: "test", url: "ws://localhost:8080", reconnectDelay: 5 });
        const first = node.connect();
        MockWebSocket.instances[0].simulateOpen();
        await first;

        const second = node.connect();
        MockWebSocket.instances[1].simulateOpen();
        await second;

        // The old socket's close event lands after the replacement is live.
        await sleep(30);
        expect(MockWebSocket.instances.length).toBe(2);
        expect(node.state).toBe(NodeState.Connected);
    });

    test("stops reconnecting after max attempts", async () => {
        const node = new Node({ name: "test", url: "ws://localhost:8080", reconnectDelay: 5, maxReconnectAttempts: 2 });
        void node.connect();

        // Never opens: each abnormal close schedules the next attempt.
        MockWebSocket.instances[0].simulateClose(1_006);
        await sleep(20);
        expect(MockWebSocket.instances.length).toBe(2);

        MockWebSocket.instances[1].simulateClose(1_006);
        await sleep(30);
        expect(MockWebSocket.instances.length).toBe(3);

        MockWebSocket.instances[2].simulateClose(1_006);
        await sleep(30);
        expect(MockWebSocket.instances.length).toBe(3);
    });

    test("disconnect stops pending reconnects", async () => {
        const node = new Node({ name: "test", url: "ws://localhost:8080", reconnectDelay: 10, maxReconnectAttempts: 5 });
        const connecting = node.connect();
        MockWebSocket.instances[0].simulateOpen();
        await connecting;

        MockWebSocket.instances[0].simulateClose(1_006);
        node.disconnect();
        await sleep(40);

        expect(MockWebSocket.instances.length).toBe(1);
        expect(node.state).toBe(NodeState.Disconnected);
    });
});