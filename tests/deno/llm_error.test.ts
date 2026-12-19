/**
 * LLM call robustness tests.
 *
 * Covers:
 * - parseTimeoutMs: DAEDALUS_LLM_TIMEOUT_MS parsing, invalid values fall back
 *   to 30000, clamped to [1000, 300000];
 * - classifyFetchError: 4 error classes (timeout / http / network / config);
 * - isRetryable: timeout/network/5xx are retryable; 4xx (incl. 408/429) and
 *   config are not;
 * - callProvider transparent retry flow: mock globalThis.fetch to control call
 *   count and responses, asserting only 1 retry, final errors carry kind/fields,
 *   and retry success leaves no error trace.
 *
 * Fully mocked: no real network (fetch stubbed), no i18n JSON, no real 2s sleep
 * (the _retryDelayMsForTest hook zeroes the delay).
 */
import { expect } from "jsr:@std/expect@1";
import { join } from "jsr:@std/path@1";
import {
  _retryDelayMsForTest,
  classifyFetchError,
  isRetryable,
  parseTimeoutMs,
  translate,
  type NormalizedLLMError,
} from "../../plugin/copilot/llm.ts";

const originalFetch = globalThis.fetch;
// Integration tests use openai baseUrl=http://127.0.0.1:1/v1 -> endpoint composition (trim trailing slash + /chat/completions).
const TEST_ENDPOINT = "http://127.0.0.1:1/v1/chat/completions";
let tempDir = "";

/**
 * Set up an isolated environment for fetch integration cases:
 * - DAEDALUS_CONFIG_PATH points at a nonexistent temp path (hermetic, hides
 *   host personal config);
 * - API key / BASE_URL injected via env (endpoint is irrelevant, fetch is stubbed);
 * - timeout 1000ms; retry backoff zeroed through the test hook, no real 2s sleep.
 */
function setupLlmEnv(): void {
  tempDir = Deno.makeTempDirSync({ prefix: "daedalus-llm-error-test-" });
  Deno.env.set("DAEDALUS_CONFIG_PATH", join(tempDir, "absent", "copilot.json"));
  Deno.env.set("DAEDALUS_LLM_API_KEY", "test-key");
  Deno.env.set("DAEDALUS_LLM_BASE_URL", "http://127.0.0.1:1/v1");
  Deno.env.delete("DAEDALUS_LLM_PROVIDER");
  Deno.env.delete("DAEDALUS_LLM_MODEL");
  Deno.env.set("DAEDALUS_LLM_TIMEOUT_MS", "1000");
  _retryDelayMsForTest.ms = 0;
}

function teardownLlmEnv(): void {
  globalThis.fetch = originalFetch;
  _retryDelayMsForTest.ms = 2_000;
  Deno.env.delete("DAEDALUS_CONFIG_PATH");
  Deno.env.delete("DAEDALUS_LLM_API_KEY");
  Deno.env.delete("DAEDALUS_LLM_BASE_URL");
  Deno.env.delete("DAEDALUS_LLM_TIMEOUT_MS");
  try {
    Deno.removeSync(tempDir, { recursive: true });
  } catch {
    // Ignore cleanup errors
  }
}

/** Build a valid OpenAI 200 response (string content is extracted as success). */
function openaiOk(content: string): Response {
  return new Response(
    JSON.stringify({ choices: [{ message: { content } }] }),
    { status: 200, headers: { "Content-Type": "application/json" } },
  );
}

// ---------------------------------------------------------------------------
// parseTimeoutMs: env parsing and clamp boundaries
// ---------------------------------------------------------------------------

Deno.test("parseTimeoutMs - 未设置环境变量时回退默认 30000", () => {
  Deno.env.delete("DAEDALUS_LLM_TIMEOUT_MS");
  expect(parseTimeoutMs()).toBe(30_000);
});

Deno.test("parseTimeoutMs - 非正数与形状非法的字符串一律回退默认 30000", () => {
  // The second half is a regression guard against parseInt's silent prefix
  // parsing: "1e5" reads as 1 and "30s" as 30, which clamps to 1s per request
  // and aborts every call. The shape gate must reject them all back to default.
  for (const raw of ["0", "-100", "abc", "", "  ", "1e5", "30s", "0x10", "+5000", "5_000"]) {
    Deno.env.set("DAEDALUS_LLM_TIMEOUT_MS", raw);
    expect(parseTimeoutMs()).toBe(30_000);
  }
  Deno.env.delete("DAEDALUS_LLM_TIMEOUT_MS");
});

Deno.test("parseTimeoutMs - 合法值原样透传", () => {
  Deno.env.set("DAEDALUS_LLM_TIMEOUT_MS", "5000");
  expect(parseTimeoutMs()).toBe(5_000);
  Deno.env.set("DAEDALUS_LLM_TIMEOUT_MS", "60000");
  expect(parseTimeoutMs()).toBe(60_000);
  Deno.env.delete("DAEDALUS_LLM_TIMEOUT_MS");
});

Deno.test("parseTimeoutMs - 超大值 clamp 到上界 300000", () => {
  Deno.env.set("DAEDALUS_LLM_TIMEOUT_MS", "999999999");
  expect(parseTimeoutMs()).toBe(300_000);
  Deno.env.delete("DAEDALUS_LLM_TIMEOUT_MS");
});

Deno.test("parseTimeoutMs - 过小值 clamp 到下界 1000", () => {
  Deno.env.set("DAEDALUS_LLM_TIMEOUT_MS", "100");
  expect(parseTimeoutMs()).toBe(1_000);
  Deno.env.delete("DAEDALUS_LLM_TIMEOUT_MS");
});

// ---------------------------------------------------------------------------
// classifyFetchError: 4 error classes
// ---------------------------------------------------------------------------

Deno.test("classifyFetchError - TimeoutError(DOMException 与普通 Error)归类 timeout", () => {
  const dom = new DOMException("aborted", "TimeoutError");
  const n1 = classifyFetchError(dom, TEST_ENDPOINT, 1000);
  expect(n1.kind).toBe("timeout");
  expect(n1.fields.endpoint).toBe(TEST_ENDPOINT);
  expect(n1.fields.timeoutMs).toBe(1000);

  const plain = new Error("The operation was aborted due to timeout");
  plain.name = "TimeoutError";
  const n2 = classifyFetchError(plain, TEST_ENDPOINT, 1000);
  expect(n2.kind).toBe("timeout");
});

Deno.test("classifyFetchError - TypeError(fetch 网络层)归类 network 且带原始 message", () => {
  const n = classifyFetchError(
    new TypeError("Connect Failed"),
    TEST_ENDPOINT,
    1000,
  );
  expect(n.kind).toBe("network");
  expect(n.fields.endpoint).toBe(TEST_ENDPOINT);
  expect(n.fields.err).toBe("Connect Failed");
});

Deno.test("classifyFetchError - 自带 kind 的自抛错误原样返回(引用相等)", () => {
  const own: NormalizedLLMError & Error = Object.assign(
    new Error("OpenAI API error (503): busy"),
    {
      kind: "http" as const,
      fields: { endpoint: TEST_ENDPOINT, status: 503, body: "busy", timeoutMs: 1000 },
    },
  );
  // Already-normalized errors must not be reclassified or wrapped; pass through as-is
  expect(classifyFetchError(own, TEST_ENDPOINT, 1000)).toBe(own);
});

Deno.test("classifyFetchError - 其余错误兜底归 network(保守分类)", () => {
  const n = classifyFetchError(new Error("something weird"), TEST_ENDPOINT, 1000);
  expect(n.kind).toBe("network");
  expect(n.fields.err).toContain("something weird");
});

// ---------------------------------------------------------------------------
// isRetryable: retry decision
// ---------------------------------------------------------------------------

Deno.test("isRetryable - timeout/network/5xx 为瞬态错,可重试", () => {
  expect(isRetryable({ kind: "timeout", fields: { endpoint: TEST_ENDPOINT } })).toBe(true);
  expect(isRetryable({ kind: "network", fields: { endpoint: TEST_ENDPOINT } })).toBe(true);
  expect(isRetryable({ kind: "http", fields: { endpoint: TEST_ENDPOINT, status: 500 } })).toBe(true);
  expect(isRetryable({ kind: "http", fields: { endpoint: TEST_ENDPOINT, status: 503 } })).toBe(true);
});

Deno.test("isRetryable - 4xx(含 408/429)与 config 为语义错,不可重试", () => {
  expect(isRetryable({ kind: "http", fields: { endpoint: TEST_ENDPOINT, status: 401 } })).toBe(false);
  expect(isRetryable({ kind: "http", fields: { endpoint: TEST_ENDPOINT, status: 408 } })).toBe(false);
  expect(isRetryable({ kind: "http", fields: { endpoint: TEST_ENDPOINT, status: 429 } })).toBe(false);
  expect(isRetryable({ kind: "config", fields: { endpoint: TEST_ENDPOINT } })).toBe(false);
});

// ---------------------------------------------------------------------------
// callProvider retry flow (integration: mock globalThis.fetch)
// Note: AbortSignal.timeout timers may outlive the signal timeout; these cases
// disable op/resource sanitizers to tolerate a leftover timer (this group only).
// ---------------------------------------------------------------------------

Deno.test("重试流 - 第一次 TimeoutError 第二次成功,translate 正常返回且 fetch 恰 2 次", { sanitizeOps: false, sanitizeResources: false }, async () => {
  setupLlmEnv();
  try {
    let calls = 0;
    globalThis.fetch = async (): Promise<Response> => {
      calls++;
      if (calls === 1) {
        throw new DOMException("The operation was aborted due to timeout", "TimeoutError");
      }
      return openaiOk('{"command":"uptime","args":[],"explanation":"Check uptime"}');
    };

    // Retry success = happy path: no error trace, content returned directly
    const result = await translate("show uptime");
    expect(result).toBe('{"command":"uptime","args":[],"explanation":"Check uptime"}');
    expect(calls).toBe(2);
  } finally {
    teardownLlmEnv();
  }
});

Deno.test("重试流 - 第一次 TypeError(network) 第二次成功,fetch 恰 2 次", { sanitizeOps: false, sanitizeResources: false }, async () => {
  setupLlmEnv();
  try {
    let calls = 0;
    globalThis.fetch = async (): Promise<Response> => {
      calls++;
      if (calls === 1) {
        throw new TypeError("error trying to connect: dns error");
      }
      return openaiOk('{"command":"df","args":["-h"],"explanation":"disk"}');
    };

    const result = await translate("show disk usage");
    expect(result).toBe('{"command":"df","args":["-h"],"explanation":"disk"}');
    expect(calls).toBe(2);
  } finally {
    teardownLlmEnv();
  }
});

Deno.test("重试流 - HTTP 401 不重试:抛 kind=http/status=401,fetch 恰 1 次", { sanitizeOps: false, sanitizeResources: false }, async () => {
  setupLlmEnv();
  try {
    let calls = 0;
    globalThis.fetch = async (): Promise<Response> => {
      calls++;
      return new Response("invalid api key", { status: 401 });
    };

    let thrown: (Error & NormalizedLLMError) | null = null;
    try {
      await translate("show uptime");
    } catch (e) {
      thrown = e as Error & NormalizedLLMError;
    }
    expect(thrown).not.toBeNull();
    expect(thrown!.kind).toBe("http");
    expect(thrown!.fields.status).toBe(401);
    expect(thrown!.fields.endpoint).toBe(TEST_ENDPOINT);
    expect(thrown!.fields.body).toBe("invalid api key");
    expect(calls).toBe(1);
  } finally {
    teardownLlmEnv();
  }
});

Deno.test("重试流 - HTTP 500 重试一次:fetch 恰 2 次,最终错误 kind=http/status=500", { sanitizeOps: false, sanitizeResources: false }, async () => {
  setupLlmEnv();
  try {
    let calls = 0;
    globalThis.fetch = async (): Promise<Response> => {
      calls++;
      return new Response("server overloaded", { status: 500 });
    };

    let thrown: (Error & NormalizedLLMError) | null = null;
    try {
      await translate("show uptime");
    } catch (e) {
      thrown = e as Error & NormalizedLLMError;
    }
    expect(thrown).not.toBeNull();
    expect(thrown!.kind).toBe("http");
    expect(thrown!.fields.status).toBe(500);
    expect(calls).toBe(2);
  } finally {
    teardownLlmEnv();
  }
});

Deno.test("重试流 - 超时持续失败:fetch 恰 2 次(只重试 1 次),最终错误 kind=timeout 带 endpoint/timeoutMs", { sanitizeOps: false, sanitizeResources: false }, async () => {
  setupLlmEnv();
  try {
    let calls = 0;
    globalThis.fetch = async (): Promise<Response> => {
      calls++;
      throw new DOMException("The operation was aborted due to timeout", "TimeoutError");
    };

    let thrown: (Error & NormalizedLLMError) | null = null;
    try {
      await translate("show uptime");
    } catch (e) {
      thrown = e as Error & NormalizedLLMError;
    }
    expect(thrown).not.toBeNull();
    expect(thrown!.kind).toBe("timeout");
    expect(thrown!.fields.endpoint).toBe(TEST_ENDPOINT);
    expect(thrown!.fields.timeoutMs).toBe(1000);
    // At most 1 retry -> at most 2 calls
    expect(calls).toBe(2);
  } finally {
    teardownLlmEnv();
  }
});

Deno.test("重试流 - 第二次失败以第二次的规范化错误为准(先 timeout 后 401 → kind=http/401)", { sanitizeOps: false, sanitizeResources: false }, async () => {
  setupLlmEnv();
  try {
    let calls = 0;
    globalThis.fetch = async (): Promise<Response> => {
      calls++;
      if (calls === 1) {
        throw new DOMException("The operation was aborted due to timeout", "TimeoutError");
      }
      return new Response("invalid api key", { status: 401 });
    };

    let thrown: (Error & NormalizedLLMError) | null = null;
    try {
      await translate("show uptime");
    } catch (e) {
      thrown = e as Error & NormalizedLLMError;
    }
    expect(thrown).not.toBeNull();
    // The final thrown error is the second (fresher, more accurate) one, not the first timeout
    expect(thrown!.kind).toBe("http");
    expect(thrown!.fields.status).toBe(401);
    expect(calls).toBe(2);
  } finally {
    teardownLlmEnv();
  }
});

Deno.test("重试流 - 响应 ok 但 content 非字符串:kind=config,不重试(fetch 恰 1 次)", { sanitizeOps: false, sanitizeResources: false }, async () => {
  setupLlmEnv();
  try {
    let calls = 0;
    globalThis.fetch = async (): Promise<Response> => {
      calls++;
      return new Response(
        JSON.stringify({ choices: [{ message: { content: 42 } }] }),
        { status: 200 },
      );
    };

    let thrown: (Error & NormalizedLLMError) | null = null;
    try {
      await translate("show uptime");
    } catch (e) {
      thrown = e as Error & NormalizedLLMError;
    }
    expect(thrown).not.toBeNull();
    expect(thrown!.kind).toBe("config");
    expect(thrown!.fields.endpoint).toBe(TEST_ENDPOINT);
    expect(typeof thrown!.fields.err).toBe("string");
    expect(calls).toBe(1);
  } finally {
    teardownLlmEnv();
  }
});

Deno.test("重试流 - 响应 ok 但 JSON 解析炸:kind=config,不重试(fetch 恰 1 次)", { sanitizeOps: false, sanitizeResources: false }, async () => {
  setupLlmEnv();
  try {
    let calls = 0;
    globalThis.fetch = async (): Promise<Response> => {
      calls++;
      return new Response("not-json-at-all{{{", { status: 200 });
    };

    let thrown: (Error & NormalizedLLMError) | null = null;
    try {
      await translate("show uptime");
    } catch (e) {
      thrown = e as Error & NormalizedLLMError;
    }
    expect(thrown).not.toBeNull();
    expect(thrown!.kind).toBe("config");
    expect(thrown!.fields.endpoint).toBe(TEST_ENDPOINT);
    expect(calls).toBe(1);
  } finally {
    teardownLlmEnv();
  }
});

Deno.test("重试流 - HTTP 错误体超长截断:fields.body 最多 200 字符", { sanitizeOps: false, sanitizeResources: false }, async () => {
  setupLlmEnv();
  try {
    const longBody = "e".repeat(500);
    let calls = 0;
    globalThis.fetch = async (): Promise<Response> => {
      calls++;
      return new Response(longBody, { status: 400 });
    };

    let thrown: (Error & NormalizedLLMError) | null = null;
    try {
      await translate("show uptime");
    } catch (e) {
      thrown = e as Error & NormalizedLLMError;
    }
    expect(thrown).not.toBeNull();
    expect(thrown!.kind).toBe("http");
    expect(thrown!.fields.status).toBe(400);
    expect(thrown!.fields.body).toBe("e".repeat(200));
    expect(calls).toBe(1);
  } finally {
    teardownLlmEnv();
  }
});
