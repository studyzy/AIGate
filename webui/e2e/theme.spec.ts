import { expect, test } from "@playwright/test";

import { login } from "./helpers";

test("switches theme to dark, persists it, and applies before first paint", async ({ page }) => {
  await login(page);
  await page.getByLabel("Theme").selectOption("dark");
  await expect(page.locator("html")).toHaveClass(/dark/);
  const bg = await page.evaluate(() => getComputedStyle(document.body).backgroundColor);
  expect(bg).toBe("rgb(21, 21, 23)");

  await page.reload();
  await expect(page.locator("html")).toHaveClass(/dark/);

  // 显式暗色优先于系统亮色：首屏（React 挂载前）也应已生效。
  await page.addInitScript(() => localStorage.setItem("aigate.ui.theme", "dark"));
  await page.emulateMedia({ colorScheme: "light" });
  await page.goto("/ui/");
  await expect(page.locator("html")).toHaveClass(/dark/);
});

test("system theme follows prefers-color-scheme", async ({ page }) => {
  await page.emulateMedia({ colorScheme: "dark" });
  await login(page);
  const select = page.getByLabel("Theme");
  await expect(select).toHaveValue("system");
  await expect(page.locator("html")).toHaveClass(/dark/);

  await page.emulateMedia({ colorScheme: "light" });
  await expect(page.locator("html")).not.toHaveClass(/dark/);
});

test("dark primary button keeps text contrast on hover", async ({ page }) => {
  await page.emulateMedia({ colorScheme: "dark" });
  await login(page);
  await page.goto("/ui/providers");
  const btn = page.getByRole("button", { name: "New provider" }).first();
  await expect(btn).toBeVisible();
  await btn.hover();
  const colors = await btn.evaluate((el) => {
    const cs = getComputedStyle(el);
    return { bg: cs.backgroundColor, fg: cs.color };
  });
  const [bg, fg] = [colors.bg, colors.fg].map((c) => c.match(/\d+/g)!.slice(0, 3).map(Number));
  const lum = (c: number[]) => {
    const f = (v: number) => (v /= 255) <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4;
    return 0.2126 * f(c[0]) + 0.7152 * f(c[1]) + 0.0722 * f(c[2]);
  };
  const ratio = (Math.max(lum(bg), lum(fg)) + 0.05) / (Math.min(lum(bg), lum(fg)) + 0.05);
  expect(ratio).toBeGreaterThanOrEqual(4.5);
});

test("keyboard focus shows a visible ring on inputs", async ({ page }) => {
  await login(page);
  await page.keyboard.press("Tab");
  const focused = page.locator(":focus-visible");
  await expect(focused).toBeVisible();
  const outline = await focused.evaluate((el) => {
    const cs = getComputedStyle(el);
    return { style: cs.outlineStyle, width: cs.outlineWidth, shadow: cs.boxShadow };
  });
  const visible = (outline.style !== "none" && parseFloat(outline.width) > 0) || outline.shadow !== "none";
  expect(visible).toBe(true);
});
