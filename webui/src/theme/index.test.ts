import { beforeEach, describe, expect, it, vi } from "vitest";
import { getResolvedTheme, getThemePref, setTheme } from "./index";

function mockMatchMedia(matches: boolean) {
  vi.stubGlobal("matchMedia", (q: string) => ({
    matches,
    media: q,
    addEventListener: () => {},
    removeEventListener: () => {},
  }));
}

describe("theme", () => {
  beforeEach(() => {
    localStorage.clear();
    document.documentElement.className = "";
    document.documentElement.style.colorScheme = "";
    mockMatchMedia(false);
  });

  it("defaults to system and resolves light without matchMedia", () => {
    expect(getThemePref()).toBe("system");
    expect(getResolvedTheme()).toBe("light");
    expect(document.documentElement.classList.contains("dark")).toBe(false);
  });

  it("applies explicit dark and remembers it", () => {
    setTheme("dark");
    expect(getThemePref()).toBe("dark");
    expect(document.documentElement.classList.contains("dark")).toBe(true);
    expect(document.documentElement.style.colorScheme).toBe("dark");
    expect(localStorage.getItem("aigate.ui.theme")).toBe("dark");
    expect(getResolvedTheme()).toBe("dark");
  });

  it("resolves system from matchMedia", () => {
    mockMatchMedia(true);
    setTheme("system");
    expect(getResolvedTheme()).toBe("dark");
    expect(document.documentElement.classList.contains("dark")).toBe(true);
  });

  it("ignores unknown stored values", () => {
    localStorage.setItem("aigate.ui.theme", "neon");
    expect(getThemePref()).toBe("system");
  });
});
