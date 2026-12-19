// Run with: node --test integrations/opencode/router/
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import plugin, { readEnv, toModel, providerInfo } from "./server.ts";

// Captured from routerd's /v1/models (unknown facts pruned): one route per
// dialect, with reasoning overrides on glm-chat and claude-sonnet-5-5.
const fixture = JSON.parse(readFileSync(new URL("./testdata/models.json", import.meta.url), "utf8"));
const env = { origin: "http://127.0.0.1:4000" };
const row = (id: string) => fixture.data.find((m: any) => m.id === id);

test("readEnv trims slashes and honours legacy aliases", () => {
  assert.deepEqual(readEnv({}), { origin: "http://127.0.0.1:4000", apiKey: undefined });
  assert.deepEqual(readEnv({ MODEL_ROUTER_URL: "http://h:1//", MODEL_ROUTER_API_KEY: "k" }), { origin: "http://h:1", apiKey: "k" });
  assert.equal(readEnv({ ROUTER_URL: "http://a", MODEL_ROUTER_URL: "http://b" }).origin, "http://a");
});

test("chat route uses the provider's package and reasoningEffort variants", () => {
  const m = toModel(row("glm-chat"), env);
  assert.equal(m.providerID, "router");
  assert.equal(m.package, "@opencode/ai/providers/openai-compatible");
  assert.equal(m.settings, undefined);
  assert.deepEqual(m.capabilities, { tools: true, input: ["text", "image"], output: ["text"] });
  assert.deepEqual(m.limit, { context: 128000, output: 16384 });
  assert.deepEqual(m.variants, [
    { id: "none", settings: { reasoningEffort: "none" } },
    { id: "low", settings: { reasoningEffort: "low" } },
    { id: "high", settings: { reasoningEffort: "high" } },
  ]);
});

test("responses route uses the responses package at /v1", () => {
  const m = toModel(row("gpt-resp"), env);
  assert.equal(m.package, "@opencode/ai/providers/openai-compatible/responses");
  assert.deepEqual(m.settings, { baseURL: "http://127.0.0.1:4000/v1" });
  assert.deepEqual(m.capabilities.input, ["text"]);
  assert.deepEqual(m.variants, []); // no published effort vocabulary
});

test("anthropic route gets adaptive effort variants plus an off switch", () => {
  const m = toModel(row("claude-sonnet-5-5"), env);
  assert.equal(m.package, "@opencode/ai/providers/anthropic-compatible");
  assert.deepEqual(m.settings, { baseURL: "http://127.0.0.1:4000/v1" });
  assert.deepEqual(m.variants.map((v: any) => v.id), ["none", "low", "medium", "high", "xhigh", "max"]);
  assert.deepEqual(m.variants[0], { id: "none", settings: { thinking: { type: "disabled" } } });
  assert.deepEqual(m.variants[3], { id: "high", settings: { thinking: { type: "adaptive", display: "summarized" }, effort: "high" } });
});

test("local engines: labels, top-level limits, default variant, tools off", () => {
  const base = { metadata: { router: {} } };
  assert.equal(toModel({ id: "q", metadata: { llama_cpp: {}, router: {} } }, env).name, "q (llama.cpp)");
  assert.equal(toModel({ id: "q", metadata: { engine: "basalt", router: {} } }, env).name, "q (Basalt)");
  assert.equal(toModel({ id: "q", display_name: "Q (Basalt)", metadata: { engine: "basalt", router: {} } }, env).name, "Q (Basalt)");
  assert.equal(
    toModel({ id: "q", metadata: { router: { sources: { "llama.props": { server_build: "polystrata 1" } } } } }, env).name,
    "q (Strata)",
  );
  const f = (value: unknown) => ({ value, kind: "reported" });
  const m = toModel({
    id: "x",
    metadata: {
      context_window: 32768,
      router: {
        limits: { max_output_tokens: f(4096), max_input_tokens: f(30000) },
        tools: { supported: f(false) },
        reasoning: { supported: f(true), effort: { values: f(["low", "high"]), default: f("high") } },
      },
    },
  }, env);
  assert.deepEqual(m.limit, { context: 32768, output: 4096, input: 30000 });
  assert.equal(m.capabilities.tools, false);
  assert.deepEqual(m.experimental, { defaultVariant: "high" });
  assert.equal(toModel({ id: "y", ...base }, env).package, "@opencode/ai/providers/openai-compatible");
});

// A minimal fake of the plugin Context: just the parts setup() touches.
function fakeContext() {
  const state: any = { transforms: [], hooks: [], reloads: 0, disposed: 0 };
  const reg = { dispose: async () => { state.disposed++; } };
  state.context = {
    provider: {
      transform: async (cb: any) => { state.transforms.push(cb); return reg; },
      reload: async () => { state.reloads++; },
    },
    session: {
      hook: async (name: string, cb: any, opts: any) => { state.hooks.push({ name, cb, opts }); return reg; },
    },
  };
  return state;
}

function editor(existing = false) {
  const calls: any[] = [];
  return {
    calls,
    get: (id: string) => (existing && id === "router" ? {} : undefined),
    add: (input: any) => calls.push(["add", input]),
    models: { set: (id: string, models: any[]) => calls.push(["set", id, models]) },
  };
}

test("setup registers discovered models, the header hook, and refreshes on change", async (t) => {
  let body = JSON.stringify(fixture);
  let auth: string | undefined;
  const server = createServer((req, res) => {
    auth = req.headers.authorization;
    res.setHeader("Content-Type", "application/json");
    res.end(body);
  });
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
  t.after(() => server.close());
  const { port } = server.address() as AddressInfo;

  process.env.ROUTER_URL = `http://127.0.0.1:${port}`;
  process.env.ROUTER_API_KEY = "secret";
  process.env.ROUTER_REFRESH_SECONDS = "0.05";
  t.after(() => {
    delete process.env.ROUTER_URL;
    delete process.env.ROUTER_API_KEY;
    delete process.env.ROUTER_REFRESH_SECONDS;
  });

  const s = fakeContext();
  const cleanup = await plugin.setup(s.context);
  assert.equal(auth, "Bearer secret");

  // Fresh provider: added with settings from the environment.
  const fresh = editor();
  s.transforms[0](fresh);
  assert.equal(fresh.calls[0][0], "add");
  assert.deepEqual(fresh.calls[0][1].info, providerInfo(readEnv()));
  assert.equal(fresh.calls[0][1].info.settings.apiKey, "secret");
  assert.deepEqual(fresh.calls[0][1].models.map((m: any) => m.id), ["glm-chat", "gpt-resp", "claude-sonnet-5-5"]);

  // Provider already in opencode.json: only its models are replaced.
  const kept = editor(true);
  s.transforms[0](kept);
  assert.equal(kept.calls[0][0], "set");
  assert.equal(kept.calls[0][2].length, 3);

  // Session affinity header, scoped to this provider.
  assert.equal(s.hooks[0].name, "model.request");
  assert.deepEqual(s.hooks[0].opts, { providerID: "router" });
  const req = { sessionID: "ses_1", headers: {} as Record<string, string> };
  s.hooks[0].cb(req);
  assert.deepEqual(req.headers, { "x-session-id": "ses_1" });

  // Unchanged list: no reload. Changed list: one reload with the new models.
  await new Promise((r) => setTimeout(r, 200));
  assert.equal(s.reloads, 0);
  body = JSON.stringify({ data: [fixture.data[0]] });
  await new Promise((r) => setTimeout(r, 200));
  assert.equal(s.reloads, 1);
  const after = editor();
  s.transforms[0](after);
  assert.deepEqual(after.calls[0][1].models.map((m: any) => m.id), ["glm-chat"]);

  await (cleanup as () => Promise<void>)();
  assert.equal(s.disposed, 2);
});

test("setup survives a router that is down", async () => {
  process.env.ROUTER_URL = "http://127.0.0.1:9";
  process.env.ROUTER_REFRESH_SECONDS = "0";
  try {
    const s = fakeContext();
    const cleanup = await plugin.setup(s.context);
    const e = editor();
    s.transforms[0](e);
    assert.deepEqual(e.calls[0][1].models, []);
    await (cleanup as () => Promise<void>)();
  } finally {
    delete process.env.ROUTER_URL;
    delete process.env.ROUTER_REFRESH_SECONDS;
  }
});
