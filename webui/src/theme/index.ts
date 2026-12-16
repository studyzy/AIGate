import { useSyncExternalStore } from "react";

export type Theme = "light" | "dark" | "system";
export type ResolvedTheme = "light" | "dark";

const STORAGE_KEY = "aigate.ui.theme";
const DARK_QUERY = "(prefers-color-scheme: dark)";
const listeners = new Set<() => void>();

function readPref(): Theme {
  const raw = typeof localStorage === "undefined" ? null : localStorage.getItem(STORAGE_KEY);
  return raw === "light" || raw === "dark" || raw === "system" ? raw : "system";
}

let pref: Theme = readPref();

function systemDark(): boolean {
  if (typeof matchMedia === "undefined") return false;
  try {
    return matchMedia(DARK_QUERY).matches;
  } catch {
    return false;
  }
}

function resolve(p: Theme): ResolvedTheme {
  if (p !== "system") return p;
  return systemDark() ? "dark" : "light";
}

function applyDocumentTheme(resolved: ResolvedTheme) {
  if (typeof document === "undefined") return;
  document.documentElement.classList.toggle("dark", resolved === "dark");
  document.documentElement.style.colorScheme = resolved;
}

// 模块加载时即应用一次，保证首屏与后续切换同一路径。
applyDocumentTheme(resolve(pref));

function onSystemChange() {
  if (pref !== "system") return;
  applyDocumentTheme(resolve(pref));
  listeners.forEach((fn) => fn());
}

function initMediaListener() {
  if (typeof matchMedia === "undefined") return;
  try {
    matchMedia(DARK_QUERY).addEventListener("change", onSystemChange);
  } catch {
    // 老浏览器没有 addEventListener 时改为每次 resolve 时读 matches。
  }
}

initMediaListener();

export function getThemePref(): Theme {
  return pref;
}

export function getResolvedTheme(): ResolvedTheme {
  return resolve(pref);
}

export function setTheme(next: Theme) {
  pref = next;
  if (typeof localStorage !== "undefined") localStorage.setItem(STORAGE_KEY, next);
  applyDocumentTheme(resolve(next));
  listeners.forEach((fn) => fn());
}

function subscribe(fn: () => void) {
  listeners.add(fn);
  return () => listeners.delete(fn);
}

export function useTheme() {
  const current = useSyncExternalStore(subscribe, getThemePref, getThemePref);
  return { pref: current, resolved: resolve(current), setTheme };
}
