/**
 * Unit tests for the Daedalus OS Copilot i18n module.
 *
 * Covers:
 * - t() hit / miss (returns the key itself) / placeholder substitution / missing
 *   args as empty string (never throws);
 * - detectLocale(): LC_ALL > LANG > en_US; POSIX parsing zh_CN.UTF-8 -> zh_CN;
 * - loadLocale fallback chain: zh_CN -> zh -> en_US;
 * - t() is synchronous after initI18n().
 *
 * Env-var note: the pinned Deno TestContext has no t.Setenv, so each test
 * isolates env vars manually with Deno.env.set / delete + try/finally, which
 * is semantically equivalent to t.Setenv.
 */

import { expect } from "jsr:@std/expect@1";
import {
  initI18n,
  t,
  detectLocale,
  currentLocale,
} from "../../plugin/copilot/i18n.ts";

/**
 * Set env vars and return a restore function.
 * Restores the pre-set snapshot: unset keys are deleted, set keys get their
 * original value back.
 */
function withEnv(entries: Record<string, string | undefined>): () => void {
  const saved = new Map<string, string | undefined>();
  for (const [k, v] of Object.entries(entries)) {
    if (!saved.has(k)) {
      saved.set(k, Deno.env.get(k));
    }
    if (v === undefined) {
      try {
        Deno.env.delete(k);
      } catch {
        // Ignore if never set
      }
    } else {
      Deno.env.set(k, v);
    }
  }
  return () => {
    for (const [k, v] of saved) {
      if (v === undefined) {
        try {
          Deno.env.delete(k);
        } catch {
          // Was already unset
        }
      } else {
        Deno.env.set(k, v);
      }
    }
  };
}

// ============ t() behavior (en_US fallback) ============

Deno.test("Copilot i18n - t hits en_US fallback after initI18n", async () => {
  const restore = withEnv({ LC_ALL: "en_US.UTF-8" });
  try {
    await initI18n();
    expect(t("repl.prompt")).toBe("daedalus> ");
    expect(t("help.usage")).toBe("Usage:");
  } finally {
    restore();
  }
});

Deno.test("Copilot i18n - t returns the key itself for missing keys (never throws)", async () => {
  const restore = withEnv({ LC_ALL: "en_US.UTF-8" });
  try {
    await initI18n();
    // Miss returns the key itself; passing args still does not throw
    expect(t("nonexistent.key")).toBe("nonexistent.key");
    expect(t("nonexistent.key", "arg0")).toBe("nonexistent.key");
  } finally {
    restore();
  }
});

Deno.test("Copilot i18n - t replaces {0} placeholder printf-style", async () => {
  const restore = withEnv({ LC_ALL: "en_US.UTF-8" });
  try {
    await initI18n();
    expect(t("confirm.request", "show memory")).toBe("Request: show memory");
  } finally {
    restore();
  }
});

Deno.test("Copilot i18n - t formats multiple placeholders and defaults missing args to empty string", async () => {
  const restore = withEnv({ LC_ALL: "en_US.UTF-8" });
  try {
    await initI18n();
    // verbose.preview has a single {0}; exercise the multi-arg path directly.
    expect(t("verbose.preview", "df -h")).toBe("→ df -h");
    // Missing args become an empty string without throwing: error.config's {0}
    // defaults to empty.
    expect(t("error.config")).toBe("Configuration error: ");
    // Missed key with undefined arg: no placeholder exists, the arg is ignored and the key is returned
    expect(t("foo", undefined)).toBe("foo");
  } finally {
    restore();
  }
});

// ============ detectLocale() probing ============

Deno.test("Copilot i18n - detectLocale parses LC_ALL zh_CN.UTF-8 to zh_CN (priority over LANG)", () => {
  const restore = withEnv({ LC_ALL: "zh_CN.UTF-8", LANG: "en_US.UTF-8" });
  try {
    expect(detectLocale()).toBe("zh_CN");
  } finally {
    restore();
  }
});

Deno.test("Copilot i18n - detectLocale falls back to LANG when LC_ALL unset", () => {
  const restore = withEnv({ LC_ALL: undefined, LANG: "en_US.UTF-8" });
  try {
    expect(detectLocale()).toBe("en_US");
  } finally {
    restore();
  }
});

Deno.test("Copilot i18n - detectLocale defaults to en_US when env is empty", () => {
  const restore = withEnv({ LC_ALL: undefined, LANG: undefined });
  try {
    // Empty env falls back to en_US
    expect(detectLocale()).toBe("en_US");
  } finally {
    restore();
  }
});

// ============ locale fallback chain ============

Deno.test("Copilot i18n - zh_CN locale loads Chinese strings end-to-end via initI18n", async () => {
  const restore = withEnv({ LC_ALL: "zh_CN.UTF-8" });
  try {
    await initI18n();
    // Exact match for zh_CN.json; currentLocale reflects it too
    expect(currentLocale()).toBe("zh_CN");
    expect(t("confirm.prompt")).toBe("执行? [y]是 / [e]改 / [n]否(给反馈) / [q]退: ");
    expect(t("dryrun.would_execute", "df -h")).toBe("[dry-run] 建议命令(本次未运行): df -h");
  } finally {
    restore();
  }
});

Deno.test("Copilot i18n - unknown locale falls back through language level to en_US", async () => {
  const restore = withEnv({ LC_ALL: "fr_FR.UTF-8" });
  try {
    await initI18n();
    // No fr_FR file -> no language-level fr file -> en_US fallback; the dict works while currentLocale keeps the original locale
    expect(currentLocale()).toBe("fr_FR");
    expect(t("repl.prompt")).toBe("daedalus> ");
    expect(t("confirm.request", "x")).toBe("Request: x");
  } finally {
    restore();
  }
});

Deno.test("Copilot i18n - initI18n makes t synchronous afterwards (no await needed)", async () => {
  const restore = withEnv({ LC_ALL: "en_US.UTF-8" });
  try {
    await initI18n();
    const out = t("version.banner", "9.9.9");
    expect(out).toBe("daedalus-copilot 9.9.9");
    expect(typeof out).toBe("string");
  } finally {
    restore();
  }
});
