/**
 * Daedalus OS Copilot LLM adapter (non-streaming translation and multi-turn
 * revision for OpenAI/Anthropic). Failures classify as timeout/http/network/
 * config (Error + kind/fields); callProvider retries transient errors once
 * (2s backoff) and throws 4xx/config immediately.
 */

import { buildSystemPrompt } from "./policy.ts";

export interface Config {
  provider: "openai" | "anthropic";
  apiKey: string;
  model: string;
  baseUrl: string;
}

export interface ChatMessage {
  role: "system" | "user" | "assistant";
  content: string;
}

function getEnv(key: string): string | undefined {
  if (typeof (globalThis as any).Deno?.env?.get === "function") {
    return (globalThis as any).Deno.env.get(key);
  }
  return process.env?.[key];
}

function resolveConfigFilePath(): string {
  const envPath = getEnv("DAEDALUS_CONFIG_PATH");
  if (envPath) {
    return envPath;
  }
  const home = getEnv("HOME") || "/root";
  return `${home}/.config/daedalus/copilot.json`;
}

function tryReadConfigFile(configPath: string): Record<string, unknown> | null {
  try {
    let content: string | null = null;
    if (typeof (globalThis as any).Deno?.readTextFileSync === "function") {
      content = (globalThis as any).Deno.readTextFileSync(configPath);
    } else {
      try {
        const fs = require("fs");
        if (fs.existsSync(configPath)) {
          content = fs.readFileSync(configPath, "utf-8");
        }
      } catch {
        // Ignore fallback read failures
      }
    }

    if (content && typeof content === "string" && content.trim().length > 0) {
      const parsed = JSON.parse(content);
      if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
        return parsed as Record<string, unknown>;
      }
    }
  } catch {
    // Silently ignore a missing or unreadable config file
  }
  return null;
}

/**
 * Precedence (high -> low): 1. explicit overrides object; 2. env vars
 * (DAEDALUS_LLM_API_KEY / PROVIDER / MODEL / BASE_URL); 3. config file
 * (~/.config/daedalus/copilot.json or DAEDALUS_CONFIG_PATH).
 * Defaults: provider "openai"; OpenAI gpt-4o-mini / api.openai.com/v1;
 * Anthropic claude-3-5-haiku-latest / api.anthropic.com. Empty apiKey throws.
 */
export function readConfig(overrides?: {
  provider?: string;
  apiKey?: string;
  model?: string;
  baseUrl?: string;
}): Config {
  const configPath = resolveConfigFilePath();
  const fileConfig = tryReadConfigFile(configPath) || {};

  const fileProvider =
    typeof fileConfig.provider === "string" ? fileConfig.provider : undefined;
  const fileApiKey =
    typeof fileConfig.api_key === "string"
      ? fileConfig.api_key
      : typeof fileConfig.apiKey === "string"
      ? fileConfig.apiKey
      : undefined;
  const fileModel =
    typeof fileConfig.model === "string" ? fileConfig.model : undefined;
  const fileBaseUrl =
    typeof fileConfig.base_url === "string"
      ? fileConfig.base_url
      : typeof fileConfig.baseUrl === "string"
      ? fileConfig.baseUrl
      : undefined;

  const envProvider = getEnv("DAEDALUS_LLM_PROVIDER");
  const envApiKey = getEnv("DAEDALUS_LLM_API_KEY");
  const envModel = getEnv("DAEDALUS_LLM_MODEL");
  const envBaseUrl = getEnv("DAEDALUS_LLM_BASE_URL");

  const rawProvider = (
    overrides?.provider ||
    envProvider ||
    fileProvider ||
    "openai"
  )
    .trim()
    .toLowerCase();

  const provider: "openai" | "anthropic" =
    rawProvider === "anthropic" ? "anthropic" : "openai";

  const apiKey = (
    overrides?.apiKey ??
    envApiKey ??
    fileApiKey ??
    ""
  ).trim();

  if (!apiKey) {
    throw new Error(
      "missing LLM API key. Set DAEDALUS_LLM_API_KEY or configure ~/.config/daedalus/copilot.json",
    );
  }

  const defaultModel =
    provider === "anthropic" ? "claude-3-5-haiku-latest" : "gpt-4o-mini";
  const defaultBaseUrl =
    provider === "anthropic"
      ? "https://api.anthropic.com"
      : "https://api.openai.com/v1";

  const model = (
    overrides?.model ||
    envModel ||
    fileModel ||
    defaultModel
  ).trim();

  const baseUrl = (
    overrides?.baseUrl ||
    envBaseUrl ||
    fileBaseUrl ||
    defaultBaseUrl
  ).trim();

  return {
    provider,
    apiKey,
    model,
    baseUrl,
  };
}

/** Error classes: 4 kinds covering every failure mode. */
export type ErrorKind = "timeout" | "http" | "network" | "config";

/** Normalized error shape; attached as plain properties on Error when thrown (no subclass). */
export interface NormalizedLLMError {
  kind: ErrorKind;
  fields: {
    /** Always present: actual request endpoint URL */
    endpoint: string;
    /** On timeout: effective timeout in ms for this request */
    timeoutMs?: number;
    /** On http: HTTP response status code */
    status?: number;
    /** On http: response body (truncated to 200 chars) */
    body?: string;
    /** On network/config: raw error message */
    err?: string;
  };
}

const DEFAULT_TIMEOUT_MS = 30_000;
/** Fixed backoff in ms for the single retry (1 retry + 2s, no exponential backoff) */
const RETRY_DELAY_MS = 2_000;

/**
 * Test hook for retry backoff: internal retry reads `.ms` as the actual wait;
 * tests set 0 to avoid a real 2s sleep. Must be a mutable object property --
 * ESM import bindings cannot be reassigned by importers.
 */
export const _retryDelayMsForTest: { ms: number } = { ms: RETRY_DELAY_MS };

/**
 * Parse the LLM request timeout in ms: env DAEDALUS_LLM_TIMEOUT_MS unset,
 * non-decimal-integer, or non-positive falls back to default 30000; valid
 * values clamp to [1000, 300000] (0 would abort immediately, huge values would
 * hang forever). The shape gate matches exec.ts resolveWatchdogTimeoutMs:
 * parseInt's silent prefix parsing ("1e5" -> 1, "30s" -> 30) would read an
 * operator override as something else, so reject it back to the default.
 */
export function parseTimeoutMs(): number {
  const raw = getEnv("DAEDALUS_LLM_TIMEOUT_MS");
  if (!raw) return DEFAULT_TIMEOUT_MS;
  if (!/^\d+$/.test(raw)) return DEFAULT_TIMEOUT_MS;
  const n = Number(raw);
  if (!Number.isFinite(n) || n <= 0) return DEFAULT_TIMEOUT_MS;
  return Math.min(300_000, Math.max(1_000, n));
}

/**
 * Normalize any fetch-layer error to NormalizedLLMError: errors that already
 * carry kind (structured errors thrown by attempt()) pass through; TimeoutError
 * (including AbortSignal.timeout's DOMException) -> timeout; TypeError (fetch
 * network layer) and everything else -> network (conservative fallback).
 */
export function classifyFetchError(
  err: unknown,
  endpoint: string,
  timeoutMs: number,
): NormalizedLLMError {
  if (err && typeof err === "object" && "kind" in (err as Record<string, unknown>)) {
    return err as NormalizedLLMError;
  }
  if (
    (err instanceof Error ||
      (typeof DOMException !== "undefined" && err instanceof DOMException)) &&
    err.name === "TimeoutError"
  ) {
    return { kind: "timeout", fields: { endpoint, timeoutMs } };
  }
  if (err instanceof TypeError) {
    return {
      kind: "network",
      fields: { endpoint, timeoutMs, err: err.message },
    };
  }
  return {
    kind: "network",
    fields: { endpoint, timeoutMs, err: String(err) },
  };
}

/**
 * Whether a retry is worthwhile: timeout/network/5xx are transient and likely to
 * succeed on retry; 4xx (including 408/429) and config are semantic errors
 * (request shape/permissions/rate limit) where retrying is pointless.
 */
export function isRetryable(n: NormalizedLLMError): boolean {
  if (n.kind === "timeout" || n.kind === "network") return true;
  if (n.kind === "http" && (n.fields.status ?? 0) >= 500) return true;
  return false;
}

/** Return a throwable Error (Error + kind/fields): a self-thrown structured Error (http/config) passes through, otherwise keep the original message and attach fields. */
function toThrowError(err: unknown, norm: NormalizedLLMError): Error {
  if (err instanceof Error && "kind" in err) {
    return err;
  }
  const raw = err as { message?: unknown } | null;
  const message =
    raw !== null && typeof raw === "object" && typeof raw.message === "string" &&
      raw.message.length > 0
      ? raw.message
      : String(err);
  return Object.assign(new Error(message), norm);
}

/**
 * Issue a completion request to the configured LLM provider with transparent
 * internal retry: attempt() creates a fresh AbortSignal each time (timeout
 * signals are single-use; reusing an old one would abort the second fetch
 * immediately). Classify the first failure: non-retryable throws the structured
 * error; retryable waits the fixed backoff and runs a second attempt, throwing
 * the second (fresher, more accurate) normalized error if it still fails, or
 * returning normally on success.
 */
async function callProvider(
  messages: ChatMessage[],
  configOverrides?: Partial<Config>,
): Promise<string> {
  const config = readConfig(configOverrides);
  const timeoutMs = parseTimeoutMs();

  const baseUrlTrimmed = config.baseUrl.replace(/\/+$/, "");
  const endpoint = config.provider === "openai"
    ? `${baseUrlTrimmed}/chat/completions`
    : `${baseUrlTrimmed}/v1/messages`;

  let headers: Record<string, string>;
  let body: string;
  if (config.provider === "openai") {
    let openaiMessages = messages;
    if (openaiMessages.length === 0 || openaiMessages[0].role !== "system") {
      openaiMessages = [
        { role: "system", content: buildSystemPrompt() },
        ...openaiMessages,
      ];
    }

    headers = {
      "Content-Type": "application/json",
      Authorization: `Bearer ${config.apiKey}`,
    };
    body = JSON.stringify({
      model: config.model,
      messages: openaiMessages,
      response_format: { type: "json_object" },
    });
  } else {
    const systemMsg = messages.find((m) => m.role === "system");
    const systemPrompt = systemMsg ? systemMsg.content : buildSystemPrompt();
    const userAssistantMessages = messages
      .filter((m) => m.role !== "system")
      .map((m) => ({
        role: m.role as "user" | "assistant",
        content: m.content,
      }));

    headers = {
      "Content-Type": "application/json",
      "x-api-key": config.apiKey,
      "anthropic-version": "2023-06-01",
    };
    body = JSON.stringify({
      model: config.model,
      max_tokens: 1024,
      system: systemPrompt,
      messages: userAssistantMessages,
    });
  }

  const attempt = async (): Promise<string> => {
    const signal = AbortSignal.timeout(timeoutMs);
    const response = await fetch(endpoint, {
      method: "POST",
      headers,
      body,
      signal,
    });

    if (!response.ok) {
      const errText = await response.text();
      // Keep the existing "XX API error (status): body" message format (pinned
      // by llm.test.ts); structured info rides on kind/fields for main.ts to
      // drive i18n and auditing.
      throw Object.assign(
        new Error(
          `${config.provider === "openai" ? "OpenAI" : "Anthropic"} API error (${response.status}): ${errText}`,
        ),
        {
          kind: "http" as const,
          fields: {
            endpoint,
            status: response.status,
            body: errText.slice(0, 200),
            timeoutMs,
          },
        },
      );
    }

    // Response ok but JSON parse failed -> config (provider body is not valid JSON; retrying is pointless)
    let data: any;
    try {
      data = await response.json();
    } catch (err) {
      const reason = err instanceof Error ? err.message : String(err);
      throw Object.assign(
        new Error(`${config.provider} response is not valid JSON: ${reason}`),
        { kind: "config" as const, fields: { endpoint, err: reason } },
      );
    }

    const content = config.provider === "openai"
      ? data?.choices?.[0]?.message?.content
      : data?.content?.[0]?.text;
    if (typeof content !== "string") {
      // Response ok but content extraction failed -> config (response schema violates provider contract)
      const reason = config.provider === "openai"
        ? "OpenAI response missing message content"
        : "Anthropic response missing text content";
      throw Object.assign(
        new Error(reason),
        { kind: "config" as const, fields: { endpoint, err: reason } },
      );
    }

    return content;
  };

  let firstError: unknown;
  try {
    return await attempt();
  } catch (err) {
    firstError = err;
  }

  const norm = classifyFetchError(firstError, endpoint, timeoutMs);
  if (!isRetryable(norm)) {
    throw toThrowError(firstError, norm);
  }

  await new Promise((resolve) => setTimeout(resolve, _retryDelayMsForTest.ms));
  try {
    return await attempt();
  } catch (err) {
    // Final failure: use the second error (fresher, more accurate)
    throw toThrowError(err, classifyFetchError(err, endpoint, timeoutMs));
  }
}

/**
 * Translate a natural-language query into the raw LLM response (single-turn,
 * non-streaming). A non-empty systemContext (state memory KNOWN STATE block) is
 * appended to the base prompt after a blank line; when empty/absent the prompt
 * stays byte-for-byte unchanged (backward compatible, zero regression for
 * existing callers and tests).
 */
export async function translate(
  query: string,
  configOverrides?: Partial<Config>,
  systemContext?: string,
): Promise<string> {
  const baseSystemPrompt = buildSystemPrompt();
  const systemPrompt = systemContext
    ? `${baseSystemPrompt}\n\n${systemContext}`
    : baseSystemPrompt;
  const messages: ChatMessage[] = [
    { role: "system", content: systemPrompt },
    { role: "user", content: query },
  ];
  return await callProvider(messages, configOverrides);
}

/**
 * Revise the proposed command with user feedback: keep the system prompt
 * unchanged and append the user feedback.
 */
export async function revise(
  history: Array<{ role: "system" | "user" | "assistant"; content: string }>,
  feedback: string,
  configOverrides?: Partial<Config>,
): Promise<string> {
  const updatedHistory: ChatMessage[] = [
    ...history,
    { role: "user", content: feedback },
  ];
  return await callProvider(updatedHistory, configOverrides);
}
