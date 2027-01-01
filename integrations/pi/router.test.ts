// Run with: npm test --prefix integrations/pi
import { test } from "node:test";
import assert from "node:assert/strict";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { setTimeout as sleep } from "node:timers/promises";

test("model list follows the router while a session is open", async (t) => {
  let rows: any[] = [{ id: "a", metadata: { context_window: 4096 } }];
  const server = createServer((_, res) => {
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({ data: rows }));
  });
  await new Promise<void>((done) => server.listen(0, "127.0.0.1", done));
  t.after(() => { server.close(); server.closeAllConnections(); });
  process.env.ROUTER_URL = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
  process.env.ROUTER_REFRESH_SECONDS = "0.02";
  const { default: plugin } = await import("./router.ts");

  const registered: any[][] = [];
  const handlers: Record<string, (...args: any[]) => any> = {};
  await plugin({
    on: (name: string, fn: any) => { handlers[name] = fn; },
    registerProvider: (_: string, config: any) => { registered.push(config.models); },
  } as any);
  assert.equal(registered.length, 1);

  handlers.session_start();
  await sleep(150);
  assert.equal(registered.length, 1, "an unchanged list is not published again");

  rows = [
    { id: "a", metadata: { context_window: 8192, llama_cpp: {} } },
    { id: "b", metadata: { engine: "basalt" } },
    { id: "c", display_name: "Custom C", metadata: { engine: "strata" } },
  ];
  await sleep(150);
  assert.equal(registered.length, 2);
  assert.deepEqual(
    registered[1].map((m) => [m.id, m.name, m.contextWindow]),
    [
      ["a", "a", 8192],
      ["b", "b", 128000],
      ["c", "Custom C", 128000],
    ],
  );

  handlers.session_shutdown();
  rows = [];
  await sleep(150);
  assert.equal(registered.length, 2, "a closed session stops polling");
});
