/**
 * Key invariants: locale detection order is LC_ALL > LANG > en_US; fallback
 * chain is exact locale -> language level (zh_CN -> zh) -> en_US (en_US.json
 * must contain every key); placeholders {0} {1} are replaced by index,
 * missing args become an empty string; t() never throws and returns the key
 * itself when no translation matches.
 */

export function detectLocale(): string {
  let raw = "";
  try {
    const deno = (globalThis as any).Deno;
    if (typeof deno?.env?.get === "function") {
      raw = deno.env.get("LC_ALL") ?? deno.env.get("LANG") ?? "";
    } else {
      raw = process.env?.LC_ALL ?? process.env?.LANG ?? "";
    }
  } catch {
    // Fall back to en_US when reading env vars fails (e.g. permission denied)
    return "en_US";
  }
  if (!raw) {
    return "en_US";
  }
  // zh_CN.UTF-8 / zh_CN@pinyin -> zh_CN; zh-CN -> zh_CN
  const base = raw.split(".")[0].split("@")[0].trim();
  if (!base) {
    return "en_US";
  }
  return base.replace(/-/g, "_");
}

const LOCALES = new Map<string, Record<string, string>>();

async function loadLocale(loc: string): Promise<Record<string, string>> {
  const cached = LOCALES.get(loc);
  if (cached) {
    return cached;
  }
  // Resolve relative to import.meta.url so deno finds the files regardless of cwd.
  const url = new URL(`./i18n/${loc}.json`, import.meta.url);
  let dict: Record<string, string> | null = null;
  try {
    const text = await Deno.readTextFile(url);
    const parsed = JSON.parse(text);
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      dict = parsed as Record<string, string>;
    }
  } catch {
    // Missing file or corrupt JSON is treated as missing and enters the fallback chain
    dict = null;
  }
  if (dict) {
    LOCALES.set(loc, dict);
    return dict;
  }
  if (loc !== "en_US") {
    if (loc.includes("_")) {
      return await loadLocale(loc.split("_")[0]);
    }
    return await loadLocale("en_US");
  }
  const empty: Record<string, string> = {};
  return empty;
}

let _dict: Record<string, string> | null = null;
let _locale = "en_US";

// Active locale (read by callers such as buildSystemPrompt that pick copy per locale).
export function currentLocale(): string {
  return _locale;
}

export async function initI18n(): Promise<void> {
  _locale = detectLocale();
  _dict = await loadLocale(_locale);
}

export function t(key: string, ...args: unknown[]): string {
  const msg = _dict?.[key] ?? key;
  return msg.replace(/\{(\d+)\}/g, (_, i) => String(args[Number(i)] ?? ""));
}
