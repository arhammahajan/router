// OpenCode (v2 plugin API) counterpart of integrations/pi/router.ts.
//
// Auto-discovers models from a local router and registers them as the
// "router" provider, replacing a hand-written `provider.router.models` block
// in opencode.json. Includes local llama.cpp, Strata, and Basalt engines.
//
// Install from npm:
//
//   opencode plugin add opencode-llm-router@latest
//
// or, to run this checkout, link it into OpenCode's plugin folder instead:
//
//   ln -s "$PWD/integrations/opencode" ~/.config/opencode/plugins/router
//
// then delete the `provider.router` block from opencode.json: OpenCode merges
// any models still listed there back in next to the discovered ones.
//
//   ROUTER_URL               router origin (default http://127.0.0.1:4000)
//   ROUTER_API_KEY           sent as the API key when the router requires one
//   ROUTER_REFRESH_SECONDS   how often to re-read the model list (default 60, 0 disables)
//   MODEL_ROUTER_*           accepted as legacy aliases
//
// Each model is reached with its upstream's native protocol so the router can
// pass requests through untouched (no translation loss).
import type { Plugin } from "@opencode/plugin";

export const PROVIDER = "router";

// OpenCode 2.x generic gateway packages, one per wire protocol. The legacy
// @ai-sdk/* names are only translated for opencode.json, not for plugins.
const PACKAGE = {
  chat: "@opencode/ai/providers/openai-compatible",
  responses: "@opencode/ai/providers/openai-compatible/responses",
  anthropic: "@opencode/ai/providers/anthropic-compatible",
} as const;

const ENCRYPTED_REASONING = ["reasoning.encrypted_content"];
const ADAPTIVE = { type: "adaptive", display: "summarized" };

export interface Env {
  origin: string;
  apiKey?: string;
}

export function readEnv(env: Record<string, string | undefined> = process.env): Env {
  const url = env.ROUTER_URL ?? env.MODEL_ROUTER_URL;
  const apiKey = env.ROUTER_API_KEY ?? env.MODEL_ROUTER_API_KEY;
  return {
    origin: (url || "http://127.0.0.1:4000").replace(/\/+$/, ""),
    apiKey: apiKey || undefined,
  };
}

const val = (x: any) => x?.value ?? undefined;

// Reasoning variants in the shape OpenCode itself builds for each SDK package,
// limited to the efforts the route publishes so OpenCode never sends a level
// the router would have to refuse.
function variants(pkg: string, efforts: string[], canDisable: boolean): any[] {
  const out: any[] = [];
  const add = (id: string, overlay: object) => out.push({ id, ...overlay });
  if (pkg === PACKAGE.anthropic) {
    if (canDisable && !efforts.includes("none")) {
      add("none", { settings: { thinking: { type: "disabled" } } });
    }
    for (const e of efforts) {
      add(e, e === "none"
        ? { settings: { thinking: { type: "disabled" } } }
        : { settings: { thinking: ADAPTIVE, effort: e } });
    }
  } else if (pkg === PACKAGE.responses) {
    for (const e of efforts) {
      add(e, { settings: { reasoningEffort: e, reasoningSummary: "auto", include: ENCRYPTED_REASONING } });
    }
  } else {
    for (const e of efforts) add(e, { settings: { reasoningEffort: e } });
  }
  return out;
}

const INPUTS = ["text", "image", "pdf", "audio", "video"];

// Maps one /v1/models row to OpenCode's Model.Info.
export function toModel(m: any, env: Env): any {
  const md = m.metadata ?? {};
  const caps = md.router ?? {};
  const native = caps.protocols?.native ?? {};
  const configuredDialect = Object.keys(native).find((key) => {
    const fact = native[key];
    return fact?.value === true && fact.kind === "configured" && fact.source === "routing.dialect";
  });
  const dialect: string = md.dialect ?? configuredDialect ?? "openai-chat";

  const isLlama = !!md.llama_cpp || !!caps.sources?.["llama.models"] || !!caps.sources?.["llama.props"];
  const serverBuild = String(caps.sources?.["llama.props"]?.server_build ?? "").trim().toLowerCase();
  const isBasalt = md.engine === "basalt" || !!caps.sources?.["basalt.compat"] || /^basalt(\s|$)/.test(serverBuild);
  const isStrata = md.engine === "strata" || !!caps.sources?.["strata.compat"] || /^(poly)?strata(\s|$)/.test(serverBuild);
  const baseName = m.display_name ?? md.display_name ?? (isLlama && !isStrata && !isBasalt ? `${m.id} (llama.cpp)` : m.id);
  const name = isBasalt && !/\(basalt\)$/i.test(baseName)
    ? `${baseName} (Basalt)`
    : isStrata && !/\(strata\)$/i.test(baseName)
      ? `${baseName} (Strata)`
      : baseName;

  const pkg = dialect === "anthropic"
    ? PACKAGE.anthropic
    : dialect === "openai-responses"
      ? PACKAGE.responses
      : PACKAGE.chat;

  const inputCaps = caps.modalities?.input ?? {};
  const input = INPUTS.filter((k) => k === "text" || val(inputCaps[k]) === true);

  // Local engines report limits at the top level; other upstreams only under
  // router.limits. null means unknown, so fall back to defaults.
  const limit: any = {
    context: md.context_window ?? val(caps.limits?.context_window) ?? 128000,
    output: md.max_tokens ?? val(caps.limits?.max_output_tokens) ?? 16384,
  };
  const maxInput = val(caps.limits?.max_input_tokens);
  if (typeof maxInput === "number" && maxInput > 0) limit.input = maxInput;

  const model: any = {
    id: m.id,
    modelID: m.id,
    providerID: PROVIDER,
    name,
    package: pkg,
    capabilities: {
      // Coding agents need tools; only an explicit false turns them off.
      tools: val(caps.tools?.supported) !== false,
      input,
      output: ["text"],
    },
    variants: [],
    time: { released: 0 },
    cost: [],
    status: "active",
    enabled: true,
    limit,
  };

  // The chat package inherits the provider's /v1 base URL; the others need
  // their own because they append different paths.
  if (pkg !== PACKAGE.chat) model.settings = { baseURL: `${env.origin}/v1` };

  // Offer reasoning controls only when the route publishes an effort
  // vocabulary; otherwise leave reasoning to the upstream's defaults.
  const reasons = val(caps.reasoning?.supported) === true || val(caps.reasoning?.effort?.supported) === true;
  const efforts = val(caps.reasoning?.effort?.values);
  if (reasons && Array.isArray(efforts) && efforts.length > 0) {
    model.variants = variants(pkg, efforts, val(caps.reasoning?.toggle?.supported) === true);
    const def = val(caps.reasoning?.effort?.default);
    if (typeof def === "string" && model.variants.some((v: any) => v.id === def)) {
      model.experimental = { defaultVariant: def };
    }
  }
  return model;
}

export function providerInfo(env: Env): any {
  return {
    id: PROVIDER,
    name: "Model Router",
    activation: "enabled",
    package: PACKAGE.chat,
    settings: { baseURL: `${env.origin}/v1`, apiKey: env.apiKey ?? "unused" },
  };
}

export async function discover(env: Env, signal?: AbortSignal): Promise<any[]> {
  const timeout = AbortSignal.timeout(5000);
  const res = await fetch(`${env.origin}/v1/models`, {
    signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
    headers: env.apiKey ? { Authorization: `Bearer ${env.apiKey}` } : {},
  });
  if (!res.ok) throw new Error(`router /v1/models returned ${res.status}`);
  const body = (await res.json()) as { data?: any[] };
  return (body.data ?? []).map((m) => toModel(m, env));
}

const plugin: Plugin = {
  id: "router",
  async setup(context) {
    const env = readEnv();
    let models: any[] = [];
    let fingerprint = "";

    const refresh = async (signal?: AbortSignal) => {
      let next: any[];
      try {
        next = await discover(env, signal);
      } catch {
        // Router not running yet; keep the last list and try again later.
        return false;
      }
      const print = JSON.stringify(next);
      if (print === fingerprint) return false;
      models = next;
      fingerprint = print;
      return true;
    };

    await refresh();

    const transform = await context.provider.transform((editor) => {
      // A `provider.router` block left in opencode.json keeps its settings;
      // only its model list is replaced.
      if (editor.get(PROVIDER)) editor.models.set(PROVIDER, models);
      else editor.add({ info: providerInfo(env), models });
    });

    // Reuse the durable session ID so the router can provide upstream affinity.
    const headers = await context.session.hook(
      "model.request",
      (input) => {
        input.headers["x-session-id"] = input.sessionID;
      },
      { providerID: PROVIDER },
    );

    const seconds = Number(process.env.ROUTER_REFRESH_SECONDS ?? process.env.MODEL_ROUTER_REFRESH_SECONDS ?? 60);
    const abort = new AbortController();
    let running = false;
    const timer = Number.isFinite(seconds) && seconds > 0
      ? setInterval(async () => {
        if (running) return;
        running = true;
        try {
          if (await refresh(abort.signal)) await context.provider.reload();
        } catch {
          // A failed reload is retried on the next tick.
        } finally {
          running = false;
        }
      }, seconds * 1000)
      : undefined;
    timer?.unref?.();

    return async () => {
      if (timer) clearInterval(timer);
      abort.abort();
      await headers.dispose();
      await transform.dispose();
    };
  },
};

export default plugin;
